package migrate

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"cubeherd/internal/api"
	"cubeherd/internal/manager"
	"cubeherd/internal/server"
)

type rig struct {
	*Runner
	w    *world
	path string
	dead *dead
}

func open(t *testing.T, w *world, path string) *rig {
	t.Helper()
	d := &dead{}
	r, err := New(Options{
		Path: path,
		Node: func(id string) (Node, bool) {
			w.mu.Lock()
			defer w.mu.Unlock()
			n, ok := w.nodes[id]
			return link{n, d}, ok && !n.removed
		},
		BindIPs:    func(node string) []string { return []string{"10.0.0." + node} },
		MoveGrants: func(from, to, _ string) error { return w.moveGrants(d, from, to) },
		Audit: func(j Job, action, outcome string) {
			w.set(func() { w.audits = append(w.audits, action+" "+outcome+" "+string(j.State)) })
		},
		Backoff: func(int) time.Duration { return time.Millisecond },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close(); w.check(t) })
	return &rig{r, w, path, d}
}

func setup(t *testing.T, running bool) *rig {
	t.Helper()
	return open(t, newWorld(running), filepath.Join(t.TempDir(), "migrations.json"))
}

func (r *rig) begin(t *testing.T) string {
	t.Helper()
	j, err := r.Start(Job{Server: "smp", Name: "SMP", From: "a", FromName: "A", To: "b", ToName: "B", Port: 25570, BindIP: "10.0.0.2"})
	if err != nil {
		t.Fatal(err)
	}
	return j.ID
}

func until(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("timeout: %s", what)
}

func (r *rig) wait(t *testing.T, id string, want State) Job {
	t.Helper()
	var j Job
	for end := time.Now().Add(10 * time.Second); ; time.Sleep(time.Millisecond) {
		if j, _ = r.Get(id); !j.Active() {
			break
		}
		if time.Now().After(end) {
			t.Fatalf("job hangs: %+v\n%v", j, r.w.calls)
		}
	}
	if j.State != want {
		t.Fatalf("state %s (%s), want %s", j.State, j.Error, want)
	}
	if j.Finished.IsZero() || j.Waiting != "" {
		t.Fatalf("a finished job has a time and waits for nothing: %+v", j)
	}
	return j
}

// moved asserts the result of a completed move.
func (r *rig) moved(t *testing.T, running bool) {
	t.Helper()
	r.w.mu.Lock()
	defer r.w.mu.Unlock()
	a, b := r.w.nodes["a"], r.w.nodes["b"]
	if s := a.servers["smp"]; s == nil || s.Move == nil || s.Move.Phase != server.MoveMoved || a.running {
		t.Fatalf("source should stay locked as moved: %+v", s)
	}
	s := b.servers["smp"]
	if s == nil || s.Move != nil || s.DataDir != "" || s.Port != 25570 || s.BindIP != "10.0.0.2" || len(s.ExtraEnv) != 1 {
		t.Fatalf("wrong definition on the target: %+v", s)
	}
	if b.running != running || b.marker != "" || string(b.data[api.PartData]) != string(parts[api.PartData]) {
		t.Fatalf("target: running %v marker %q", b.running, b.marker)
	}
	if r.w.grants != "b" || r.w.stale {
		t.Fatalf("grants on %q, stale %v", r.w.grants, r.w.stale)
	}
}

// restored asserts that a failed or cancelled move left the original as it was.
func (r *rig) restored(t *testing.T, running bool) {
	t.Helper()
	r.w.mu.Lock()
	defer r.w.mu.Unlock()
	a, b := r.w.nodes["a"], r.w.nodes["b"]
	if s := a.servers["smp"]; s == nil || s.Move != nil || a.running != running {
		t.Fatalf("source should be free, running=%v: %+v running=%v", running, s, a.running)
	}
	if b.servers["smp"] != nil || b.marker != "" || b.running {
		t.Fatalf("the target keeps leftovers: %+v", b)
	}
	if r.w.grants != "a" {
		t.Fatalf("grants on %q", r.w.grants)
	}
}

// fail makes call return err, before or after its effect, for the first n times (n < 0: always).
func (w *world) fail(call string, after bool, n int, err error) {
	w.set(func() {
		w.hook = func(_ context.Context, c string, a bool) error {
			w.mu.Lock()
			defer w.mu.Unlock()
			if c != call || a != after || n == 0 {
				return nil
			}
			n--
			return err
		}
	})
}

var beforeCommit = []string{"a.Source", "b.Check", "b.Prepare", "a.Lock", "a.Export", "b.Import", "b.Imported", "b.Digest"}

func TestMove(t *testing.T) {
	for _, c := range []struct {
		name               string
		running, suspended bool
	}{{"running", true, false}, {"stopped", false, false}, {"suspended", false, true}} {
		t.Run(c.name, func(t *testing.T) {
			r := setup(t, c.running)
			r.w.nodes["a"].servers["smp"].Suspended = c.suspended
			j := r.wait(t, r.begin(t), StateDone)
			r.moved(t, c.running)
			if j.WasRunning != c.running || j.Decision != "" || j.Error != "" || j.ExternalData != "/srv/old" || j.Total == 0 || j.Copied != j.Total {
				t.Fatalf("%+v", j)
			}
			if got := r.w.count("b.Start"); got != map[bool]int{true: 1}[c.running] {
				t.Fatalf("%d starts", got)
			}
			if r.w.nodes["b"].servers["smp"].Suspended != c.suspended {
				t.Fatal("Suspended must travel along")
			}
			if ck := r.w.nodes["b"].check; ck.Bytes != j.Total || !slices.Equal(ck.BindIPs, []string{"10.0.0.b"}) || ck.Server.Port != 25570 {
				t.Fatalf("check got %+v", ck)
			}
			until(t, "audit", func() bool { r.w.mu.Lock(); defer r.w.mu.Unlock(); return len(r.w.audits) == 1 })
			if r.w.audits[0] != "server.move.finish ok done" {
				t.Fatal(r.w.audits)
			}
		})
	}
}

func TestSuspendedIsNotStartedEvenIfItRan(t *testing.T) {
	r := setup(t, true)
	r.w.nodes["a"].servers["smp"].Suspended = true // running and suspended: the definition decides
	r.wait(t, r.begin(t), StateDone)
	r.moved(t, false)
}

func TestFailureBeforeTheSwitchRollsBack(t *testing.T) {
	for _, call := range beforeCommit {
		for _, running := range []bool{true, false} {
			for _, after := range []bool{false, true} {
				for _, err := range []error{errRefused, errDown} {
					r := setup(t, running)
					r.w.fail(call, after, 1, err)
					j := r.wait(t, r.begin(t), StateFailed)
					r.restored(t, running)
					if !strings.Contains(j.Error, err.Error()) {
						t.Fatalf("%s: error %q", call, j.Error)
					}
					if r.w.count("b.Commit") != 0 || r.w.nodes["a"].started > 1 {
						t.Fatalf("%s: %v", call, r.w.calls)
					}
				}
			}
		}
	}
}

func TestTargetReportBlocks(t *testing.T) {
	r := setup(t, true)
	r.w.nodes["b"].report = api.TransferReport{Errors: []string{"Port belegt", "Platte voll"}, Warnings: []string{"RAM"}}
	j := r.wait(t, r.begin(t), StateFailed)
	r.restored(t, true)
	if !strings.Contains(j.Error, "Port belegt") || !strings.Contains(j.Error, "Platte voll") || strings.Contains(j.Error, "RAM") {
		t.Fatal(j.Error)
	}
	if r.w.count("a.Lock")+r.w.count("b.Prepare")+r.w.count("a.Unlock") != 0 {
		t.Fatalf("nothing may be touched: %v", r.w.calls)
	}
}

func TestDigestMismatch(t *testing.T) {
	r := setup(t, true)
	r.w.set(func() {
		r.w.hook = func(_ context.Context, call string, after bool) error {
			if call == "b.Digest" && !after {
				r.w.set(func() { r.w.nodes["b"].data[api.PartBackups] = []byte("bitrot") })
			}
			return nil
		}
	})
	if j := r.wait(t, r.begin(t), StateFailed); j.Error != textDigest {
		t.Fatal(j.Error)
	}
	r.restored(t, true)
}

func TestCopyReportsTheSideThatFailed(t *testing.T) {
	r := setup(t, true)
	r.w.nodes["a"].tarFails = true
	if j := r.wait(t, r.begin(t), StateFailed); !strings.Contains(j.Error, "tar: disk error") {
		t.Fatal(j.Error)
	}
	if r.w.count("b.Imported") != 0 {
		t.Fatal("a cut stream must not look complete to the target")
	}
	r.restored(t, true)
}

func TestSourceComesBackWhileTheTargetIsGone(t *testing.T) {
	r := setup(t, true)
	r.w.set(func() {
		r.w.hook = func(_ context.Context, call string, after bool) error {
			if call == "b.Import" && !after {
				r.w.set(func() { r.w.nodes["b"].down = true })
			}
			return nil
		}
	})
	id := r.begin(t)
	until(t, "source free", func() bool {
		r.w.mu.Lock()
		defer r.w.mu.Unlock()
		a := r.w.nodes["a"]
		return a.running && a.servers["smp"].Move == nil && r.w.nodes["b"].down
	})
	until(t, "waiting", func() bool { j, _ := r.Get(id); return j.State == StateRollback && j.Waiting != "" })
	if !r.NodeBusy("a") || !r.NodeBusy("b") || r.NodeBusy("c") {
		t.Fatal("both nodes are busy until the rollback is complete")
	}
	r.w.set(func() { r.w.nodes["b"].down = false })
	r.wait(t, id, StateFailed)
	r.restored(t, true)
	if r.w.nodes["a"].started != 1 || r.NodeBusy("b") {
		t.Fatalf("started %d times", r.w.nodes["a"].started)
	}
}

func TestStart(t *testing.T) {
	t.Run("never ran", func(t *testing.T) {
		r := setup(t, true)
		r.w.fail("b.Start", false, 1, errRefused)
		j := r.wait(t, r.begin(t), StateFailed)
		r.restored(t, true)
		if !strings.Contains(j.Error, errRefused.Error()) {
			t.Fatal(j.Error)
		}
	})
	t.Run("ran and failed", func(t *testing.T) {
		r := setup(t, true)
		w := r.w
		r.Close()
		r2 := open(t, w, r.path)
		r2.o.Node = func(id string) (Node, bool) { return ranNode{link{w.nodes[id], r2.dead}}, true }
		j := r2.wait(t, r2.begin(t), StateDone)
		r2.moved(t, true)
		if !strings.Contains(j.Error, errRefused.Error()) {
			t.Fatal("the warning is missing")
		}
	})
	t.Run("answer lost", func(t *testing.T) { // the container runs, but the dashboard only sees a broken connection
		r := setup(t, true)
		r.w.fail("b.Start", true, 2, errDown)
		r.wait(t, r.begin(t), StateDone)
		r.moved(t, true)
	})
	t.Run("abort refuses", func(t *testing.T) { // looks like a refusal, but the container has run: go forward again
		r := setup(t, true)
		r.w.fail("b.Start", true, 1, errRefused)
		r.wait(t, r.begin(t), StateDone)
		r.moved(t, true)
	})
	t.Run("busy", func(t *testing.T) {
		r := setup(t, true)
		r.w.fail("b.Start", false, 3, manager.ErrBusy)
		r.wait(t, r.begin(t), StateDone)
		r.moved(t, true)
	})
}

type ranNode struct{ link }

func (n ranNode) TransferStart(ctx context.Context, id, move string) (bool, error) {
	_, _ = n.link.TransferStart(ctx, id, move)
	return true, errRefused
}

func TestCommit(t *testing.T) {
	t.Run("refused", func(t *testing.T) {
		r := setup(t, true)
		r.w.fail("b.Commit", false, -1, errRefused)
		r.wait(t, r.begin(t), StateFailed)
		r.restored(t, true)
		if r.w.count("b.Commit") != 1 {
			t.Fatal("a definite refusal is not repeated")
		}
	})
	t.Run("disk full", func(t *testing.T) { // an error of the system, not of the connection
		r := setup(t, true)
		r.w.fail("b.Commit", false, -1, &fs.PathError{Op: "write", Path: "x", Err: syscall.ENOSPC})
		r.wait(t, r.begin(t), StateFailed)
		r.restored(t, true)
	})
	t.Run("answer lost", func(t *testing.T) {
		r := setup(t, true)
		r.w.fail("b.Commit", true, 1, errDown)
		r.wait(t, r.begin(t), StateDone)
		r.moved(t, true)
	})
	t.Run("definition written, then an error", func(t *testing.T) {
		r := setup(t, true)
		r.w.fail("b.Commit", true, 2, errRefused)
		r.wait(t, r.begin(t), StateDone)
		r.moved(t, true)
	})
	t.Run("never completes", func(t *testing.T) {
		r := setup(t, true)
		r.w.fail("b.Commit", true, -1, errRefused)
		r.wait(t, r.begin(t), StateFailed)
		r.restored(t, true)
	})
}

func TestUnreachableAfterTheSwitchIsRetried(t *testing.T) {
	for _, call := range []string{"b.Commit", "b.Start", "a.Moved", "b.Finish", "Grants >b", "Grants a>b"} {
		for _, after := range []bool{false, true} {
			t.Run(call, func(t *testing.T) {
				r := setup(t, true)
				r.w.fail(call, after, 12, errDown)
				id := r.begin(t)
				until(t, "waiting", func() bool { j, _ := r.Get(id); return j.Waiting != "" || !j.Active() })
				r.wait(t, id, StateDone)
				r.moved(t, true)
			})
		}
	}
}

func TestUnreachableDuringRollbackAfterTheSwitch(t *testing.T) {
	r := setup(t, true)
	aborts := 0
	r.w.set(func() {
		r.w.hook = func(_ context.Context, call string, after bool) error {
			if after {
				return nil
			}
			switch call {
			case "b.Start":
				return errRefused
			case "a.Unlock":
				if r.w.count("b.Abort") < 9 {
					t.Error("the source was unlocked before the target was cleared")
				}
			case "b.Abort":
				if aborts++; aborts < 9 {
					return errDown
				}
			}
			return nil
		}
	})
	r.wait(t, r.begin(t), StateFailed)
	r.restored(t, true)
}

func TestUnlockIsRetried(t *testing.T) {
	for _, after := range []bool{false, true} {
		r := setup(t, true)
		n := 0
		r.w.set(func() {
			r.w.hook = func(_ context.Context, call string, a bool) error {
				if call == "a.Export" && !a {
					return errRefused
				}
				if call == "a.Unlock" && a == after {
					if n++; n < 9 {
						return []error{errDown, manager.ErrBusy, errRefused}[n%3]
					}
				}
				return nil
			}
		})
		r.wait(t, r.begin(t), StateFailed)
		r.restored(t, true)
		if r.w.nodes["a"].started != 1 {
			t.Fatal(r.w.nodes["a"].started)
		}
	}
}

// TestCrash kills the dashboard before and after the effect of every call and starts it again from the file.
func TestCrash(t *testing.T) {
	forward := []string{"b.Commit", "b.Start", "a.Moved", "Grants a>b", "b.Finish"}
	for _, running := range []bool{true, false} {
		for _, call := range slices.Concat(beforeCommit, []string{"Grants >b"}, forward) {
			if call == "b.Start" && !running {
				continue
			}
			for _, after := range []bool{false, true} {
				r := setup(t, running)
				crash(t, r, call, after)
				r2 := open(t, r.w, r.path+".crash")
				r2.Resume()
				id := r2.Jobs()[0].ID
				if slices.Contains(forward, call) {
					r2.wait(t, id, StateDone)
					r2.moved(t, running)
				} else {
					j := r2.wait(t, id, StateFailed)
					r2.restored(t, running)
					if j.Error != textRestarted {
						t.Fatal(j.Error)
					}
				}
				r.w.check(t)
				if t.Failed() {
					t.Fatalf("crash at %s, after=%v", call, after)
				}
			}
		}
	}
}

// crash runs a move until call, then cuts the runner off and copies its file to path+".crash". The calls in refuse
// fail, which leads into a rollback.
func crash(t *testing.T, r *rig, call string, after bool, refuse ...string) {
	t.Helper()
	hit := make(chan struct{})
	r.w.set(func() {
		r.w.hook = func(_ context.Context, c string, a bool) error {
			if slices.Contains(refuse, c) && !a {
				return errRefused
			}
			if c != call || a != after || r.dead.is() {
				return nil
			}
			r.dead.set()
			b, err := os.ReadFile(r.path)
			if err == nil {
				err = os.WriteFile(r.path+".crash", b, 0o600)
			}
			if err != nil {
				t.Error(err)
			}
			close(hit)
			return errDown
		}
	})
	r.begin(t)
	select {
	case <-hit:
	case <-time.After(10 * time.Second):
		t.Fatalf("%s was never called", call)
	}
	r.Close()
	r.w.set(func() { r.w.hook = nil })
}

func TestCrashDuringRollback(t *testing.T) {
	for _, fail := range []string{"a.Export", "b.Start"} {
		for _, call := range []string{"b.Abort", "a.Unlock"} {
			for _, after := range []bool{false, true} {
				r := setup(t, true)
				crash(t, r, call, after, fail)
				r2 := open(t, r.w, r.path+".crash")
				r2.Resume()
				j := r2.wait(t, r2.Jobs()[0].ID, StateFailed)
				r2.restored(t, true)
				if !strings.Contains(j.Error, errRefused.Error()) {
					t.Fatal("the original reason is lost: " + j.Error)
				}
			}
		}
	}
}

// block makes call hang until its context ends and reports when it is reached.
func (w *world) block(call string) chan struct{} {
	hit := make(chan struct{})
	first := true
	w.set(func() {
		w.hook = func(ctx context.Context, c string, after bool) error {
			w.mu.Lock()
			stop := c == call && !after && first
			if stop {
				first = false
			}
			w.mu.Unlock()
			if !stop {
				return nil
			}
			close(hit)
			<-ctx.Done()
			return ctx.Err()
		}
	})
	return hit
}

func TestCancel(t *testing.T) {
	for _, call := range beforeCommit {
		r := setup(t, true)
		hit := r.w.block(call)
		id := r.begin(t)
		<-hit
		if err := r.Cancel(id); err != nil {
			t.Fatal(err)
		}
		if j := r.wait(t, id, StateCancelled); j.Error != "" {
			t.Fatal(j.Error)
		}
		r.restored(t, true)
	}
	for _, call := range []string{"b.Commit", "b.Start", "a.Moved", "b.Finish"} {
		r := setup(t, true)
		hit := r.w.block(call)
		id := r.begin(t)
		<-hit
		if !errors.Is(r.Cancel(id), ErrTooLate) {
			t.Fatalf("%s: cancel must be refused", call)
		}
		r.Close()
		r2 := open(t, r.w, r.path)
		r2.Resume()
		r2.wait(t, id, StateDone)
		r2.moved(t, true)
		if r2.Cancel(id) == nil {
			t.Fatal("a finished move cannot be cancelled")
		}
	}
}

func TestCloseDuringCopy(t *testing.T) {
	r := setup(t, true)
	hit := r.w.block("b.Import")
	id := r.begin(t)
	<-hit
	began := time.Now()
	r.Close()
	if time.Since(began) > 2*time.Second {
		t.Fatal("Close takes too long")
	}
	if j, _ := r.Get(id); j.State != StateCopy || j.Error != "" {
		t.Fatalf("Close must not change the state: %+v", j)
	}
	if _, err := r.Start(Job{Server: "x", From: "a", To: "b", Port: 1}); err == nil {
		t.Fatal("a closed runner starts nothing")
	}
	r2 := open(t, r.w, r.path)
	if _, err := r2.Start(Job{Server: "smp", From: "a", To: "b", Port: 1}); !errors.Is(err, ErrActive) {
		t.Fatal(err)
	}
	r2.Resume()
	r2.Resume() // harmless
	r2.wait(t, id, StateFailed)
	r2.restored(t, true)
}

func TestStateIsStoredBeforeTheStep(t *testing.T) {
	want := map[string]State{"b.Prepare": StatePrepare, "a.Lock": StateLock, "a.Export": StateCopy, "b.Digest": StateVerify,
		"b.Commit": StateCommit, "b.Start": StateStart, "a.Moved": StateFinish}
	r := setup(t, true)
	r.w.set(func() {
		r.w.hook = func(_ context.Context, call string, after bool) error {
			if st, ok := want[call]; ok && !after {
				jobs, err := load(r.path)
				if err != nil || len(jobs) != 1 || jobs[0].State != st {
					t.Errorf("%s: %v %+v", call, err, jobs)
				}
			}
			return nil
		}
	})
	r.wait(t, r.begin(t), StateDone)
}

// TestStepNeedsStoredState makes the file unwritable: the switch must not happen without a record of it.
func TestStepNeedsStoredState(t *testing.T) {
	r := setup(t, true)
	dir := filepath.Dir(r.path)
	r.w.set(func() {
		r.w.hook = func(_ context.Context, call string, after bool) error {
			if call == "b.Digest" && !after {
				return os.Chmod(dir, 0o500)
			}
			return nil
		}
	})
	defer os.Chmod(dir, 0o700)
	id := r.begin(t)
	until(t, "source free", func() bool {
		r.w.mu.Lock()
		defer r.w.mu.Unlock()
		return r.w.nodes["a"].started == 1
	})
	if r.w.count("b.Commit") != 0 {
		t.Fatal("committed without a stored state")
	}
	_ = os.Chmod(dir, 0o700)
	r.wait(t, id, StateFailed)
	r.restored(t, true)
}

func TestStore(t *testing.T) {
	r := setup(t, true)
	hit := r.w.block("b.Commit")
	id := r.begin(t)
	<-hit
	if fi, err := os.Stat(r.path); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatal(fi.Mode(), err)
	}
	r.Close()
	r2 := open(t, r.w, r.path)
	r2.Resume()
	r2.wait(t, id, StateDone)
	if b, _ := os.ReadFile(r.path); strings.Contains(string(b), "hunter2") {
		t.Fatal("a finished job keeps no secrets of the definition")
	}
	bad := filepath.Join(t.TempDir(), "m.json")
	_ = os.WriteFile(bad, []byte("{"), 0o600)
	if _, err := New(Options{Path: bad}); err == nil {
		t.Fatal("an unreadable file is an error")
	}
}

func TestOldJobsAreDropped(t *testing.T) {
	old, now := time.Now().Add(-31*24*time.Hour), time.Now()
	path := filepath.Join(t.TempDir(), "m.json")
	job := func(id string, s State, d string, f time.Time) record {
		return record{Job: Job{ID: id, Server: id, State: s, Decision: d, Finished: f}}
	}
	if err := save(path, []record{
		job("active", StateRollback, "", time.Time{}), job("undecided", StateDone, "", old), job("kept", StateDone, DecisionKeep, old),
		job("deleted", StateDone, DecisionDeleted, old), job("released", StateDone, DecisionReleased, old), job("failed", StateFailed, "", old),
		job("cancelled", StateCancelled, "", old), job("recent", StateDone, DecisionDeleted, now),
	}); err != nil {
		t.Fatal(err)
	}
	r, err := New(Options{Path: path})
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, j := range r.Jobs() {
		ids = append(ids, j.ID)
	}
	// A kept copy is still locked and can only be deleted or released through its job.
	if !slices.Equal(ids, []string{"recent", "kept", "undecided", "active"}) {
		t.Fatal(ids)
	}
}

func TestStartRefuses(t *testing.T) {
	r := setup(t, true)
	hit := r.w.block("b.Prepare")
	id := r.begin(t)
	<-hit
	for _, j := range []Job{
		{Server: "smp", From: "a", To: "b", Port: 1}, {Server: "smp", From: "b", To: "c", Port: 1}, {Server: "smp", From: "c", To: "a", Port: 1},
		{Server: "x", From: "a", To: "a", Port: 1}, {Server: "", From: "a", To: "b", Port: 1}, {Server: "x", From: "a", To: "b"},
		{Server: "x", From: "a", To: "nowhere", Port: 1},
	} {
		if _, err := r.Start(j); err == nil {
			t.Fatalf("accepted %+v", j)
		}
	}
	_ = r.Cancel(id)
	r.wait(t, id, StateCancelled)
}

func done(t *testing.T) (*rig, string) {
	t.Helper()
	r := setup(t, true)
	id := r.begin(t)
	r.wait(t, id, StateDone)
	return r, id
}

func TestDelete(t *testing.T) {
	ctx := context.Background()
	t.Run("undecided, then again", func(t *testing.T) {
		r, id := done(t)
		if err := r.Delete(ctx, id); err != nil {
			t.Fatal(err)
		}
		if j, _ := r.Get(id); j.Decision != DecisionDeleted || r.w.nodes["a"].servers["smp"] != nil || r.w.nodes["b"].servers["smp"] == nil {
			t.Fatalf("%+v", j)
		}
		if r.Delete(ctx, id) == nil || r.Keep(id) == nil || r.Release(ctx, id, true) == nil {
			t.Fatal("the decision is final")
		}
		if r.w.count("b.Delete") != 0 {
			t.Fatal("the new copy was addressed")
		}
	})
	t.Run("kept", func(t *testing.T) {
		r, id := done(t)
		if err := r.Keep(id); err != nil {
			t.Fatal(err)
		}
		if err := r.Delete(ctx, id); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("answer lost", func(t *testing.T) {
		r, id := done(t)
		r.w.fail("a.Delete", true, 1, errDown)
		if r.Delete(ctx, id) == nil {
			t.Fatal("unclear result")
		}
		if err := r.Delete(ctx, id); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("target lacks it", func(t *testing.T) {
		r, id := done(t)
		r.w.set(func() { delete(r.w.nodes["b"].servers, "smp") })
		if !errors.Is(r.Delete(ctx, id), ErrTargetMissing) || r.w.count("a.Delete") != 0 {
			t.Fatal("the only copy would be gone")
		}
	})
	t.Run("target unreachable", func(t *testing.T) {
		r, id := done(t)
		r.w.set(func() { r.w.nodes["b"].down = true })
		if r.Delete(ctx, id) == nil || r.w.count("a.Delete") != 0 {
			t.Fatal("the target cannot be confirmed")
		}
	})
	t.Run("lock of another job", func(t *testing.T) {
		r, id := done(t)
		r.w.set(func() { r.w.nodes["a"].servers["smp"].Move.ID = "other" })
		if r.Delete(ctx, id) == nil || r.w.count("a.Delete") != 0 {
			t.Fatal("not this job's copy")
		}
	})
	t.Run("active and failed", func(t *testing.T) {
		r := setup(t, true)
		hit := r.w.block("a.Export")
		id := r.begin(t)
		<-hit
		if r.Delete(ctx, id) == nil || r.Keep(id) == nil {
			t.Fatal("still active")
		}
		_ = r.Cancel(id)
		r.wait(t, id, StateCancelled)
		if r.Delete(ctx, id) == nil || r.Keep(id) == nil || r.Release(ctx, id, true) == nil || r.Delete(ctx, "nope") == nil {
			t.Fatal("nothing to decide")
		}
		r.restored(t, true)
	})
}

func TestRelease(t *testing.T) {
	ctx := context.Background()
	t.Run("target has it", func(t *testing.T) {
		r, id := done(t)
		for _, force := range []bool{false, true} {
			if !errors.Is(r.Release(ctx, id, force), ErrTargetHasServer) {
				t.Fatal("two copies")
			}
		}
		r.moved(t, true)
	})
	t.Run("target lost it", func(t *testing.T) {
		r, id := done(t)
		_ = r.Keep(id)
		r.w.set(func() { b := r.w.nodes["b"]; delete(b.servers, "smp"); b.running, b.ran = false, false })
		if err := r.Release(ctx, id, false); err != nil {
			t.Fatal(err)
		}
		r.restored(t, false)
		if j, _ := r.Get(id); j.Decision != DecisionReleased {
			t.Fatal(j.Decision)
		}
	})
	t.Run("target answers with an error", func(t *testing.T) {
		r, id := done(t)
		r.w.fail("b.Server", false, -1, errRefused)
		if r.Release(ctx, id, true) == nil || r.w.count("a.Unlock") != 0 {
			t.Fatal("force only counts when the target is unreachable")
		}
	})
	t.Run("target unreachable", func(t *testing.T) {
		r, id := done(t)
		r.w.set(func() { r.w.nodes["b"].down = true })
		if !errors.Is(r.Release(ctx, id, false), ErrTargetUnreachable) || r.w.count("a.Unlock") != 0 {
			t.Fatal("needs force")
		}
		r.w.set(func() { r.w.forced = true })
		if err := r.Release(ctx, id, true); err != nil {
			t.Fatal(err)
		}
		if a := r.w.nodes["a"]; a.servers["smp"].Move != nil || a.running || r.w.grants != "a" {
			t.Fatal("the original should be usable, stopped, with its grants")
		}
	})
	for _, call := range []string{"b.Commit", "b.Start", "b.Finish"} {
		t.Run("stuck in "+call, func(t *testing.T) {
			r := setup(t, true)
			r.w.set(func() {
				r.w.hook = func(_ context.Context, c string, after bool) error {
					if c == call && !after {
						r.w.set(func() { r.w.nodes["b"].down = true })
					}
					return nil
				}
			})
			id := r.begin(t)
			until(t, "waiting", func() bool { j, _ := r.Get(id); return j.Waiting != "" })
			if !errors.Is(r.Release(ctx, id, false), ErrTargetUnreachable) {
				t.Fatal("needs force")
			}
			r.w.set(func() { r.w.forced = true; r.w.nodes["a"].down = true })
			if err := r.Release(ctx, id, true); err != nil {
				t.Fatal(err)
			}
			// The decision survives a restart: the job never goes forward again.
			until(t, "waiting for the source", func() bool { j, _ := r.Get(id); return j.State == StateRollback && j.Waiting != "" })
			r.Close()
			r.w.set(func() { r.w.nodes["a"].down, r.w.nodes["b"].down = false, false; r.w.hook = nil; r.w.calls = nil })
			r2 := open(t, r.w, r.path)
			r2.Resume()
			if j := r2.wait(t, id, StateFailed); j.Decision != DecisionReleased {
				t.Fatal(j.Decision)
			}
			if a := r.w.nodes["a"]; a.servers["smp"].Move != nil || a.running || r.w.grants != "a" {
				t.Fatalf("grants %q, %+v", r.w.grants, a.servers["smp"])
			}
			if r.w.count("b.Commit")+r.w.count("b.Start")+r.w.count("b.Finish") != 0 {
				t.Fatal(r.w.calls)
			}
		})
	}
	t.Run("dead target after a failed copy", func(t *testing.T) {
		r := setup(t, true)
		r.w.set(func() {
			r.w.hook = func(_ context.Context, c string, after bool) error {
				if c == "b.Digest" && !after {
					r.w.set(func() { r.w.nodes["b"].down = true })
				}
				return nil
			}
		})
		id := r.begin(t)
		until(t, "waiting", func() bool { j, _ := r.Get(id); return j.State == StateRollback && j.Waiting != "" })
		if err := r.Release(ctx, id, true); err != nil {
			t.Fatal(err)
		}
		r.wait(t, id, StateFailed)
		if a := r.w.nodes["a"]; !a.running || a.started != 1 || r.w.grants != "a" {
			t.Fatal("the original should just keep running")
		}
	})
	t.Run("active and reachable", func(t *testing.T) {
		r := setup(t, true)
		hit := r.w.block("a.Export")
		id := r.begin(t)
		<-hit
		if r.Release(ctx, id, true) == nil {
			t.Fatal("cancel is the way out here")
		}
		_ = r.Cancel(id)
		r.wait(t, id, StateCancelled)
	})
}

// TestSecondMoveKeepsTheFirstDecisionSafe: a -> b, then b -> c. The old copy on a now depends on c, not on b.
func TestSecondMoveKeepsTheFirstDecisionSafe(t *testing.T) {
	ctx := context.Background()
	r, first := done(t)
	_ = r.Keep(first)
	r.w.set(func() {
		r.w.nodes["c"] = &fakeNode{w: r.w, id: "c", servers: map[string]*server.Server{}, data: map[string][]byte{}}
	})
	j, err := r.Start(Job{Server: "smp", From: "b", To: "c", ToName: "C", Port: 1})
	if err != nil {
		t.Fatal(err)
	}
	r.wait(t, j.ID, StateDone)
	if err := r.Delete(ctx, j.ID); err != nil {
		t.Fatal(err)
	}
	if err := r.Release(ctx, first, false); !errors.Is(err, ErrTargetHasServer) {
		t.Fatalf("the server lives on c: %v", err)
	}
	if err := r.Delete(ctx, first); err != nil {
		t.Fatal(err)
	}
}

func TestTranslate(t *testing.T) {
	tr := func(s string) string { return "<" + s + ">" }
	in := text(textExport, errors.New("tar: x: y")) + "\n" + textDigest
	if got := Translate(in, tr); got != "<"+textExport+">: <tar: x: y>\n<"+textDigest+">" {
		t.Fatal(got)
	}
	for _, s := range Texts() {
		if strings.Contains(s, ": ") || strings.Contains(s, "\n") {
			t.Errorf("%q cannot be told apart from its detail", s)
		}
	}
}

// wrap replaces the node "b" as the runner sees it.
func (r *rig) wrap(fn func(link) Node) {
	r.o.Node = func(id string) (Node, bool) {
		l := link{r.w.nodes[id], r.dead}
		if id == "b" {
			return fn(l), true
		}
		return l, true
	}
}

type lazyAbort struct {
	link
	left *int
}

func (n lazyAbort) TransferAbort(ctx context.Context, id, move string) error {
	if *n.left--; *n.left >= 0 {
		return nil // claims success although the server is still there
	}
	return n.link.TransferAbort(ctx, id, move)
}

func TestAbortIsConfirmed(t *testing.T) {
	r, left := setup(t, true), 3
	r.wrap(func(l link) Node { return lazyAbort{l, &left} })
	r.w.fail("b.Start", false, 1, errRefused)
	r.wait(t, r.begin(t), StateFailed)
	r.restored(t, true)
}

type closingImport struct {
	link
	exported chan struct{}
}

func (n closingImport) TransferExport(ctx context.Context, id, move, part string, w io.Writer) error {
	defer close(n.exported)
	return n.link.TransferExport(ctx, id, move, part, w)
}

func (n closingImport) TransferImport(_ context.Context, _, _, _ string, r io.Reader) error {
	_, _ = io.CopyN(io.Discard, r, 10)
	if c, ok := r.(io.Closer); ok { // as an HTTP client does with a request body
		c.Close()
		<-n.exported
		time.Sleep(5 * time.Millisecond)
	}
	return errRefused
}

func TestImportErrorIsNotHiddenByTheBrokenPipe(t *testing.T) {
	r := setup(t, true)
	exported := make(chan struct{})
	r.o.Node = func(id string) (Node, bool) { return closingImport{link{r.w.nodes[id], r.dead}, exported}, true }
	if j := r.wait(t, r.begin(t), StateFailed); j.Error != text(textImport, errRefused) {
		t.Fatal(j.Error)
	}
	r.restored(t, true)
}

// TestTheLockKnowsWhetherItRan: the server was started after prepare, and the answer to the lock is lost.
func TestTheLockKnowsWhetherItRan(t *testing.T) {
	r := setup(t, false)
	r.w.set(func() {
		r.w.hook = func(_ context.Context, call string, after bool) error {
			if call == "b.Prepare" && after {
				r.w.set(func() { r.w.nodes["a"].running = true })
			}
			if call == "a.Lock" && after {
				return errDown
			}
			return nil
		}
	})
	r.wait(t, r.begin(t), StateFailed)
	r.restored(t, true)
}

func TestBackoff(t *testing.T) {
	for n, want := range map[int]time.Duration{1: 5 * time.Second, 2: 10 * time.Second, 4: 40 * time.Second, 5: time.Minute, 1000: time.Minute} {
		if got := backoff(n); got != want {
			t.Errorf("%d: %s", n, got)
		}
	}
}

// lameUnlock frees the server, but the connection breaks before it is started.
type lameUnlock struct {
	link
	err error
}

func (n lameUnlock) TransferUnlock(ctx context.Context, id, move string, start bool) error {
	locked := n.locked(id, move) != nil
	if err := n.link.TransferUnlock(ctx, id, move, false); err != nil || !locked {
		return err
	}
	return n.err
}

func TestMissingRestartIsReported(t *testing.T) {
	lame := func(r *rig) {
		r.o.Node = func(id string) (Node, bool) { return lameUnlock{link{r.w.nodes[id], r.dead}, errDown}, true }
	}
	t.Run("at once", func(t *testing.T) {
		r := setup(t, true)
		lame(r)
		r.w.fail("b.Digest", false, 1, errRefused)
		if j := r.wait(t, r.begin(t), StateFailed); !strings.Contains(j.Error, textNotRestarted) || !strings.Contains(j.Error, errRefused.Error()) {
			t.Fatal(j.Error)
		}
	})
	for _, lost := range []string{"b.Digest", "a.Lock"} { // with a.Lock only the source knew that it was locked
		t.Run("after a restart, "+lost, func(t *testing.T) {
			r := setup(t, true)
			lame(r)
			unlocked := false
			hit := make(chan struct{})
			r.w.set(func() {
				r.w.hook = func(_ context.Context, call string, after bool) error {
					if call == lost && after {
						return errRefused
					}
					if call == "a.Unlock" && after {
						unlocked = true
						r.dead.set()
						b, _ := os.ReadFile(r.path)
						_ = os.WriteFile(r.path+".crash", b, 0o600)
						close(hit)
					}
					return nil
				}
			})
			r.begin(t)
			<-hit
			r.Close()
			r.w.set(func() { r.w.hook = nil })
			r2 := open(t, r.w, r.path+".crash")
			r2.Resume()
			if j := r2.wait(t, r2.Jobs()[0].ID, StateFailed); !unlocked || !strings.Contains(j.Error, textNotRestarted) {
				t.Fatal(j.Error)
			}
		})
	}
}

// TestStartThatNeverAdmitsItRan: the container runs, but every answer says it did not.
func TestStartThatNeverAdmitsItRan(t *testing.T) {
	r := setup(t, true)
	r.w.fail("b.Start", true, -1, errRefused)
	if j := r.wait(t, r.begin(t), StateDone); !strings.Contains(j.Error, textStartWarn) {
		t.Fatal(j.Error)
	}
	r.moved(t, true)
}

func TestDeleteNeedsAUsableCopyOnTheTarget(t *testing.T) {
	r, id := done(t)
	r.w.set(func() { r.w.nodes["b"].servers["smp"].Move = &server.Move{ID: "other", Phase: server.MoveMoved} })
	if err := r.Delete(context.Background(), id); !errors.Is(err, ErrTargetMissing) || r.w.count("a.Delete") != 0 {
		t.Fatal(err)
	}
}

// unsureStart answers "it may have run" with an error, without starting anything, before it works.
type unsureStart struct {
	link
	left *int
	err  error
}

func (n unsureStart) TransferStart(ctx context.Context, id, move string) (bool, error) {
	if *n.left--; *n.left >= 0 {
		return true, n.err
	}
	return n.link.TransferStart(ctx, id, move)
}

func TestStartThatMayHaveRunIsRepeated(t *testing.T) {
	for _, c := range []struct {
		n    int
		err  error
		warn bool // the real node answers (true, nil) once the container has run, so the error must not get lost
	}{{3, errRefused, true}, {12, errDown, false}} {
		r, left := setup(t, true), c.n
		r.wrap(func(l link) Node { return unsureStart{l, &left, c.err} })
		if j := r.wait(t, r.begin(t), StateDone); strings.Contains(j.Error, textStartWarn) != c.warn || !c.warn && j.Error != "" {
			t.Fatal(j.Error)
		}
		r.moved(t, true)
	}
}

func (r *rig) waiting(t *testing.T, id string, s State, reason string) {
	t.Helper()
	until(t, "waiting for "+reason, func() bool {
		j, _ := r.Get(id)
		return j.State == s && strings.Contains(j.Waiting, reason)
	})
}

// atCall runs fn once, right before or after the effect of call.
func (w *world) atCall(call string, after bool, fn func()) {
	fired := false
	w.set(func() {
		w.hook = func(_ context.Context, c string, a bool) error {
			w.mu.Lock()
			now := c == call && a == after && !fired
			fired = fired || now
			w.mu.Unlock()
			if now {
				fn()
			}
			return nil
		}
	})
}

// TestPartialAbortNeverGoesForward: the abort has deleted data, so the target's copy must never count as the server.
func TestPartialAbortNeverGoesForward(t *testing.T) {
	for _, call := range []string{"b.Start", "b.Commit"} {
		r := setup(t, true)
		r.w.nodes["b"].abortFails = -1
		// The commit writes the definition and then always reports an error; the start is refused.
		r.w.fail(call, call == "b.Commit", -1, errRefused)
		id := r.begin(t)
		until(t, "aborts", func() bool { return r.w.count("b.Abort") > 3*refusals })
		r.waiting(t, id, StateRollback, errPartial.Error())
		if r.Delete(context.Background(), id) == nil || r.Keep(id) == nil {
			t.Fatal("there is nothing to decide")
		}
		if err := r.Release(context.Background(), id, true); err == nil || !strings.Contains(err.Error(), errPartial.Error()) {
			t.Fatalf("force only counts when the target is unreachable, and the reason is the abort: %v", err)
		}
		if n := r.w.count("b.Commit"); n > refusals {
			t.Fatalf("commit and abort alternate: %d commits", n)
		}
		r.w.set(func() { r.w.nodes["b"].abortFails = 0 })
		r.wait(t, id, StateFailed)
		r.restored(t, true)
	}
}

func TestPartialAbortWithoutDefinition(t *testing.T) {
	r := setup(t, true)
	r.w.nodes["b"].abortFails, r.w.nodes["b"].abortDef = -1, true
	r.w.fail("b.Start", false, -1, errRefused)
	j := r.wait(t, r.begin(t), StateFailed)
	if a := r.w.nodes["a"]; !a.running || !strings.Contains(j.Error, textLeftovers) {
		t.Fatalf("nothing on the target can start, so the original comes back: %q", j.Error)
	}
}

func TestDeleteNeedsACopyNoAbortHasTouched(t *testing.T) {
	r := setup(t, true)
	aborts := 0
	r.w.set(func() {
		r.w.hook = func(_ context.Context, call string, after bool) error {
			if call == "b.Start" && after {
				return errRefused // it runs, but the answer says otherwise
			}
			if call == "b.Abort" && !after {
				if aborts++; aborts == 1 {
					return errLost // nobody knows what it did
				}
			}
			return nil
		}
	})
	id := r.begin(t)
	r.wait(t, id, StateDone)
	if err := r.Delete(context.Background(), id); !errors.Is(err, ErrNotConfirmed) || r.w.count("a.Delete") != 0 {
		t.Fatal(err)
	}
	if err := r.Keep(id); err != nil {
		t.Fatal(err)
	}
}

type busyLock struct {
	link
	mu   *sync.Mutex
	busy *bool
	hit  chan struct{}
	land chan struct{}
}

// TransferLock goes on after the caller has given up, like an operation of the manager.
func (n busyLock) TransferLock(ctx context.Context, id string, mv server.Move) (*server.Server, error) {
	n.mu.Lock()
	*n.busy = true
	n.mu.Unlock()
	close(n.hit)
	go func() {
		<-n.land
		_, _ = n.link.TransferLock(context.Background(), id, mv)
		n.mu.Lock()
		*n.busy = false
		n.mu.Unlock()
	}()
	<-ctx.Done()
	return nil, ctx.Err()
}

func (n busyLock) TransferUnlock(ctx context.Context, id, move string, start bool) error {
	n.mu.Lock()
	busy := *n.busy
	n.mu.Unlock()
	if busy {
		_ = n.link.do(ctx, "UnlockBusy", func() error { return nil })
		return manager.ErrBusy
	}
	return n.link.TransferUnlock(ctx, id, move, start)
}

func TestLockThatIsStillRunning(t *testing.T) {
	r := setup(t, true)
	b := busyLock{mu: &sync.Mutex{}, busy: new(bool), hit: make(chan struct{}), land: make(chan struct{})}
	r.o.Node = func(id string) (Node, bool) {
		l := link{r.w.nodes[id], r.dead}
		if id == "a" {
			n := b
			n.link = l
			return n, true
		}
		return l, true
	}
	id := r.begin(t)
	<-b.hit
	if err := r.Cancel(id); err != nil {
		t.Fatal(err)
	}
	until(t, "busy answers", func() bool { return r.w.count("a.UnlockBusy") > refusals })
	if j, _ := r.Get(id); !j.Active() {
		t.Fatal("the job ended while the lock was still being set")
	}
	close(b.land)
	r.wait(t, id, StateCancelled)
	r.restored(t, true)
	if r.w.nodes["a"].started != 1 {
		t.Fatal("the server was stopped and has to be started again")
	}
}

// TestLockThatLandsLate: the request was still on its way when the first unlock found nothing to do.
func TestLockThatLandsLate(t *testing.T) {
	r := setup(t, true)
	var mv server.Move
	unlocks := 0
	r.w.set(func() {
		r.w.hook = func(_ context.Context, call string, after bool) error {
			if call == "a.Lock" && !after && mv.ID == "" {
				mv = server.Move{ID: r.Jobs()[0].ID, Phase: server.MoveMoving, To: "b"}
				return errDown
			}
			if call == "a.Unlock" && after {
				if unlocks++; unlocks == 1 {
					_, _ = link{r.w.nodes["a"], r.dead}.TransferLock(context.Background(), "smp", mv)
				}
			}
			return nil
		}
	})
	r.wait(t, r.begin(t), StateFailed)
	r.restored(t, true)
}

func TestSourceLostDuringFinish(t *testing.T) {
	ctx := context.Background()
	lost := func(t *testing.T) (*rig, string) {
		r := setup(t, true)
		r.w.atCall("b.Start", true, func() { r.w.set(func() { r.w.nodes["a"].down = true }) })
		id := r.begin(t)
		r.waiting(t, id, StateFinish, errDown.Error())
		until(t, "the rest of finish", func() bool {
			r.w.mu.Lock()
			defer r.w.mu.Unlock()
			return r.w.grants == "b" && r.w.nodes["b"].marker == ""
		})
		until(t, "free source node", func() bool { return !r.NodeBusy("a") })
		if !r.NodeBusy("b") || !errors.Is(r.Release(ctx, id, true), ErrNotReleasable) {
			t.Fatal("the target has the server")
		}
		return r, id
	}
	t.Run("keep, then the source returns", func(t *testing.T) {
		r, id := lost(t)
		r.w.set(func() { r.w.nodes["b"].down = true })
		if r.Keep(id) == nil {
			t.Fatal("the target has to confirm")
		}
		r.w.set(func() { r.w.nodes["b"].down = false })
		if err := r.Keep(id); err != nil {
			t.Fatal(err)
		}
		if j := r.wait(t, id, StateDone); j.Decision != DecisionKeep || !strings.Contains(j.Error, textMovedWarn) {
			t.Fatalf("%+v", j)
		}
		until(t, "audit", func() bool { r.w.mu.Lock(); defer r.w.mu.Unlock(); return len(r.w.audits) == 1 })
		r.w.set(func() { r.w.nodes["a"].down = false })
		if s := r.w.nodes["a"].servers["smp"]; s.Move == nil || s.Move.Phase != server.MoveMoving {
			t.Fatal("the source must stay locked")
		}
		if err := r.Delete(ctx, id); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("the source returns", func(t *testing.T) {
		r, id := lost(t)
		r.w.set(func() { r.w.nodes["a"].down = false })
		r.wait(t, id, StateDone)
		r.moved(t, true)
	})
	t.Run("the node is removed", func(t *testing.T) {
		r, id := lost(t)
		var a *fakeNode
		r.w.set(func() { a = r.w.nodes["a"]; delete(r.w.nodes, "a") })
		if j := r.wait(t, id, StateDone); !strings.Contains(j.Error, textMoved) {
			t.Fatal(j.Error)
		}
		r.w.set(func() { a.down = false; r.w.nodes["a"] = a })
		if err := r.Release(ctx, id, false); !errors.Is(err, ErrTargetHasServer) {
			t.Fatal(err)
		}
	})
	t.Run("keep is not needed", func(t *testing.T) {
		r := setup(t, true)
		hit := r.w.block("a.Moved")
		id := r.begin(t)
		<-hit
		if !errors.Is(r.Keep(id), ErrNotReleasable) {
			t.Fatal("the source answers, so the job ends on its own")
		}
	})
}

func TestReleaseAfterALostSource(t *testing.T) {
	r := setup(t, true)
	r.w.atCall("b.Start", true, func() { r.w.set(func() { r.w.nodes["a"].down = true }) })
	id := r.begin(t)
	until(t, "keep", func() bool { return r.Keep(id) == nil })
	r.w.set(func() {
		r.w.nodes["a"].down = false
		b := r.w.nodes["b"]
		delete(b.servers, "smp")
		b.running, b.ran = false, false
	})
	if err := r.Release(context.Background(), id, false); err != nil {
		t.Fatal(err)
	}
	r.restored(t, false)
}

func TestDeadSourceDuringRollback(t *testing.T) {
	r := setup(t, true)
	r.w.atCall("a.Export", false, func() { r.w.set(func() { r.w.nodes["a"].down = true }) })
	id := r.begin(t)
	r.waiting(t, id, StateRollback, textUnlock)
	until(t, "free nodes", func() bool { return !r.NodeBusy("a") && !r.NodeBusy("b") })
	r.w.set(func() { r.w.nodes["a"].down = false })
	r.wait(t, id, StateFailed)
	r.restored(t, true)
}

// refuse makes call fail until the returned function is called.
func (w *world) refuse(call string) (heal func()) {
	w.fail(call, false, -1, errRefused)
	return func() { w.set(func() { w.hook = nil }) }
}

// TestRefusedFinishIsRepeated: done may be shown with a warning, but what is owed is still paid. Until TransferFinish
// succeeds the target's marker locks the new server.
func TestRefusedFinishIsRepeated(t *testing.T) {
	ctx := context.Background()
	calls := map[string]string{"a.Moved": textMoved, "b.Finish": textFinish, "Grants a>b": textGrants}
	begin := func(t *testing.T, call string) (*rig, string, func()) {
		r := setup(t, true)
		heal := r.w.refuse(call)
		id := r.begin(t)
		if j := r.wait(t, id, StateDone); !strings.Contains(j.Error, calls[call]) {
			t.Fatalf("%s: %q", call, j.Error)
		}
		return r, id, heal
	}
	paid := func(t *testing.T, r *rig, id string) {
		t.Helper()
		until(t, "payment", func() bool { j, _ := r.Get(id); return j.Error == "" })
		r.moved(t, true)
		if r.NodeBusy("b") {
			t.Fatal("nothing is left to do")
		}
	}
	for call := range calls {
		t.Run(call+" in the background", func(t *testing.T) {
			r, id, heal := begin(t, call)
			if n := r.w.count(call); n < refusals {
				t.Fatalf("%d attempts", n)
			}
			heal()
			paid(t, r, id)
		})
		t.Run(call+" after a restart", func(t *testing.T) {
			r, id, heal := begin(t, call)
			r.Close()
			heal()
			r = open(t, r.w, r.path)
			r.Resume()
			paid(t, r, id)
		})
	}
	for _, call := range []string{"b.Finish", "Grants a>b"} {
		t.Run(call+" and requests", func(t *testing.T) {
			r, id, heal := begin(t, call)
			r.Close()
			r = open(t, r.w, r.path) // without Resume nothing happens in the background
			if err := r.Delete(ctx, id); !errors.Is(err, errRefused) || r.w.count("a.Delete") != 0 {
				t.Fatalf("the new server is not usable yet: %v", err)
			}
			if _, err := r.Start(Job{Server: "smp", From: "b", To: "a", Port: 1}); !errors.Is(err, ErrActive) {
				t.Fatal(err)
			}
			if err := r.Keep(id); err != nil {
				t.Fatal(err)
			}
			if r.NodeBusy("b") != (call == "b.Finish") {
				t.Fatal("only TransferFinish needs the node")
			}
			heal()
			if err := r.Keep(id); err != nil {
				t.Fatal(err)
			}
			paid(t, r, id)
			if err := r.Delete(ctx, id); err != nil {
				t.Fatal(err)
			}
		})
		t.Run(call+", delete pays", func(t *testing.T) {
			r, id, heal := begin(t, call)
			r.Close()
			r = open(t, r.w, r.path)
			heal()
			if err := r.Delete(ctx, id); err != nil {
				t.Fatal(err)
			}
			if r.w.grants != "b" || r.w.nodes["b"].marker != "" {
				t.Fatal("the original is gone, but the new server is not usable")
			}
		})
	}
}

// TestRequestInterruptsTheBackground: a hanging repetition does not block the user.
func TestRequestInterruptsTheBackground(t *testing.T) {
	r := setup(t, true)
	r.w.refuse("a.Moved")
	id := r.begin(t)
	r.wait(t, id, StateDone)
	<-r.w.block("a.Moved")
	if err := r.Delete(context.Background(), id); err != nil {
		t.Fatal(err)
	}
}

// orphan is a rollback that waits for a source which is gone.
func orphan(t *testing.T) (*rig, string) {
	t.Helper()
	r := setup(t, true)
	r.w.atCall("a.Export", false, func() { r.w.set(func() { r.w.nodes["a"].down = true }) })
	id := r.begin(t)
	r.waiting(t, id, StateRollback, textUnlock)
	until(t, "clear target", func() bool { return !r.NodeBusy("b") })
	return r, id
}

func (r *rig) abandon(t *testing.T, id string) {
	t.Helper()
	ctx := context.Background()
	if err := r.Release(ctx, id, false); !errors.Is(err, ErrSourceUnreachable) {
		t.Fatal(err)
	}
	if err := r.Release(ctx, id, true); err != nil {
		t.Fatal(err)
	}
	if j := r.wait(t, id, StateFailed); j.Decision != DecisionReleased || !strings.Contains(j.Error, textOwedUnlock) {
		t.Fatalf("%+v", j)
	}
	if r.NodeBusy("a") || r.NodeBusy("b") {
		t.Fatal("nodes stay busy")
	}
}

func (r *rig) free() bool {
	r.w.mu.Lock()
	defer r.w.mu.Unlock()
	return r.w.nodes["a"].servers["smp"].Move == nil
}

func TestAbandonedSourceIsUnlockedWhenItReturns(t *testing.T) {
	check := func(t *testing.T, r *rig, id string) {
		t.Helper()
		until(t, "unlock", r.free)
		until(t, "clean record", func() bool { j, _ := r.Get(id); return !strings.Contains(j.Error, textOwedUnlock) })
		r.restored(t, false) // it may have been down for days, so the user starts it
	}
	t.Run("in the background", func(t *testing.T) {
		r, id := orphan(t)
		r.abandon(t, id)
		r.w.set(func() { r.w.nodes["a"].down = false })
		check(t, r, id)
	})
	t.Run("removed and added again, after a restart", func(t *testing.T) {
		r, id := orphan(t)
		r.w.set(func() { r.w.nodes["a"].removed = true })
		r.abandon(t, id)
		r.Close()
		r.w.set(func() { r.w.nodes["a"].removed, r.w.nodes["a"].down = false, false })
		r = open(t, r.w, r.path)
		r.Resume()
		check(t, r, id)
	})
	t.Run("the source answers", func(t *testing.T) {
		r := setup(t, true)
		r.w.set(func() {
			r.w.hook = func(_ context.Context, call string, after bool) error {
				if !after && (call == "a.Export" || call == "a.Unlock") {
					return errRefused
				}
				return nil
			}
		})
		id := r.begin(t)
		r.waiting(t, id, StateRollback, textUnlock)
		until(t, "clear target", func() bool { return !r.NodeBusy("b") })
		if err := r.Release(context.Background(), id, true); err == nil || !strings.Contains(err.Error(), errRefused.Error()) {
			t.Fatal(err)
		}
		r.w.set(func() { r.w.hook = nil })
		r.wait(t, id, StateFailed)
		r.restored(t, true)
	})
}

func (w *world) restore(node string) {
	w.set(func() {
		n := w.nodes[node]
		if n == nil {
			n = &fakeNode{w: w, id: node, servers: map[string]*server.Server{}, data: map[string][]byte{}}
			w.nodes[node] = n
		}
		n.servers["smp"] = &server.Server{ID: "smp", Port: 1}
		for k, v := range parts {
			n.data[k] = v
		}
	})
}

// TestAbandonedSourceStaysLockedWhenTheServerRunsElsewhere: it was restored on c and moved on to b.
func TestAbandonedSourceStaysLockedWhenTheServerRunsElsewhere(t *testing.T) {
	r, id := orphan(t)
	r.abandon(t, id)
	r.w.restore("c")
	j, err := r.Start(Job{Server: "smp", From: "c", To: "b", Port: 25570, BindIP: "10.0.0.2"})
	if err != nil {
		t.Fatal(err)
	}
	r.wait(t, j.ID, StateDone)
	if err := r.Delete(context.Background(), j.ID); err != nil {
		t.Fatal(err)
	}
	n := r.w.count("a.Server")
	r.w.set(func() { r.w.nodes["a"].down = false })
	until(t, "checks", func() bool { return r.w.count("a.Server") > n+3 })
	if old, _ := r.Get(id); r.free() || !strings.Contains(old.Error, textSuperseded) {
		t.Fatal("two copies could start: " + old.Error)
	}
	r.w.set(func() { delete(r.w.nodes["a"].servers, "smp") })
	until(t, "end of the debt", func() bool { old, _ := r.Get(id); return !strings.Contains(old.Error, textSuperseded) })
}

// TestAbandonedSourceAfterAnOlderRelease: a -> b is kept, b dies while it moves on to c, and the user goes back to a.
func TestAbandonedSourceAfterAnOlderRelease(t *testing.T) {
	ctx := context.Background()
	r, first := done(t)
	r.w.set(func() {
		r.w.nodes["c"] = &fakeNode{w: r.w, id: "c", servers: map[string]*server.Server{}, data: map[string][]byte{}}
	})
	r.w.atCall("b.Export", false, func() { r.w.set(func() { r.w.nodes["b"].down = true }) })
	j, err := r.Start(Job{Server: "smp", From: "b", To: "c", Port: 1})
	if err != nil {
		t.Fatal(err)
	}
	until(t, "release", func() bool { return r.Release(ctx, j.ID, true) == nil })
	if err := r.Release(ctx, first, true); err != nil {
		t.Fatal(err)
	}
	n := r.w.count("b.Server")
	r.w.set(func() { r.w.nodes["b"].down = false })
	until(t, "checks", func() bool { return r.w.count("b.Server") > n+3 })
	if s := r.w.nodes["b"].servers["smp"]; !r.free() || s.Move == nil {
		t.Fatal("exactly the original on a should be usable")
	}
}

func TestRefusedReleaseLeavesTheOtherCopyReleasable(t *testing.T) {
	ctx := context.Background()
	r, first, second := chain(t)
	heal := r.w.refuse("a.Unlock")
	if !errors.Is(r.Release(ctx, first, false), errRefused) {
		t.Fatal("refused")
	}
	heal()
	if err := r.Release(ctx, second, false); err != nil {
		t.Fatal(err)
	}
	if err := r.Release(ctx, first, false); !errors.Is(err, ErrTargetHasServer) {
		t.Fatal(err)
	}
}

// TestUnclearReleaseThenTheOther: the answer of a is lost and a stays away, so the user forces b instead.
func TestUnclearReleaseThenTheOther(t *testing.T) {
	ctx := context.Background()
	r, first, second := chain(t)
	r.w.fail("a.Unlock", false, 1, errLost)
	if r.Release(ctx, first, false) == nil {
		t.Fatal("unclear")
	}
	r.w.set(func() { r.w.nodes["a"].down = true })
	if err := r.Release(ctx, second, true); err != nil {
		t.Fatal(err)
	}
	r.w.set(func() { r.w.nodes["a"].down = false })
	if err := r.Release(ctx, first, false); !errors.Is(err, ErrTargetHasServer) {
		t.Fatal(err)
	}
}

func TestAbortThatDidNothingKeepsTheCopyConfirmed(t *testing.T) {
	for _, reason := range []error{errDown, manager.ErrBusy} {
		r := setup(t, true)
		n := 0
		r.w.set(func() {
			r.w.hook = func(_ context.Context, call string, after bool) error {
				if call == "b.Start" && after {
					return errRefused
				}
				if call == "b.Abort" && !after {
					if n++; n < 3 {
						return reason
					}
				}
				return nil
			}
		})
		id := r.begin(t)
		r.wait(t, id, StateDone)
		if err := r.Delete(context.Background(), id); err != nil {
			t.Fatal(err)
		}
	}
}

func TestStaleGrants(t *testing.T) {
	t.Run("clearing is repeated", func(t *testing.T) {
		r := setup(t, true)
		r.w.fail("Grants >b", false, 2*refusals, errRefused)
		r.wait(t, r.begin(t), StateDone)
		r.moved(t, true)
	})
	t.Run("not after the commit", func(t *testing.T) {
		r := setup(t, true)
		n := 0
		r.w.set(func() {
			r.w.hook = func(_ context.Context, call string, after bool) error {
				if call == "b.Commit" && after {
					if n++; n < 3 {
						r.w.set(func() { r.w.extra = true })
						return errDown
					}
				}
				return nil
			}
		})
		r.wait(t, r.begin(t), StateDone)
		if !r.w.extra {
			t.Fatal("the grant an admin added on the target is gone")
		}
	})
}

// chain is a -> b -> c with both old copies open and the server lost on c.
func chain(t *testing.T) (r *rig, first, second string) {
	r, first = done(t)
	r.w.set(func() {
		r.w.nodes["c"] = &fakeNode{w: r.w, id: "c", servers: map[string]*server.Server{}, data: map[string][]byte{}}
	})
	j, err := r.Start(Job{Server: "smp", From: "b", To: "c", ToName: "C", Port: 1})
	if err != nil {
		t.Fatal(err)
	}
	r.wait(t, j.ID, StateDone)
	r.w.set(func() { c := r.w.nodes["c"]; delete(c.servers, "smp"); c.running = false })
	return r, first, j.ID
}

func TestTwoReleases(t *testing.T) {
	ctx := context.Background()
	t.Run("at the same time", func(t *testing.T) {
		r, first, second := chain(t)
		hit, goOn := make(chan struct{}), make(chan struct{})
		r.w.atCall("a.Unlock", false, func() { close(hit); <-goOn })
		res := make(chan error, 1)
		go func() { res <- r.Release(ctx, first, false) }()
		<-hit
		err := r.Release(ctx, second, false)
		_, serr := r.Start(Job{Server: "smp", From: "b", To: "c", Port: 1})
		close(goOn)
		if !errors.Is(err, ErrBusy) || !errors.Is(serr, ErrBusy) || <-res != nil {
			t.Fatal(err, serr)
		}
	})
	t.Run("one is unclear", func(t *testing.T) {
		r, first, second := chain(t)
		r.w.fail("a.Unlock", true, 1, errDown)
		if r.Release(ctx, first, false) == nil {
			t.Fatal("unclear")
		}
		r.Close()
		r = open(t, r.w, r.path)
		if err := r.Release(ctx, second, false); !errors.Is(err, ErrTargetHasServer) {
			t.Fatal(err)
		}
		if err := r.Release(ctx, first, false); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("while it moves on", func(t *testing.T) {
		r, first := done(t)
		r.w.set(func() {
			r.w.nodes["c"] = &fakeNode{w: r.w, id: "c", servers: map[string]*server.Server{}, data: map[string][]byte{}}
		})
		hit := r.w.block("c.Commit")
		if _, err := r.Start(Job{Server: "smp", From: "b", To: "c", Port: 1}); err != nil {
			t.Fatal(err)
		}
		<-hit
		r.w.set(func() { r.w.nodes["b"].down = true })
		if !errors.Is(r.Release(ctx, first, true), ErrActive) || !errors.Is(r.Delete(ctx, first), ErrActive) {
			t.Fatal("another move of this server is running")
		}
	})
}

func TestUnconfirmedRestartIsRepeatedOnce(t *testing.T) {
	r := setup(t, true)
	r.o.Node = func(id string) (Node, bool) { return lameUnlock{link{r.w.nodes[id], r.dead}, errRefused}, true }
	r.w.fail("b.Digest", false, 1, errRefused)
	r.wait(t, r.begin(t), StateFailed)
	if n := r.w.count("a.Unlock"); n != 2 {
		t.Fatalf("%d unlocks", n)
	}
}

func TestTempFileMode(t *testing.T) {
	path := filepath.Join(t.TempDir(), "m.json")
	if err := os.WriteFile(path+".tmp", nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := save(path, nil); err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o600 {
		t.Fatal(fi.Mode())
	}
}

func TestReadersDoNotWaitForTheDisk(t *testing.T) {
	r, id := done(t)
	r.write.Lock() // as while the file is being written
	defer r.write.Unlock()
	read := make(chan struct{})
	go func() { r.Get(id); r.Jobs(); r.NodeBusy("a"); close(read) }()
	select {
	case <-read:
	case <-time.After(5 * time.Second):
		t.Fatal("a page would hang on a slow disk")
	}
}

func (w *world) lock(node string) *server.Move {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.nodes[node].servers["smp"].Move
}

func (w *world) empty(nodes ...string) {
	w.set(func() {
		for _, id := range nodes {
			w.nodes[id] = &fakeNode{w: w, id: id, servers: map[string]*server.Server{}, data: map[string][]byte{}}
		}
	})
}

// lostInTheMiddle: a -> b is done and open, then b is lost while the server moves on to c, and the user ends that job.
func lostInTheMiddle(t *testing.T) (r *rig, first, lost string) {
	t.Helper()
	r, first = done(t)
	r.w.empty("c")
	r.w.atCall("b.Export", false, func() { r.w.set(func() { r.w.nodes["b"].down = true }) })
	j, err := r.Start(Job{Server: "smp", From: "b", To: "c", Port: 1})
	if err != nil {
		t.Fatal(err)
	}
	until(t, "release", func() bool { return r.Release(context.Background(), j.ID, true) == nil })
	return r, first, j.ID
}

func TestRefusedReleaseFreesTheLostCopyAgain(t *testing.T) {
	r, first, lost := lostInTheMiddle(t)
	heal := r.w.refuse("a.Unlock")
	if !errors.Is(r.Release(context.Background(), first, true), errRefused) {
		t.Fatal("refused")
	}
	heal()
	r.w.set(func() { r.w.nodes["b"].down = false })
	until(t, "unlock of b", func() bool { return r.w.lock("b") == nil })
	until(t, "clean record", func() bool { j, _ := r.Get(lost); return !strings.Contains(j.Error, textOwedUnlock) && !j.ForceRelease })
	if !errors.Is(r.Release(context.Background(), first, true), ErrTargetHasServer) {
		t.Fatal("b is in use again")
	}
}

func TestForcedReleaseOfASupersededCopy(t *testing.T) {
	ctx := context.Background()
	r, first, lost := lostInTheMiddle(t)
	if err := r.Release(ctx, first, true); err != nil {
		t.Fatal(err)
	}
	if j, _ := r.Get(lost); !j.ForceRelease || !strings.Contains(j.Error, textSuperseded) {
		t.Fatalf("%+v", j)
	}
	if j, _ := r.Get(first); j.ForceRelease {
		t.Fatal("already released")
	}
	if !errors.Is(r.Release(ctx, lost, false), ErrTwoCopies) {
		t.Fatal("the user has to be warned")
	}
	if !errors.Is(r.Release(ctx, lost, true), ErrSourceUnreachable) {
		t.Fatal("b is still away")
	}
	r.w.set(func() { r.w.forced = true; r.w.nodes["b"].down = false })
	// The decision was stored: the background may be faster than this request.
	if err := r.Release(ctx, lost, true); err != nil && !errors.Is(err, ErrDecided) {
		t.Fatal(err)
	}
	if r.w.lock("b") != nil || r.w.nodes["b"].running {
		t.Fatal("b should be free and stopped")
	}
	if j, _ := r.Get(lost); j.ForceRelease || strings.Contains(j.Error, textSuperseded) || strings.Contains(j.Error, textOwedUnlock) {
		t.Fatalf("%+v", j)
	}
}

func TestForcedReleaseOfAnOwedUnlock(t *testing.T) {
	ctx := context.Background()
	r, id := orphan(t)
	if j, _ := r.Get(id); !j.ForceRelease {
		t.Fatal("the UI has to offer it")
	}
	r.abandon(t, id)
	r.Close()
	r = open(t, r.w, r.path) // without Resume nothing happens in the background
	r.w.set(func() { r.w.nodes["a"].down = false })
	heal := r.w.refuse("a.Unlock")
	if !errors.Is(r.Release(ctx, id, false), ErrTwoCopies) || !errors.Is(r.Release(ctx, id, true), errRefused) {
		t.Fatal("not free yet")
	}
	heal()
	if err := r.Release(ctx, id, true); err != nil {
		t.Fatal(err)
	}
	r.restored(t, false)
	if !errors.Is(r.Release(ctx, id, true), ErrDecided) {
		t.Fatal("nothing left to release")
	}
}

// TestUnrelatedServerOfTheSameName moves between nodes that the lost original has nothing to do with.
func TestUnrelatedServerOfTheSameName(t *testing.T) {
	r, id := orphan(t)
	r.abandon(t, id)
	r.w.restore("c")
	r.w.empty("d")
	r.w.set(func() { r.w.forced = true }) // two servers that only share the id
	j, err := r.Start(Job{Server: "smp", From: "c", To: "d", Port: 1})
	if err != nil {
		t.Fatal(err)
	}
	r.wait(t, j.ID, StateDone)
	r.w.set(func() { r.w.nodes["a"].down = false })
	until(t, "unlock", r.free)
}

// TestReleaseThatHasBegunStopsThePayments: the target is away and still has the marker, or the grants are missing.
func TestReleaseThatHasBegunStopsThePayments(t *testing.T) {
	ctx := context.Background()
	for _, call := range []string{"b.Finish", "Grants a>b"} {
		begin := func(t *testing.T, unlocked bool) (*rig, string) {
			r := setup(t, false)
			r.w.refuse(call)
			id := r.begin(t)
			r.wait(t, id, StateDone)
			r.w.set(func() {
				r.w.forced = true
				r.w.nodes["b"].down = true
			})
			if unlocked && call != "b.Finish" {
				r.w.set(func() {
					r.w.hook = func(_ context.Context, c string, after bool) error {
						if strings.HasPrefix(c, "Grants") {
							return errRefused
						}
						return nil
					}
				})
			} else {
				r.w.fail("a.Unlock", unlocked, 1, errLost)
			}
			if r.Release(ctx, id, true) == nil {
				t.Fatal("unclear")
			}
			r.w.set(func() { r.w.hook = nil; r.w.calls = nil; r.w.nodes["b"].down = false })
			return r, id
		}
		t.Run(call+", source free", func(t *testing.T) {
			r, id := begin(t, true)
			time.Sleep(50 * time.Millisecond) // several rounds of the background
			if r.w.count("b.Finish")+r.w.count("Grants a>b")+r.w.count("a.Moved") != 0 {
				t.Fatalf("paid for a move that is being taken back: %v", r.w.calls)
			}
			if r.NodeBusy("b") || r.Keep(id) == nil || r.Delete(ctx, id) == nil {
				t.Fatal("the original is free already")
			}
			if !errors.Is(r.Release(ctx, id, false), ErrTargetHasServer) {
				t.Fatal("needs force")
			}
			if err := r.Release(ctx, id, true); err != nil {
				t.Fatal(err)
			}
			if j, _ := r.Get(id); j.Decision != DecisionReleased || j.Error != "" || r.w.grants != "a" || r.w.lock("a") != nil {
				t.Fatalf("%+v, grants on %s", j, r.w.grants)
			}
		})
		t.Run(call+", source still locked", func(t *testing.T) {
			r, id := begin(t, false)
			r.w.set(func() { r.w.forced = false })
			if err := r.Keep(id); err != nil { // the user takes the new server after all
				t.Fatal(err)
			}
			until(t, "payment", func() bool { j, _ := r.Get(id); return j.Error == "" })
			if r.w.grants != "b" || r.w.nodes["b"].marker != "" || r.w.lock("a") == nil {
				t.Fatal("the move should be complete")
			}
		})
	}
}

func TestOldFinishRecordOwesEverything(t *testing.T) {
	path := filepath.Join(t.TempDir(), "m.json")
	if err := save(path, []record{{Job: Job{ID: "x", State: StateFinish}}, {Job: Job{ID: "y", State: StateDone}}}); err != nil {
		t.Fatal(err)
	}
	jobs, err := load(path)
	if err != nil || jobs[0].Owed != (debts{Grants: true, Finish: true, Moved: true}) || jobs[1].Owed != (debts{}) {
		t.Fatal(err, jobs)
	}
}

func TestMarkIsPaidWhenTheLockIsGone(t *testing.T) {
	r := setup(t, false)
	heal := r.w.refuse("a.Moved")
	id := r.begin(t)
	r.wait(t, id, StateDone)
	r.w.set(func() { r.w.forced = true; r.w.nodes["a"].servers["smp"].Move = nil }) // by hand
	heal()
	until(t, "payment", func() bool { j, _ := r.Get(id); return j.Error == "" })
}

func TestOldOwedUnlockOfARemovedNodeIsDropped(t *testing.T) {
	w := newWorld(false)
	w.nodes["a"].servers["smp"].Move = &server.Move{ID: "other"}
	path := filepath.Join(t.TempDir(), "m.json")
	job := func(id, from string, age time.Duration) record {
		return record{Job: Job{ID: id, Server: "smp", From: from, To: "b", State: StateFailed, Decision: DecisionReleased,
			Finished: time.Now().Add(-age)}, Owed: debts{Unlock: true}}
	}
	if err := save(path, []record{job("gone", "z", 31*24*time.Hour), job("recent", "z", time.Hour), job("known", "a", 31*24*time.Hour)}); err != nil {
		t.Fatal(err)
	}
	r := open(t, w, path)
	r.Resume()
	var ids []string
	for _, j := range r.Jobs() {
		ids = append(ids, j.ID)
	}
	if !slices.Equal(ids, []string{"known", "recent"}) {
		t.Fatal(ids)
	}
}

// TestCallOffKeepsWhatOthersHaveSuperseded: a is lost, the server was restored on c and moved to b. Taking that move
// back and calling it off again must not free a, because the server is still on b.
func TestCallOffKeepsWhatOthersHaveSuperseded(t *testing.T) {
	ctx := context.Background()
	for _, how := range []string{"refused", "keep", "restart, refused", "restart, keep"} {
		t.Run(how, func(t *testing.T) {
			r, lost := orphan(t)
			r.abandon(t, lost)
			r.w.restore("c")
			j, err := r.Start(Job{Server: "smp", From: "c", FromName: "C", To: "b", ToName: "B", Port: 1})
			if err != nil {
				t.Fatal(err)
			}
			r.wait(t, j.ID, StateDone)
			r.w.set(func() { r.w.nodes["b"].down = true })
			if how != "refused" {
				r.w.fail("c.Unlock", false, -1, errLost)
				if err := r.Release(ctx, j.ID, true); !errors.Is(err, errLost) {
					t.Fatal(err)
				}
			}
			if strings.HasPrefix(how, "restart") {
				r.Close()
				r = open(t, r.w, r.path)
				r.Resume()
			}
			if strings.HasSuffix(how, "refused") {
				r.w.fail("c.Unlock", false, -1, errRefused)
				if err := r.Release(ctx, j.ID, true); !errors.Is(err, errRefused) {
					t.Fatal(err)
				}
			}
			r.w.set(func() { r.w.hook = nil; r.w.nodes["b"].down = false })
			if strings.HasSuffix(how, "keep") {
				if err := r.Keep(j.ID); err != nil {
					t.Fatal(err)
				}
			}
			n := r.w.count("a.Server")
			r.w.set(func() { r.w.nodes["a"].down = false })
			until(t, "checks", func() bool { return r.w.count("a.Server") > n+3 })
			if old, _ := r.Get(lost); r.free() || !strings.Contains(old.Error, textSuperseded) {
				t.Fatalf("a and b could both start: %q", old.Error)
			}
		})
	}
}

// TestCallOffRestoresOtherJobs: a -> b -> c, c is lost. The release of b is unclear, then the one of a is refused.
func TestCallOffRestoresOtherJobs(t *testing.T) {
	ctx := context.Background()
	for _, restart := range []bool{false, true} {
		r, first, second := chain(t)
		r.w.set(func() { r.w.nodes["c"].down = true })
		r.w.fail("b.Unlock", false, -1, errLost)
		if !errors.Is(r.Release(ctx, second, true), errLost) {
			t.Fatal("unclear")
		}
		r.w.set(func() { r.w.nodes["b"].down = true })
		if restart { // the release of a gets lost as well before it is refused
			r.w.fail("a.Unlock", false, -1, errLost)
			if !errors.Is(r.Release(ctx, first, true), errLost) {
				t.Fatal("unclear")
			}
			r.Close()
			r = open(t, r.w, r.path)
		}
		heal := r.w.refuse("a.Unlock")
		if !errors.Is(r.Release(ctx, first, true), errRefused) {
			t.Fatal("refused")
		}
		heal()
		if j, _ := r.Get(second); j.From != "b" || j.To != "c" || j.ToName != "C" {
			t.Fatalf("restart=%v: the job now goes %s -> %s (%s)", restart, j.From, j.To, j.ToName)
		}
		if j, _ := r.Get(first); j.To != "b" {
			t.Fatalf("the release of b is still open, so a depends on b: %s", j.To)
		}
		// b can be released after all, and then a cannot.
		r.w.set(func() { r.w.nodes["b"].down = false })
		if err := r.Release(ctx, second, true); err != nil {
			t.Fatal(err)
		}
		if err := r.Release(ctx, first, true); !errors.Is(err, ErrTargetHasServer) {
			t.Fatal(err)
		}
	}
}

// TestJobShowsWhereTheServerCanBe: rights on the target only count while OnTarget is set.
func TestJobShowsWhereTheServerCanBe(t *testing.T) {
	for _, c := range []struct {
		r    record
		want bool
	}{
		{record{Job: Job{State: StatePrepare}}, false},
		{record{Job: Job{State: StateVerify}}, false},
		{record{Job: Job{State: StateCommit}}, true},
		{record{Job: Job{State: StateStart}}, true},
		{record{Job: Job{State: StateFinish}}, true},
		{record{Job: Job{State: StateDone}}, true},
		{record{Job: Job{State: StateDone, Decision: DecisionKeep}}, true},
		{record{Job: Job{State: StateDone, Decision: DecisionReleased}}, false},
		{record{Job: Job{State: StateRollback}, Undo: StateCopy}, false},
		{record{Job: Job{State: StateRollback}, Undo: StateStart}, true},
		{record{Job: Job{State: StateFailed}, Undo: StateStart}, false},
		{record{Job: Job{State: StateCancelled}, Undo: StateCopy}, false},
	} {
		if got := c.r.view().OnTarget; got != c.want {
			t.Errorf("%s, undo %q, decision %q: %v", c.r.State, c.r.Undo, c.r.Decision, got)
		}
	}
}

func TestJobShowsWhatIsLeft(t *testing.T) {
	r, id := orphan(t)
	if j, _ := r.Get(id); j.SourceLocked {
		t.Fatal("the move has not ended yet")
	}
	r.abandon(t, id)
	if j, _ := r.Get(id); !j.SourceLocked || j.Superseded {
		t.Fatalf("%+v", j)
	}
	r.w.set(func() { r.w.nodes["a"].down = false })
	until(t, "unlock", func() bool { j, _ := r.Get(id); return !j.SourceLocked })

	r, first, lost := lostInTheMiddle(t)
	if err := r.Release(context.Background(), first, true); err != nil {
		t.Fatal(err)
	}
	if j, _ := r.Get(lost); !j.SourceLocked || !j.Superseded {
		t.Fatalf("%+v", j)
	}

	// Keep can end a finish only if nothing but the source is missing.
	c := record{Job: Job{State: StateFinish}, Owed: debts{Moved: true}, sourceDown: true}
	if !c.view().SourceOnly {
		t.Fatal("only the source is missing")
	}
	c.Owed.Grants = true
	if c.view().SourceOnly {
		t.Fatal("the grants are missing as well")
	}
}

func TestBrief(t *testing.T) {
	in := textCheck + ": Post \"https://10.0.0.3:8421\": refused\n10.0.0.3 again\n" + textLeftovers
	if got := Brief(in); got != textCheck+"\n"+textLeftovers {
		t.Fatal(got)
	}
	if Brief("") != "" || Brief("dial tcp 10.0.0.3") != "" {
		t.Fatal("unknown text")
	}
}
