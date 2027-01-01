package migrate

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"cubeherd/internal/api"
	"cubeherd/internal/manager"
	"cubeherd/internal/node"
	"cubeherd/internal/remote"
	"cubeherd/internal/server"
)

// Node is what a move needs from a node.
type Node interface {
	node.Transfer
	Server(id string) (*server.Server, error)
}

// Options connect the runner to the dashboard. MoveGrants, Audit, BindIPs and Backoff may be nil.
type Options struct {
	Path string // the file with the jobs
	Node func(id string) (Node, bool)
	// BindIPs lists the addresses a server may be published on at a node.
	BindIPs func(node string) []string
	// MoveGrants adds the grants on (from, server) to those on (to, server) and may be repeated. With an empty from
	// it only removes what is left on (to, server); see access.Store.MoveServerGrants.
	MoveGrants func(from, to, server string) error
	Audit      func(j Job, action, outcome string)
	Backoff    func(n int) time.Duration // pause after the n-th failed attempt, n >= 1
}

const (
	stepTimeout = 15 * time.Minute // one attempt of a step that is repeated
	saveEvery   = 2 * time.Second  // how often the progress is stored
	closeWait   = 5 * time.Second
	keepTimeout = 30 * time.Second // the user waits for it
	// refusals is how often a reachable node may refuse a repeatable step before the runner takes another way.
	refusals = 5
	// quietAnswers is how often in a row the source must report no lock after an unclear TransferLock, see undo.
	quietAnswers = 3
	// slowdown stretches Backoff for what a job still owes after its end: up to ten minutes.
	slowdown = 10
)

var errStale = errors.New("the job has changed") // a cancel or release came first

// Runner works on the jobs, each in its own goroutine.
//
// The rule behind every step: the source stays locked from lock on, and it is only unlocked when the target cannot
// have a usable copy, that is before commit or after a confirmed abort. Only the user can overrule that (Release).
type Runner struct {
	o     Options
	ctx   context.Context
	stop  context.CancelFunc
	tasks sync.WaitGroup

	// write serializes all changes of jobs and the file, mu protects the fields. Changing jobs needs both, taken in
	// this order, so readers never wait for the disk.
	write  sync.Mutex
	saved  time.Time
	mu     sync.Mutex
	jobs   []record // oldest first
	live   map[string]context.CancelFunc
	claims map[string]*hold // servers by id, on any node
	closed bool
}

// New loads the jobs. Call Resume to continue them.
func New(o Options) (*Runner, error) {
	jobs, err := load(o.Path)
	if err != nil {
		return nil, err
	}
	if o.Backoff == nil {
		o.Backoff = backoff
	}
	if o.MoveGrants == nil {
		o.MoveGrants = func(string, string, string) error { return nil }
	}
	if o.Audit == nil {
		o.Audit = func(Job, string, string) {}
	}
	if o.BindIPs == nil {
		o.BindIPs = func(string) []string { return nil }
	}
	r := &Runner{o: o, jobs: jobs, live: map[string]context.CancelFunc{}, claims: map[string]*hold{}}
	r.ctx, r.stop = context.WithCancel(context.Background())
	return r, nil
}

func backoff(n int) time.Duration {
	return min(5*time.Second<<min(n-1, 4), time.Minute)
}

// ---------------- Requests ----------------

// Start begins a move. Server, From, To and Port are required; the state fields are ignored.
func (r *Runner) Start(j Job) (Job, error) {
	if j.Server == "" || j.From == "" || j.To == "" || j.From == j.To || j.Port < 1 || j.Port > 65535 {
		return Job{}, ErrInvalid
	}
	for _, id := range []string{j.From, j.To} {
		if _, err := r.node(id); err != nil {
			return Job{}, err
		}
	}
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return Job{}, err
	}
	j = Job{ID: hex.EncodeToString(b), Server: j.Server, Name: j.Name, From: j.From, FromName: j.FromName, To: j.To, ToName: j.ToName,
		Port: j.Port, BindIP: j.BindIP, ActorID: j.ActorID, Actor: j.Actor, State: StatePrepare, Created: time.Now()}
	release, err := r.claim(j.Server, nil)
	if err != nil {
		return Job{}, err
	}
	defer release()
	if r.moving(j) {
		return Job{}, ErrActive
	}
	if err := r.store(func(jobs []record) ([]record, error) {
		// If a lost original belongs to one of these nodes, its server is on j.From now. Without a common node it is
		// another server that only has the same id.
		for i := range jobs {
			if l := &jobs[i]; l.Owed.Unlock && l.Superseded == "" && l.Server == j.Server && l.From != j.From &&
				(l.touches(j.From) || l.touches(j.To)) {
				l.supersede(j.ID)
			}
		}
		return append(jobs, record{Job: j}), nil
	}, false); err != nil {
		if errors.Is(err, ErrClosed) {
			return Job{}, err
		}
		return Job{}, failure{textSave, err}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.spawn(j.ID)
	return j, nil
}

func (j Job) touches(node string) bool { return j.From == node || j.To == node }

// moving reports whether another job is moving this server from or to one of the nodes of j.
func (r *Runner) moving(j Job) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.ContainsFunc(r.jobs, func(o record) bool {
		return o.ID != j.ID && (o.Active() || o.Owed.handover()) && o.Server == j.Server && (o.touches(j.From) || o.touches(j.To))
	})
}

// Resume continues the stored jobs. A copy cannot be continued, so a move that had not reached commit is rolled back.
func (r *Runner) Resume() {
	r.dropLost()
	r.write.Lock()
	defer r.write.Unlock()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return
	}
	for i := range r.jobs {
		j := &r.jobs[i]
		if !j.Active() && j.Owed == (debts{}) || r.live[j.ID] != nil {
			continue
		}
		j.Waiting, j.resumed = "", true
		if j.State.beforeCommit() {
			// Not stored on its own: after another restart the decision would be the same.
			j.rollback(textRestarted)
		}
		r.spawn(j.ID)
	}
}

// dropLost forgets an unlock that is owed to a node which was removed long ago.
func (r *Runner) dropLost() {
	lost := map[string]bool{}
	for _, j := range r.Jobs() {
		if _, err := r.node(j.From); err != nil && !j.Active() && time.Since(j.Finished) > keepJobs {
			lost[j.ID] = true
		}
	}
	if len(lost) == 0 {
		return
	}
	_ = r.store(func(jobs []record) ([]record, error) {
		return slices.DeleteFunc(jobs, func(c record) bool { return c.Owed.Unlock && lost[c.ID] }), nil
	}, true)
}

// Cancel rolls a move back. From commit on it is refused.
func (r *Runner) Cancel(id string) error {
	return r.interrupt(id, true, func(_ []record, c *record) error {
		if !c.State.beforeCommit() {
			return ErrTooLate
		}
		c.rollback("")
		c.Cancelled = true
		return nil
	})
}

// Jobs returns all jobs, newest first.
func (r *Runner) Jobs() []Job {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]Job, 0, len(r.jobs))
	for _, j := range slices.Backward(r.jobs) {
		out = append(out, j.view())
	}
	return out
}

func (r *Runner) Get(id string) (Job, bool) {
	c, ok := r.get(id)
	return c.view(), ok
}

// NodeBusy reports whether a move needs the node, which must not be removed then.
func (r *Runner) NodeBusy(node string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.ContainsFunc(r.jobs, func(j record) bool { return j.needs(node) })
}

// Keep settles the question about the old copy without changing it. It also completes a move that only waits for a
// source which cannot be reached; the source stays locked then.
func (r *Runner) Keep(id string) error {
	return r.decide(id, func(j record) error {
		if j.State != StateFinish {
			if !j.open() {
				return ErrDecided
			}
			ctx, cancel := context.WithTimeout(r.ctx, keepTimeout)
			defer cancel()
			if err := r.callOff(ctx, &j); err != nil {
				return err
			}
			_ = r.payHandover(ctx, &j) // what fails is repeated in the background
			return r.settle(j, DecisionKeep)
		}
		if src, err := r.node(j.From); err == nil {
			if _, err := src.Server(j.Server); !unreachable(err) {
				return ErrNotReleasable
			}
		}
		// Keeping destroys nothing, so another server on the target does not matter.
		if err := r.confirm(j); err != nil && !errors.Is(err, ErrTargetReplaced) {
			return err
		}
		err := r.interrupt(id, false, func(jobs []record, c *record) error {
			if c.State != j.State {
				return ErrNotReleasable // it went on in the meantime
			}
			c.complete(jobs)
			c.Decision, c.Error = DecisionKeep, addLine(c.Error, textMovedWarn)
			return nil
		})
		if err == nil {
			r.audit(id)
		}
		return err
	})
}

// Delete removes the old copy from the source. That needs a complete copy on the target, confirmed by the move and,
// as far as its existence goes, by the target right now.
func (r *Runner) Delete(ctx context.Context, id string) error {
	return r.decide(id, func(j record) error {
		switch {
		case !j.open():
			return ErrDecided
		case r.moving(j.Job):
			return ErrActive
		case !j.Good:
			return ErrNotConfirmed
		}
		if err := r.callOff(ctx, &j); err != nil {
			return err
		}
		if err := r.payHandover(ctx, &j); err != nil {
			return err // the new server may still be locked
		}
		if err := r.confirm(j); err != nil {
			return err
		}
		src, err := r.node(j.From)
		if err != nil {
			return err
		}
		// When the server is not found, an earlier attempt has removed it. The node decides about the rest of it.
		s, err := r.oldCopy(ctx, src, j)
		if err == nil && s.Move == nil {
			return ErrNotOldCopy
		}
		if err != nil && !errors.Is(err, server.ErrNotFound) {
			return err
		}
		if err := src.TransferDelete(ctx, j.Server, id); err != nil && !errors.Is(err, server.ErrNotFound) {
			return failure{textSource, err}
		}
		return r.settle(j, DecisionDeleted)
	})
}

// confirm asks the target whether it has the server and not just another old copy of it.
func (r *Runner) confirm(j record) error {
	switch s, err := r.onTarget(j); {
	case errors.Is(err, server.ErrNotFound):
		return ErrTargetMissing
	case err != nil:
		return fmt.Errorf("%w: %w", ErrTargetUnreachable, err)
	case !j.Same(s):
		return ErrTargetReplaced
	case s.Move != nil && s.Move.Phase == server.MoveMoved:
		return ErrTargetMissing
	}
	return nil
}

// oldCopy returns the source's definition. If the move ended without reaching the source, it is marked as moved now.
func (r *Runner) oldCopy(ctx context.Context, src Node, j record) (*server.Server, error) {
	s, err := src.Server(j.Server)
	if err != nil {
		return nil, failure{textSource, err}
	}
	if s.Move != nil && s.Move.ID != j.ID || s.Move == nil && !j.Same(s) {
		return nil, ErrNotOldCopy
	}
	if s.Move != nil && s.Move.Phase != server.MoveMoved {
		if err := src.TransferMoved(ctx, j.Server, j.ID); err != nil {
			return nil, failure{textMoved, err}
		}
	}
	return s, nil
}

// Release makes the original usable again, stopped. It needs the target's word that the server is gone there. Only if
// the target cannot be reached, force does without; the user has to know that two copies may exist then. That also
// ends a move which waits for a lost target; in this case the rest happens in the background.
//
// It also ends a rollback that waits for a lost source, with force. The original is then unlocked when it returns.
// Until that has happened, Release with force tries it at once, even if the server is on another node by now.
//
// Another server with the same id on the target does not stand in the way, but the original may be the only copy then,
// or the moved one may be elsewhere. That needs force too.
//
// A release that has begun can be completed with force although the target has the server: the original may be free
// already.
func (r *Runner) Release(ctx context.Context, id string, force bool) error {
	return r.decide(id, func(j record) error {
		switch {
		case j.Owed.Unlock:
			return r.unlockLost(ctx, j, force)
		case !j.Active() && !j.open():
			return ErrDecided
		case r.moving(j.Job):
			return ErrActive
		case j.State == StateRollback && j.Cleared:
			return r.abandon(j, force)
		}
		switch s, err := r.onTarget(j); {
		case err == nil && j.open() && !j.Same(s):
			if !force {
				return ErrTargetReplaced
			}
		case err == nil && j.open():
			if !j.Releasing || !force {
				return ErrTargetHasServer
			}
		case j.Active() && (err == nil || errors.Is(err, server.ErrNotFound)), j.State.beforeCommit():
			return stillWorking(j)
		case errors.Is(err, server.ErrNotFound):
		case !unreachable(err):
			return failure{textCheck, err}
		case !force:
			return ErrTargetUnreachable
		}
		if j.Active() {
			return r.interrupt(id, false, func(_ []record, c *record) error {
				if c.State != j.State {
					return ErrNotReleasable // it went on in the meantime
				}
				if c.State != StateRollback {
					c.rollback(textReleased)
				}
				c.Releasing = true
				return nil
			})
		}
		src, err := r.node(j.From)
		if err != nil {
			return err
		}
		if _, err := r.oldCopy(ctx, src, j); err != nil {
			return err
		}
		// Stored first: from now on the old copies of other moves depend on this one, so none of them can be
		// released as well, even if the answer to the unlock is lost.
		if err := r.change(id, false, func(jobs []record, c *record) error {
			c.takeBack(jobs)
			return nil
		}); err != nil {
			return failure{textSave, err}
		}
		if err := src.TransferUnlock(ctx, j.Server, id, false); err != nil {
			if s, perr := src.Server(j.Server); !transient(err) && perr == nil && s.Move != nil && s.Move.ID == id {
				// Refused and still locked: everything is as before, and another copy may be released instead.
				_ = r.change(id, false, func(jobs []record, c *record) error { c.callOff(jobs); return nil })
			}
			return failure{textSource, err}
		}
		if err := r.grantsBack(j); err != nil {
			return failure{textGrants, err}
		}
		return r.settle(j, DecisionReleased)
	})
}

// grantsBack returns the grants to the source, unless the target has another server now: they may be about that one.
func (r *Runner) grantsBack(j record) error {
	if s, err := r.onTarget(j); err == nil && !j.Same(s) {
		return nil
	}
	return r.o.MoveGrants(j.To, j.From, j.Server)
}

// abandon ends a rollback whose target is cleared but whose source is gone. The unlock stays owed.
func (r *Runner) abandon(j record, force bool) error {
	src, err := r.node(j.From)
	if err == nil {
		_, err = src.Server(j.Server)
	}
	if !unreachable(err) {
		return stillWorking(j)
	}
	if !force {
		return ErrSourceUnreachable
	}
	err = r.interrupt(j.ID, false, func(jobs []record, c *record) error {
		if c.State != j.State {
			return ErrNotReleasable // it went on in the meantime
		}
		c.State, c.Decision, c.Waiting, c.Finished, c.Def, c.Sums = StateFailed, DecisionReleased, "", time.Now(), nil, nil
		c.Owed, c.Error = debts{Unlock: true}, addLine(c.Error, textOwedUnlock)
		return nil
	})
	if err == nil {
		r.audit(j.ID)
	}
	return err
}

// unlockLost makes one attempt at the unlock that an abandoned rollback owes. The user knows that two copies may run.
func (r *Runner) unlockLost(ctx context.Context, j record, force bool) error {
	if !force {
		return ErrTwoCopies
	}
	if j.Superseded != "" { // stored, so that the background goes on with it
		if err := r.change(j.ID, false, func(_ []record, c *record) error { c.supersede(""); return nil }); err != nil {
			return failure{textSave, err}
		}
		j.Superseded = ""
	}
	err := r.payUnlock(ctx, &j, true)
	if unreachable(err) {
		return fmt.Errorf("%w: %w", ErrSourceUnreachable, err)
	}
	return err
}

// callOff ends a release with an unclear result in favour of the target. That needs the source's word that the old
// copy is still locked; TransferMoved gives it, because it is refused without the lock.
func (r *Runner) callOff(ctx context.Context, j *record) error {
	if !j.Releasing {
		return nil
	}
	if err := r.try(ctx, j.From, func(ctx context.Context, src Node) error { return src.TransferMoved(ctx, j.Server, j.ID) }); err != nil {
		return failure{textSource, err}
	}
	if err := r.change(j.ID, false, func(jobs []record, c *record) error { c.callOff(jobs); return nil }); err != nil {
		return failure{textSave, err}
	}
	*j, _ = r.get(j.ID)
	return nil
}

// stillWorking explains why an active job cannot be released: usually it just goes on, but a rollback can hang.
func stillWorking(j record) error {
	if j.State == StateRollback && j.Waiting != "" {
		return stuck(j.Waiting)
	}
	return ErrNotReleasable
}

// Close stops all work and leaves the stored states for Resume.
func (r *Runner) Close() {
	r.write.Lock() // a change that is being stored is completed
	r.mu.Lock()
	r.closed = true // before the steps fail, so that none of them can react to it
	r.mu.Unlock()
	r.write.Unlock()
	r.stop()
	done := make(chan struct{})
	go func() { r.tasks.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(closeWait):
	}
}

// hold is a claim on a server. Work in the background has a cancel function and gives way to requests.
type hold struct {
	cancel context.CancelFunc
	done   chan struct{}
}

// claim reserves a server, whatever node or job it is about: two old copies of the same server must not be decided on
// at the same time. cancel marks work in the background, which never waits; it is nil for a request.
func (r *Runner) claim(id string, cancel context.CancelFunc) (release func(), err error) {
	for {
		r.mu.Lock()
		h := r.claims[id]
		if h == nil {
			h = &hold{cancel, make(chan struct{})}
			r.claims[id] = h
			r.mu.Unlock()
			return func() {
				r.mu.Lock()
				defer r.mu.Unlock()
				delete(r.claims, id)
				close(h.done)
			}, nil
		}
		r.mu.Unlock()
		if h.cancel == nil || cancel != nil {
			return nil, ErrBusy
		}
		h.cancel()
		<-h.done
	}
}

// decide runs fn as the only request about the server of a job.
func (r *Runner) decide(id string, fn func(j record) error) error {
	j, ok := r.get(id)
	if !ok {
		return ErrUnknownJob
	}
	release, err := r.claim(j.Server, nil)
	if err != nil {
		return err
	}
	defer release()
	j, _ = r.get(id) // as it is now that nobody else decides
	return fn(j)
}

func (r *Runner) settle(j record, decision string) error {
	err := r.change(j.ID, false, func(_ []record, c *record) error {
		c.Decision = decision
		if decision != DecisionKeep { // there is no old copy any more, and nothing to hand over to
			c.Releasing, c.Taken, c.Owed = false, nil, debts{}
			for _, d := range append(slices.Clone(handover), mark) {
				c.Error = dropLine(c.Error, d.msg)
			}
		}
		return nil
	})
	if err != nil {
		return failure{textSave, err}
	}
	return nil
}

// relocate follows a server that has moved again: old copies left by earlier moves now depend on its new place. That
// includes a release from there whose result was never known.
func relocate(jobs []record, except *record, from, to, toName string) {
	for i := range jobs {
		j := &jobs[i]
		if j.ID != except.ID && j.open() && j.Server == except.Server && (j.To == from || j.Releasing && j.From == from) {
			j.To, j.ToName, j.Releasing = to, toName, false
		}
	}
}

// ---------------- State ----------------

func (r *Runner) find(id string) int {
	return slices.IndexFunc(r.jobs, func(j record) bool { return j.ID == id })
}

func (r *Runner) get(id string) (record, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if i := r.find(id); i >= 0 {
		return r.jobs[i], true
	}
	return record{}, false
}

// store writes a new version of the jobs and makes it valid. If it cannot be stored everything stays as it is, unless
// force is set, which is for changes that Resume would make on its own.
func (r *Runner) store(fn func(jobs []record) ([]record, error), force bool) error {
	r.write.Lock()
	defer r.write.Unlock()
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return ErrClosed
	}
	jobs, err := fn(slices.Clone(r.jobs))
	r.mu.Unlock()
	if err != nil {
		return err
	}
	if err := save(r.o.Path, jobs); err != nil && !force {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.jobs = jobs
	return nil
}

// change is store for one job.
func (r *Runner) change(id string, force bool, fn func(jobs []record, c *record) error) error {
	return r.store(func(jobs []record) ([]record, error) {
		i := slices.IndexFunc(jobs, func(j record) bool { return j.ID == id })
		if i < 0 {
			return nil, ErrUnknownJob
		}
		return jobs, fn(jobs, &jobs[i])
	}, force)
}

// show changes what is only displayed, without storing it.
func (r *Runner) show(id string, fn func(c *record)) {
	r.write.Lock()
	defer r.write.Unlock()
	r.mu.Lock()
	defer r.mu.Unlock()
	if i := r.find(id); i >= 0 {
		fn(&r.jobs[i])
	}
}

// interrupt changes a job from outside and ends the step it is in.
func (r *Runner) interrupt(id string, force bool, fn func(jobs []record, c *record) error) error {
	var cancel context.CancelFunc
	err := r.change(id, force, func(jobs []record, c *record) error {
		cancel = r.live[id] // now, because the next step may have begun by the time change returns
		return fn(jobs, c)
	})
	if err == nil && cancel != nil {
		cancel()
	}
	return err
}

// update changes the job as long as it is still in the state that the running step belongs to.
func (r *Runner) update(j record, force bool, fn func(jobs []record, c *record)) error {
	return r.change(j.ID, force, func(jobs []record, c *record) error {
		if c.State != j.State || c.Releasing != j.Releasing {
			return errStale
		}
		fn(jobs, c)
		return nil
	})
}

// enter leaves the step j for the next state, which has to be stored before anything of it happens. Before commit a
// failure to store ends the move; later it is repeated. It reports whether the job is in the next state now.
func (r *Runner) enter(ctx context.Context, j record, next State, fn func(jobs []record, c *record)) bool {
	for n := 1; ; n++ {
		err := r.update(j, false, func(jobs []record, c *record) {
			c.State, c.Waiting = next, ""
			if fn != nil {
				fn(jobs, c)
			}
		})
		switch {
		case err == nil:
			return true
		case errors.Is(err, errStale), errors.Is(err, ErrClosed), errors.Is(err, ErrUnknownJob):
			return false
		case j.State.beforeCommit():
			r.fail(ctx, j, failure{textSave, err})
			return false
		case !r.wait(ctx, j.ID, n, failure{textSave, err}):
			return false
		}
	}
}

// fail begins the rollback.
func (r *Runner) fail(ctx context.Context, j record, reason error) {
	if j.State.beforeCommit() {
		_ = r.update(j, true, func(_ []record, c *record) { c.rollback(reason.Error()) })
		return
	}
	r.enter(ctx, j, StateRollback, func(_ []record, c *record) { c.Undo, c.Error = j.State, reason.Error() })
}

// wait pauses before the next attempt and shows the reason. It returns false when the step has to end.
func (r *Runner) wait(ctx context.Context, id string, n int, reason error) bool {
	if ctx.Err() != nil {
		return false
	}
	r.show(id, func(c *record) { c.Waiting = reason.Error() })
	return pause(ctx, r.o.Backoff(n))
}

// pause returns false when ctx ends first.
func pause(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// progress counts relayed bytes. The archive is a little larger than the data, so the total is the limit.
func (r *Runner) progress(id string, n int) {
	r.show(id, func(c *record) { c.Copied = min(c.Copied+int64(n), c.Total) })
	r.write.Lock()
	due := time.Since(r.saved) >= saveEvery
	if due {
		r.saved = time.Now()
	}
	r.write.Unlock()
	if due { // only the display depends on it
		_ = r.store(func(jobs []record) ([]record, error) { return jobs, nil }, true)
	}
}

// ---------------- Steps ----------------

// spawn starts the goroutine of a job. The caller holds r.mu.
func (r *Runner) spawn(id string) {
	r.live[id] = func() {}
	r.tasks.Go(func() {
		for {
			r.mu.Lock()
			i := r.find(id)
			if r.closed || i < 0 || !r.jobs[i].Active() && r.jobs[i].Owed == (debts{}) {
				delete(r.live, id)
				r.mu.Unlock()
				return
			}
			j := r.jobs[i]
			ctx, cancel := context.WithCancel(r.ctx)
			r.live[id] = cancel
			r.mu.Unlock()
			r.step(ctx, j)
			cancel()
		}
	})
}

// step does the work of one state and enters the next one.
func (r *Runner) step(ctx context.Context, j record) {
	if j.resumed && (j.State == StateCommit || j.State == StateStart) && !r.stillOurs(ctx, j) {
		return
	}
	switch j.State {
	case StateCommit:
		r.commit(ctx, j)
	case StateStart:
		r.start(ctx, j)
	case StateFinish:
		r.finish(ctx, j)
	case StateRollback:
		r.undo(ctx, j)
	case StateDone, StateFailed, StateCancelled:
		r.repay(ctx, j)
	default:
		if err := r.forward(ctx, j); err != nil {
			r.fail(ctx, j, err)
		}
	}
}

// stillOurs makes sure that a job from the file does not start a second copy: the user may have released the original
// since the file was written. Then the job ends like that release. A source that does not answer holds up the move
// only for a while. It returns false when the step has to end.
func (r *Runner) stillOurs(ctx context.Context, j record) bool {
	for n := 1; n <= refusals; n++ {
		src, err := r.node(j.From)
		if err == nil {
			var s *server.Server
			if s, err = src.Server(j.Server); err == nil && j.Same(s) && (s.Move == nil || s.Move.ID != j.ID) {
				r.enter(ctx, j, StateRollback, func(_ []record, c *record) {
					c.rollback(textReleased)
					c.Undo, c.Releasing = j.State, true
				})
				return false
			}
		}
		if !unreachable(err) {
			break
		}
		if !r.wait(ctx, j.ID, n, failure{textSource, err}) {
			return false
		}
	}
	return true
}

// forward does the steps before commit. Any error ends the move.
func (r *Runner) forward(ctx context.Context, j record) error {
	src, err := r.node(j.From)
	if err != nil {
		return failure{textSource, err}
	}
	dst, err := r.node(j.To)
	if err != nil {
		return failure{textCheck, err}
	}
	switch j.State {
	case StatePrepare:
		return r.prepare(ctx, j, src, dst)
	case StateLock:
		s, err := src.TransferLock(ctx, j.Server, server.Move{ID: j.ID, Phase: server.MoveMoving, To: j.To, ToName: j.ToName})
		if err != nil {
			return failure{textLock, err}
		}
		if s == nil || s.Move == nil || s.Move.ID != j.ID {
			return failure{textLock, nil}
		}
		r.enter(ctx, j, StateCopy, func(_ []record, c *record) {
			c.Locked, c.WasRunning, c.Born = true, s.Move.WasRunning, r.born(j, s)
			c.Def = definition(s, c.Job)
		})
	case StateCopy:
		sums := map[string]string{}
		for _, part := range transferParts {
			if sums[part], err = relay(ctx, src, dst, j.Server, j.ID, part, func(n int) { r.progress(j.ID, n) }); err != nil {
				return err
			}
		}
		r.enter(ctx, j, StateVerify, func(_ []record, c *record) { c.Sums = sums })
	case StateVerify:
		for _, part := range transferParts {
			sum, err := dst.TransferDigest(ctx, j.Server, j.ID, part)
			if err != nil {
				return failure{textVerify, err}
			}
			if want := j.Sums[part]; want == "" || sum != want {
				return failure{textDigest, nil}
			}
		}
		// The staged server is not visible on the target yet, so grants on it belong to an earlier one. Later they
		// could be new.
		for n := 1; ; n++ {
			err := r.o.MoveGrants("", j.To, j.Server)
			if err == nil {
				break
			}
			if !r.wait(ctx, j.ID, n, failure{textGrants, err}) {
				return nil // cancelled or closed
			}
		}
		r.enter(ctx, j, StateCommit, nil)
	}
	return nil
}

func (r *Runner) prepare(ctx context.Context, j record, src, dst Node) error {
	s, err := src.Server(j.Server)
	if err != nil {
		return failure{textSource, err}
	}
	if s.Move != nil {
		return failure{textSource, manager.ErrMoving}
	}
	info, err := src.TransferSource(ctx, j.Server)
	if err != nil {
		return failure{textSource, err}
	}
	r.mu.Lock()
	j.Born = r.born(j, s)
	r.mu.Unlock()
	def := definition(s, j.Job)
	rep, err := dst.TransferCheck(ctx, api.TransferCheck{Server: def, Bytes: info.Bytes, BindIPs: r.o.BindIPs(j.To)})
	if err != nil {
		return failure{textCheck, err}
	}
	if len(rep.Errors) > 0 {
		return failure{textBlocked, errors.New(strings.Join(rep.Errors, " · "))}
	}
	if err := r.update(j, false, func(_ []record, c *record) {
		c.Total, c.WasRunning, c.ExternalData, c.Staged = info.Bytes, info.Running, info.ExternalData, true
		c.Born = j.Born
	}); err != nil {
		return failure{textSave, err}
	}
	if err := dst.TransferPrepare(ctx, def, j.ID); err != nil {
		return failure{textPrepare, err}
	}
	r.enter(ctx, j, StateLock, nil)
	return nil
}

// born is the date by which the server s of the source is recognised on the target. A server that has none gets one,
// the same in all its moves, so that old copies of earlier moves still belong to it. The caller holds r.mu.
func (r *Runner) born(j record, s *server.Server) time.Time {
	if !s.CreatedAt.IsZero() {
		return s.CreatedAt
	}
	for _, o := range slices.Backward(r.jobs) {
		if o.Server == j.Server && !o.Born.IsZero() && (o.ID == j.ID || o.From == j.From || o.To == j.From) {
			return o.Born
		}
	}
	return j.Created.UTC().Round(0)
}

// definition is what the target stores: the same server at its new address, in the target's own data folder.
func definition(s *server.Server, j Job) *server.Server {
	c := *s
	c.Port, c.BindIP, c.DataDir, c.DataVol, c.Move, c.CreatedAt = j.Port, j.BindIP, "", "", nil, j.Born
	return &c
}

// commit hands the server over. Its result can be unclear, so only a reachable target without the definition leads
// back; the abort in the rollback then makes sure that a late commit finds nothing to complete.
func (r *Runner) commit(ctx context.Context, j record) {
	for n, refused := 1, 0; ; n++ {
		err := r.try(ctx, j.To, func(ctx context.Context, dst Node) error { return dst.TransferCommit(ctx, j.Def, j.ID) })
		if err == nil {
			r.enter(ctx, j, StateStart, func(_ []record, c *record) { c.Good = true })
			return
		}
		err = failure{textCommit, err}
		if ctx.Err() == nil && !transient(err) {
			_, perr := r.onTarget(j)
			if perr == nil {
				refused++
			}
			if errors.Is(perr, server.ErrNotFound) || refused >= refusals {
				r.fail(ctx, j, err)
				return
			}
		}
		if !r.wait(ctx, j.ID, n, err) {
			return
		}
	}
}

func (r *Runner) start(ctx context.Context, j record) {
	if !j.WasRunning || j.Def == nil || j.Def.Suspended {
		r.enter(ctx, j, StateFinish, func(_ []record, c *record) { c.handOver() })
		return
	}
	for n, refused := 1, 0; ; n++ {
		ran := false // with an error: it may have run
		err := r.try(ctx, j.To, func(ctx context.Context, dst Node) (err error) {
			ran, err = dst.TransferStart(ctx, j.Server, j.ID)
			return err
		})
		if ran && err != nil && !transient(err) {
			// Stored at once: when it is repeated the node only says that the container has run.
			refused++
			_ = r.update(j, true, func(_ []record, c *record) { c.Error = text(textStartWarn, err) })
		}
		// Once it may have run the new copy may have changed, so there is no way back. A start that keeps failing
		// is then left to the user.
		if err == nil || refused >= refusals {
			r.enter(ctx, j, StateFinish, func(_ []record, c *record) { c.handOver() })
			return
		}
		err = failure{textStart, err}
		if ctx.Err() == nil && !ran && !transient(err) {
			// The target has answered. If it is wrong about ran, the abort answers ErrHasRun.
			if _, perr := r.onTarget(j); perr == nil || errors.Is(perr, server.ErrNotFound) {
				r.fail(ctx, j, err)
				return
			}
		}
		if !r.wait(ctx, j.ID, n, err) {
			return
		}
	}
}

// debt is one step that is owed.
type debt struct {
	msg  string // why it is still owed
	flag func(*debts) *bool
	do   func(r *Runner, ctx context.Context, j record) error
}

var (
	// handover has to be paid before the new server is usable and the original may be deleted.
	handover = []debt{
		{textGrants, func(d *debts) *bool { return &d.Grants }, func(r *Runner, _ context.Context, j record) error {
			if over, err := r.overtaken(j); over || err != nil {
				return err
			}
			return r.o.MoveGrants(j.From, j.To, j.Server)
		}},
		{textFinish, func(d *debts) *bool { return &d.Finish }, func(r *Runner, ctx context.Context, j record) error {
			if over, err := r.overtaken(j); over || err != nil {
				return err
			}
			return r.try(ctx, j.To, func(ctx context.Context, dst Node) error { return dst.TransferFinish(ctx, j.Server, j.ID) })
		}},
	}
	mark = debt{textMoved, func(d *debts) *bool { return &d.Moved }, func(r *Runner, ctx context.Context, j record) error {
		return r.try(ctx, j.From, func(ctx context.Context, src Node) error {
			err := src.TransferMoved(ctx, j.Server, j.ID)
			if err == nil || transient(err) {
				return err
			}
			if s, perr := src.Server(j.Server); perr == nil && (s.Move == nil || s.Move.ID != j.ID) {
				return nil // unlocked by hand: there is nothing to mark
			}
			return err
		})
	}}
)

// overtaken reports whether there is nothing to hand over any more: the target's server is gone or another one, or
// the original is in use again. The latter counts for nothing if this job has unlocked it by mistake.
func (r *Runner) overtaken(j record) (bool, error) {
	s, err := r.onTarget(j)
	switch {
	case errors.Is(err, server.ErrNotFound):
		return true, nil
	case err != nil:
		return false, err
	case !j.Same(s):
		return true, nil
	case j.Loose:
		return false, nil
	}
	src, err := r.node(j.From)
	if err != nil {
		return false, nil // a lost source does not hold up the target
	}
	s, err = src.Server(j.Server)
	return err == nil && (s.Move == nil || s.Move.ID != j.ID), nil
}

// pay makes one attempt at a step if it is owed. During a release nothing is: the server goes back to the source.
func (r *Runner) pay(ctx context.Context, j *record, d debt) error {
	if !*d.flag(&j.Owed) || j.Releasing {
		return nil
	}
	if err := d.do(r, ctx, *j); err != nil && !errors.Is(err, server.ErrNotFound) { // removed by hand: nothing left to mark
		return failure{d.msg, err}
	}
	*d.flag(&j.Owed) = false
	_ = r.change(j.ID, true, func(_ []record, c *record) error {
		*d.flag(&c.Owed) = false
		if c.Error = dropLine(c.Error, d.msg); d.msg == mark.msg {
			c.Error = dropLine(c.Error, textMovedWarn)
		}
		return nil
	})
	return nil
}

func (r *Runner) payHandover(ctx context.Context, j *record) error {
	var first error
	for _, d := range handover {
		if err := r.pay(ctx, j, d); first == nil {
			first = err
		}
	}
	return first
}

// repay repeats what an ended job still owes. It gives way to requests about the server.
func (r *Runner) repay(ctx context.Context, j record) {
	for n := 1; j.Owed != (debts{}); n++ {
		if !pause(ctx, slowdown*r.o.Backoff(n)) {
			return
		}
		round, cancel := context.WithCancel(ctx)
		if release, err := r.claim(j.Server, cancel); err == nil {
			j, _ = r.get(j.ID) // a request may have changed it
			_ = r.payHandover(round, &j)
			_ = r.pay(round, &j, mark)
			_ = r.payUnlock(round, &j, false)
			release()
		}
		cancel()
		if j.Active() {
			return // it has turned out that the move was completed
		}
	}
}

// payUnlock unlocks an original whose node was lost when the user ended the rollback, stopped, because it may have
// been away for long. If the server is on another node by now it stays locked. The debt ends when the lock is gone.
// If the lock says that the move was completed after all, only force unlocks it; otherwise the job goes forward.
func (r *Runner) payUnlock(ctx context.Context, j *record, force bool) error {
	if !j.Owed.Unlock {
		return nil
	}
	completed, born := false, j.Born
	err := r.try(ctx, j.From, func(ctx context.Context, src Node) error {
		s, err := src.Server(j.Server)
		if errors.Is(err, server.ErrNotFound) || err == nil && s.Move != nil && s.Move.ID != j.ID {
			return nil
		}
		if err != nil {
			return err
		}
		if j.Superseded != "" {
			if s.Move != nil {
				return ErrTargetHasServer
			}
			return nil
		}
		if s.Move != nil && s.Move.Phase == server.MoveMoved && j.Undo != StateFinish && !force {
			r.mu.Lock()
			completed, born = true, r.born(*j, s)
			r.mu.Unlock()
			return nil
		}
		if err := src.TransferUnlock(ctx, j.Server, j.ID, false); err != nil || j.Undo != StateFinish {
			return err
		}
		return r.grantsBack(*j)
	})
	if err != nil {
		return failure{textUnlock, err}
	}
	if completed {
		err := r.change(j.ID, false, func(_ []record, c *record) error { c.Born = born; c.goAhead(""); return nil })
		*j, _ = r.get(j.ID)
		return err
	}
	j.Owed.Unlock = false
	return r.change(j.ID, true, func(_ []record, c *record) error {
		c.Owed.Unlock, c.Error = false, dropLine(dropLine(c.Error, textOwedUnlock), textSuperseded)
		return nil
	})
}

// finish hands the server over to the target. The mark on the source changes nothing about its lock, so a source that
// was switched off after the move holds up neither the grants nor the target. What a reachable node keeps refusing
// becomes a warning and stays owed, see repay.
func (r *Runner) finish(ctx context.Context, j record) {
	refused := map[string]int{}
	for n := 1; ; n++ {
		var waiting error
		down := false
		for _, d := range append(slices.Clone(handover), mark) {
			err := r.pay(ctx, &j, d)
			if ctx.Err() != nil {
				return
			}
			if err == nil {
				continue
			}
			source := d.msg == mark.msg
			if !transient(err) || source && errors.Is(err, errNoNode) { // a removed node hardly comes back
				if refused[d.msg]++; refused[d.msg] == refusals {
					_ = r.update(j, true, func(_ []record, c *record) { c.Error = addLine(c.Error, err.Error()) })
				}
			}
			if refused[d.msg] < refusals {
				waiting = err
				down = source && unreachable(err)
			}
		}
		if waiting == nil {
			break
		}
		r.show(j.ID, func(c *record) { c.sourceDown = down })
		if !r.wait(ctx, j.ID, n, waiting) {
			return
		}
	}
	if r.enter(ctx, j, StateDone, func(jobs []record, c *record) { c.complete(jobs) }) {
		r.audit(j.ID)
	}
}

// undo clears the target and gives the original back. Before commit the two do not depend on each other, so a lost
// target does not keep the server down. After commit the target has to confirm first that it has no copy any more,
// however long that takes; only a container that has run turns the job forward again.
//
// After an unclear TransferLock the lock may still arrive. While the node carries it out, TransferUnlock answers
// ErrBusy and is repeated. A request the node has not begun with can only sit in its socket, because the runner has
// given it up; a node that answers others also reads that one within moments. So the source counts as free when it
// has said so quietAnswers times in a row, with the pauses of Backoff in between, and a lock that shows up until then
// is removed like any other.
//
// A job from the file may be older than what the nodes have done since, for example when migrations.json was restored
// from a backup. So it asks first: the source, whether it is marked as moved or gone (see completed), and before commit
// also the target. As long as that has the server, the original stays locked until the abort has removed it. If the
// target does not answer, the original comes back after a while. A target that turns out to have the server for good
// always turns the job forward.
func (r *Runner) undo(ctx context.Context, j record) {
	committed := !j.Undo.beforeCommit()
	asked := !j.resumed || j.Cleared || j.Releasing // the source has said how far the move got
	j.Cleared = j.Cleared || !j.Staged || j.Releasing
	j.Unlocked = j.Unlocked || asked && j.Undo == StatePrepare
	seen, lost, still := false, 0, 0 // the target: whether it had the server, unanswered questions, aborts without effect
	quiet, wanted := 0, 1
	if j.Undo == StateLock {
		wanted = quietAnswers
	}
	// keep stores what has been achieved, so that a restart does not have to repeat it.
	keep := func(note string) {
		j.Error = addLine(j.Error, note)
		_ = r.update(j, true, func(_ []record, c *record) {
			c.Good, c.Locked, c.Cleared, c.Unlocked, c.WasRunning, c.Error = j.Good, j.Locked, j.Cleared, j.Unlocked, j.WasRunning, j.Error
			c.Staged, c.Touched, c.Loose, c.Born = j.Staged, j.Touched, j.Loose, j.Born
		})
	}
	ahead := func(note string) {
		r.enter(ctx, j, StateFinish, func(_ []record, c *record) { c.Born = j.Born; c.goAhead(note) })
	}
	if j.Cleared {
		keep("")
	}
	for n, refused := 1, 0; ; n++ {
		var waiting error
		down, hold := false, false
		if !asked {
			done, err := r.completed(&j)
			if done {
				ahead("")
				return
			}
			if asked = err == nil; asked {
				keep("")
			} else {
				waiting, down, hold = failure{textUnlock, err}, unreachable(err), true
			}
		}
		if !committed && j.resumed && !j.Cleared {
			switch s, err := r.onTarget(j); {
			case err == nil && j.Same(s):
				seen, hold = true, true
			case err != nil && !errors.Is(err, server.ErrNotFound):
				if lost++; lost < refusals {
					hold = true
				} else if !hold && !j.Loose && !j.Unlocked && j.held {
					j.Loose = true
					keep("")
				}
			}
		}
		unlock := func() {
			if j.Unlocked || hold || committed && !j.Cleared {
				return
			}
			note, err := r.unlock(ctx, &j, !committed || !j.Releasing, keep)
			if err != nil {
				quiet, waiting, down = 0, failure{textUnlock, err}, unreachable(err)
				return
			}
			j.Locked = false
			if quiet++; quiet >= wanted {
				j.Unlocked = true
			} else {
				waiting = failure{textSettle, nil}
			}
			keep(note)
		}
		if !committed {
			unlock()
		}
		if !j.Cleared {
			err := r.try(ctx, j.To, func(ctx context.Context, dst Node) error { return dst.TransferAbort(ctx, j.Server, j.ID) })
			if errors.Is(err, manager.ErrHasRun) {
				if note := addLine(textStartWarn, j.Error); committed {
					ahead(note)
				} else {
					ahead("")
				}
				return
			}
			if err != nil && !j.Touched && !untouched(err) { // it may have stopped halfway
				j.Good, j.Touched = false, true
				keep("")
			}
			gone := !committed && !j.resumed
			var perr error
			if !gone {
				var s *server.Server
				s, perr = r.onTarget(j)
				gone = errors.Is(perr, server.ErrNotFound) || perr == nil && !j.Same(s)
			}
			if err == nil && perr == nil && !gone && j.resumed {
				// Nothing of this move is left to abort, but the server is there: it was finished.
				if still++; still >= refusals {
					ahead("")
					return
				}
			}
			if err != nil && gone && !transient(err) {
				refused++
			}
			switch {
			case gone && err == nil:
				j.Cleared = true
				asked = asked || committed || seen // a mark on the source is out of date now
				keep("")
			case gone && refused >= refusals: // files without a definition are no server, they must not keep the original locked
				j.Cleared = true
				keep(text(textLeftovers, err))
			case err == nil:
				waiting = failure{textAbort, perr}
			default:
				waiting = failure{textAbort, err}
			}
		}
		held := hold
		if hold = !asked; committed || held && j.Cleared {
			unlock()
		}
		if j.Cleared && j.Unlocked {
			break
		}
		r.show(j.ID, func(c *record) { c.sourceDown = down })
		if !r.wait(ctx, j.ID, n, waiting) {
			return
		}
	}
	if j.Releasing && j.Undo == StateFinish || seen { // before finish they have not moved, unless the file was too old
		for n := 1; ; n++ {
			err := r.grantsBack(j)
			if err == nil {
				break
			}
			if !r.wait(ctx, j.ID, n, failure{textGrants, err}) {
				return
			}
		}
	}
	state := StateFailed
	if j.Cancelled {
		state = StateCancelled
	}
	if r.enter(ctx, j, state, func(_ []record, c *record) {
		c.Finished, c.Def, c.Sums = time.Now(), nil, nil
		if c.Releasing {
			c.Decision = DecisionReleased
		}
	}) {
		r.audit(j.ID)
	}
}

// completed asks the source whether the move of a job from the file was completed after the file was written.
func (r *Runner) completed(j *record) (bool, error) {
	src, err := r.node(j.From)
	if err != nil {
		return false, err
	}
	s, err := src.Server(j.Server)
	if unreachable(err) {
		return false, err
	}
	switch {
	case err == nil && s.Move != nil && s.Move.ID == j.ID:
		j.Staged, j.held = true, true // staged before the lock
		if j.Born.IsZero() {
			r.mu.Lock()
			j.Born = r.born(*j, s)
			r.mu.Unlock()
		}
		if s.Move.Phase == server.MoveMoved && !j.Touched {
			return true, nil
		}
		j.Cleared = false
	case errors.Is(err, server.ErrNotFound), err == nil && !j.Same(s):
		// The old copy is gone, so what the target has must stay.
		if j.Born.IsZero() {
			break // nothing was copied when the file was written, so nothing will be removed
		}
		if s, err := r.onTarget(*j); unreachable(err) {
			return false, err
		} else if err == nil && j.Same(s) && !j.Touched {
			return true, nil
		}
	case err != nil:
		return false, err
	case j.Undo == StatePrepare:
		j.Unlocked = true // never locked
	}
	return false, nil
}

// unlock frees the source and, with restart, starts the server if it ran before. The lock knows that best: the answer
// to TransferLock may never have arrived. A start is only asked for if the lock was seen. note is set when the source
// is free but the start is in doubt.
func (r *Runner) unlock(ctx context.Context, j *record, restart bool, keep func(note string)) (note string, err error) {
	err = r.try(ctx, j.From, func(ctx context.Context, src Node) error {
		s, err := src.Server(j.Server)
		if err != nil {
			return err
		}
		locked := s.Move != nil && s.Move.ID == j.ID
		if locked && (!j.Locked || s.Move.WasRunning != j.WasRunning) {
			j.Locked, j.WasRunning = true, s.Move.WasRunning
			keep("")
		}
		start := restart && j.Locked && j.WasRunning && !s.Suspended
		if start && !locked {
			note = textNotRestarted // an earlier attempt has unlocked it; this one is the repetition
		}
		err = src.TransferUnlock(ctx, j.Server, j.ID, start)
		if err == nil || transient(err) { // busy can also mean that the lock is just being set
			return err
		}
		if s, perr := src.Server(j.Server); perr != nil || s.Move != nil && s.Move.ID == j.ID {
			return err
		}
		if start {
			note = text(textNotRestarted, err)
			if locked {
				if err := src.TransferUnlock(ctx, j.Server, j.ID, true); transient(err) {
					return err
				}
			}
		}
		return nil
	})
	if errors.Is(err, server.ErrNotFound) { // removed by hand
		err = nil
	}
	return note, err
}

// audit records the end of a job.
func (r *Runner) audit(id string) {
	j, ok := r.Get(id)
	if !ok {
		return
	}
	outcome := "fail"
	if j.State == StateDone {
		outcome = "ok"
	}
	r.o.Audit(j, "server.move.finish", outcome)
}

// ---------------- Nodes ----------------

func (r *Runner) node(id string) (Node, error) {
	if n, ok := r.o.Node(id); ok {
		return n, nil
	}
	return nil, errNoNode
}

// try makes one attempt of a repeatable step; the node is looked up each time because its connection may change.
func (r *Runner) try(ctx context.Context, id string, fn func(context.Context, Node) error) error {
	n, err := r.node(id)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, stepTimeout)
	defer cancel()
	return fn(ctx, n)
}

// onTarget asks the target for the server. Only server.ErrNotFound means that it is not there.
func (r *Runner) onTarget(j record) (*server.Server, error) {
	n, err := r.node(j.To)
	if err != nil {
		return nil, err
	}
	return n.Server(j.Server)
}

// unreachable reports whether err says nothing about the server because the node itself could not be asked.
func unreachable(err error) bool {
	for _, e := range []error{errNoNode, context.DeadlineExceeded, context.Canceled, io.EOF, io.ErrUnexpectedEOF,
		remote.ErrUnauthorized, remote.ErrFingerprint, remote.ErrAPIVersion} {
		if errors.Is(err, e) {
			return true
		}
	}
	// Not net.Error: the errors of the file system implement that as well.
	var ue *url.Error
	var oe *net.OpError
	return errors.As(err, &ue) || errors.As(err, &oe)
}

// transient reports whether the same request can succeed later without anybody changing something about the server.
func transient(err error) bool { return unreachable(err) || errors.Is(err, manager.ErrBusy) }

// untouched reports whether a node has certainly done nothing: it was busy, or the request never got to it.
func untouched(err error) bool {
	var oe *net.OpError
	for _, e := range []error{manager.ErrBusy, errNoNode, remote.ErrUnauthorized, remote.ErrFingerprint, remote.ErrAPIVersion} {
		if errors.Is(err, e) {
			return true
		}
	}
	return errors.As(err, &oe) && oe.Op == "dial"
}
