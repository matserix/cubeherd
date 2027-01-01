// Package migrate moves servers from one node to another in the background. The dashboard relays the data, so the
// nodes need no connection to each other, and stores every step in a file, so a move survives its restart.
package migrate

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"time"

	"cubeherd/internal/server"
)

// State is the step a job is in. It is stored before the step begins.
type State string

const (
	StatePrepare State = "prepare" // check and stage on the target, the server still runs
	StateLock    State = "lock"    // lock and stop the source
	StateCopy    State = "copy"
	StateVerify  State = "verify"
	StateCommit  State = "commit" // the target gets its definition; from here on a move goes forward
	StateStart   State = "start"
	StateFinish  State = "finish"
	StateDone    State = "done"

	StateRollback  State = "rollback"
	StateFailed    State = "failed"
	StateCancelled State = "cancelled"
)

// Decisions about the old copy of a completed move; "" while nobody has decided.
const (
	DecisionKeep     = "keep"     // the locked copy stays
	DecisionDeleted  = "deleted"  // the old copy was removed
	DecisionReleased = "released" // the original is in use again
)

// Job is one move. Error and Waiting are German sentences, see Translate.
type Job struct {
	ID, Server, Name, From, FromName, To, ToName string

	Port         int
	BindIP       string
	State        State
	Decision     string
	WasRunning   bool
	ExternalData string // folder or volume of the source that deleting leaves in place

	Total, Copied     int64
	Error             string // why it failed; on a completed move a warning
	Waiting           string // why a step is being repeated
	ActorID           int64
	Actor             string
	Created, Finished time.Time
	// Born is the creation date of the server on the target, by which Same tells it from a later one with the same id.
	Born time.Time `json:",omitzero"`

	// The rest is computed by Jobs and Get for the interface.

	// ForceRelease: the original is still locked on a node that was lost, and Release with force can free it.
	ForceRelease bool `json:"-"`
	// SourceLocked: the move has ended without unlocking the original. That happens as soon as its node answers,
	// unless it is Superseded: then the server is on another node by now and only Release with force unlocks it.
	SourceLocked, Superseded bool `json:"-"`
	// Releasing: a release has begun and its result is not known. Release with force completes it even if the target
	// has the server.
	Releasing bool `json:"-"`
	// OnTarget: the target has or can have this server, so rights on it there are about it. At other times they are
	// left over from an earlier server with the same id.
	OnTarget bool `json:"-"`
	// SourceOnly: the move is complete except for the source, which cannot be reached. Keep ends it.
	SourceOnly bool `json:"-"`
}

// Active reports whether the job is still being worked on.
func (j Job) Active() bool {
	return j.State != StateDone && j.State != StateFailed && j.State != StateCancelled
}

// Same reports whether s, which has the job's id, is the server of this move and not another one that was created
// later. Every new server gets a date, so without one it is an old server that has kept its place.
func (j Job) Same(s *server.Server) bool {
	return j.Born.IsZero() || s.CreatedAt.IsZero() || s.CreatedAt.Equal(j.Born)
}

// open reports whether a locked old copy depends on this job.
func (j Job) open() bool {
	return j.State == StateDone && (j.Decision == "" || j.Decision == DecisionKeep)
}

// beforeCommit reports whether the target cannot have a usable copy yet, so that the source may be released at any time.
func (s State) beforeCommit() bool {
	switch s {
	case StatePrepare, StateLock, StateCopy, StateVerify:
		return true
	}
	return false
}

// record is a job as it is stored, with what only the runner needs.
type record struct {
	Job
	// Def is the definition for the target, taken from the locked source. It may hold secrets (ExtraEnv), so it
	// never leaves the runner and is dropped when the job ends.
	Def       *server.Server    `json:",omitempty"`
	Sums      map[string]string `json:",omitempty"` // SHA-256 of each part as it was relayed
	Staged    bool              `json:",omitempty"` // the target may hold a staging folder
	Undo      State             `json:",omitempty"` // the state in which the rollback began
	Locked    bool              `json:",omitempty"` // the lock was seen on the source and its removal is not confirmed yet
	Good      bool              `json:",omitempty"` // the target has confirmed the commit, and no abort may have damaged the copy since
	Owed      debts             `json:",omitzero"`  // what is left to do, also after the end of the job
	Cleared   bool              `json:",omitempty"` // rollback: the target cannot have a usable copy any more
	Unlocked  bool              `json:",omitempty"` // rollback: the source is free
	Cancelled bool              `json:",omitempty"`
	Releasing bool              `json:",omitempty"` // the user wants the original back; nothing is paid for the target any more
	Taken     []taken           `json:",omitempty"` // Releasing: what that has changed in other jobs
	// Superseded is the job that has the server on another node now. An unlock that is owed waits as long as it is set.
	Superseded string `json:",omitempty"`

	Touched bool `json:",omitempty"` // rollback: an abort may have stopped halfway
	Loose   bool `json:",omitempty"` // rollback: the original was unlocked although the target could not be asked

	resumed    bool // read from the file, which can be older than what the nodes have done since
	held       bool // the source has shown the lock of this job since then
	sourceDown bool // the last attempt did not reach the source
}

// debts are steps that a job still owes. The runner repeats them until they succeed, even when the job has ended.
type debts struct {
	Grants bool `json:",omitempty"` // the access rights are not on the target yet
	Finish bool `json:",omitempty"` // the target still has the marker, which locks the new server
	Moved  bool `json:",omitempty"` // the source is not marked as moved yet; it is locked all the same
	Unlock bool `json:",omitempty"` // the user has ended a rollback without the source, which is still locked
}

// handover reports whether the new server is not fully usable yet.
func (d debts) handover() bool { return d.Grants || d.Finish }

// needs reports whether the job still has work on a node. A source that cannot be reached does not count once the
// target is done or independent of it: it may be gone for good.
func (c record) needs(node string) bool {
	switch {
	case !c.touches(node):
		return false
	case !c.Active():
		return c.Owed.Finish && !c.Releasing && node == c.To
	case c.State == StateRollback && c.Cleared:
		return node == c.From && !c.sourceDown
	case c.State == StateFinish:
		return node == c.To || !c.sourceDown
	}
	return true
}

// handOver enters finish: from here on the target has the server.
func (c *record) handOver() {
	c.State, c.Waiting, c.Undo, c.Owed = StateFinish, "", "", debts{Grants: true, Finish: true, Moved: true}
}

// goAhead turns a rollback forward because the target has the server.
func (c *record) goAhead(note string) {
	if !c.Touched {
		c.Good = true // the move has got past the commit, and nothing was removed since
	}
	if c.Loose {
		note = addLine(note, textTwice)
	}
	c.handOver()
	c.Error, c.Decision, c.Finished = note, "", time.Time{}
	c.Cleared, c.Unlocked, c.Cancelled = false, false, false
}

// view is the job as others see it.
func (c record) view() Job {
	j := c.Job
	j.ForceRelease = c.Owed.Unlock || c.State == StateRollback && c.Cleared && c.sourceDown
	j.SourceLocked, j.Superseded, j.Releasing = c.Owed.Unlock, c.Superseded != "", c.Releasing
	j.OnTarget = c.onTarget()
	j.SourceOnly = c.State == StateFinish && c.sourceDown && !c.Owed.handover()
	return j
}

// onTarget reports whether the target has or can have the server. Verify has removed the rights of an earlier one.
func (c record) onTarget() bool {
	switch c.State {
	case StateCommit, StateStart, StateFinish:
		return true
	case StateRollback:
		return c.Undo != "" && !c.Undo.beforeCommit()
	case StateDone:
		return c.Decision != DecisionReleased
	}
	return false
}

// supersede sets or, with "", clears the job because of which the lost source must stay locked.
func (c *record) supersede(by string) {
	line := textSuperseded
	if by == "" {
		line = textOwedUnlock
	}
	c.Superseded, c.Error = by, addLine(dropLine(dropLine(c.Error, textOwedUnlock), textSuperseded), line)
}

// taken is what takeBack has changed in another job, as it was before.
type taken struct {
	ID         string
	Superseded bool   `json:",omitempty"` // it was superseded; otherwise the other fields count
	To, ToName string `json:",omitempty"`
	Releasing  bool   `json:",omitempty"`
}

// takeBack begins the release of an old copy: the server is on c.From from now on. The old copies of other moves
// depend on it, and a copy that was lost on the node where the server was must not come back as well. It may be
// repeated and then adds to Taken.
func (c *record) takeBack(jobs []record) {
	if !c.Releasing {
		c.Releasing, c.Taken = true, nil
	}
	before := slices.Clone(jobs)
	relocate(jobs, c, c.To, c.From, c.FromName)
	for i := range jobs {
		j, old := &jobs[i], before[i]
		switch {
		case j.To != old.To || j.Releasing != old.Releasing:
			c.Taken = append(c.Taken, taken{ID: j.ID, To: old.To, ToName: old.ToName, Releasing: old.Releasing})
		case j.Owed.Unlock && j.Superseded == "" && j.Server == c.Server && j.From == c.To:
			j.supersede(c.ID)
			c.Taken = append(c.Taken, taken{ID: j.ID, Superseded: true})
		}
	}
}

// callOff undoes what takeBack has changed, except where something else has changed it again since.
func (c *record) callOff(jobs []record) {
	for _, old := range slices.Backward(c.Taken) {
		i := slices.IndexFunc(jobs, func(j record) bool { return j.ID == old.ID })
		if i < 0 {
			continue
		}
		switch j := &jobs[i]; {
		case old.Superseded:
			if j.Owed.Unlock && j.Superseded == c.ID {
				j.supersede("")
			}
		case j.open() && j.To == c.From:
			j.To, j.ToName, j.Releasing = old.To, old.ToName, old.Releasing
		}
	}
	c.Releasing, c.Taken = false, nil
}

// complete ends a move successfully. Old copies of earlier moves now depend on the server's new place.
func (c *record) complete(jobs []record) {
	c.State, c.Waiting, c.Finished, c.Def, c.Sums = StateDone, "", time.Now(), nil, nil
	relocate(jobs, c, c.From, c.To, c.ToName)
}

func (c *record) rollback(reason string) {
	c.Undo, c.State, c.Error, c.Waiting, c.Owed = c.State, StateRollback, reason, "", debts{}
}

const keepJobs = 30 * 24 * time.Hour

// load reads the jobs. A missing file means there are none; any other problem is an error, because starting without
// the jobs would leave servers locked.
func load(path string) ([]record, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var all, out []record
	if err := json.Unmarshal(b, &all); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	for _, j := range all {
		// A kept copy is still locked and can only be deleted or released through its job, so that one stays.
		if !j.Active() && !j.open() && j.Owed == (debts{}) && time.Since(j.Finished) > keepJobs {
			continue
		}
		if j.State == StateFinish && j.Owed == (debts{}) { // written before debts were stored; paying twice does no harm
			j.handOver()
		}
		out = append(out, j)
	}
	return out, nil
}

// save replaces the file and waits until it is on disk: the next step relies on it, even after a power failure.
func save(path string, jobs []record) error {
	b, err := json.MarshalIndent(jobs, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	err = f.Chmod(0o600) // it may be left over with another mode
	if err == nil {
		_, err = f.Write(b)
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, path)
	}
	if err != nil {
		return err
	}
	if d, err := os.Open(filepath.Dir(path)); err == nil {
		_ = d.Sync() // not supported everywhere
		d.Close()
	}
	return nil
}
