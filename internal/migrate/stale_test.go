package migrate

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"cubeherd/internal/server"
)

// replace puts another server with the same id on a node, like a user who has deleted the moved one.
func (w *world) replace(node string) {
	w.set(func() {
		n := w.nodes[node]
		n.servers["smp"] = &server.Server{ID: "smp", Name: "another", CreatedAt: time.Now()}
		n.data, n.running, n.ran, n.marker = map[string][]byte{}, false, false, ""
	})
}

func (w *world) grantsOn() string { w.mu.Lock(); defer w.mu.Unlock(); return w.grants }

// doneWith is done for a server with this creation date.
func doneWith(t *testing.T, created time.Time) (*rig, string) {
	t.Helper()
	r := setup(t, true)
	r.w.nodes["a"].servers["smp"].CreatedAt = created
	id := r.begin(t)
	r.wait(t, id, StateDone)
	return r, id
}

func TestReplacedServerOnTheTarget(t *testing.T) {
	ctx := context.Background()
	for _, created := range []time.Time{{}, time.Now().Add(-time.Hour).In(time.FixedZone("x", 7200))} {
		r, id := doneWith(t, created)
		if r.w.nodes["b"].servers["smp"].CreatedAt.IsZero() {
			t.Fatal("the target's server has no date to recognise it by")
		}
		r.Close()
		r = open(t, r.w, r.path) // the date has been through the file
		r.w.replace("b")
		if err := r.Delete(ctx, id); !errors.Is(err, ErrTargetReplaced) || r.w.count("a.Delete") != 0 {
			t.Fatalf("the only copy: %v", err)
		}
		if err := r.Release(ctx, id, false); !errors.Is(err, ErrTargetReplaced) || r.w.lock("a") == nil {
			t.Fatalf("released without a warning: %v", err)
		}
		r.w.set(func() { r.w.forced = true })
		if err := r.Release(ctx, id, true); err != nil || r.w.lock("a") != nil {
			t.Fatal(err)
		}
		if r.w.grantsOn() != "b" {
			t.Fatal("the rights on the other server were taken away")
		}
	}
}

func TestDeleteOfTheSameServer(t *testing.T) {
	for _, created := range []time.Time{{}, time.Now().Add(-time.Hour)} {
		r, id := doneWith(t, created)
		r.Close()
		r = open(t, r.w, r.path)
		if err := r.Delete(context.Background(), id); err != nil {
			t.Fatal(err)
		}
	}
}

// The server goes a -> b -> c, back to b, and on to a third place. Every old copy still belongs to the same server.
func TestIdentityTravelsAlong(t *testing.T) {
	for _, created := range []time.Time{{}, time.Now().Add(-time.Hour)} {
		ctx := context.Background()
		r, first := doneWith(t, created)
		r.w.set(func() {
			for _, id := range []string{"c", "d"} {
				r.w.nodes[id] = &fakeNode{w: r.w, id: id, servers: map[string]*server.Server{}, data: map[string][]byte{}}
			}
		})
		move := func(from, to string) string {
			j, err := r.Start(Job{Server: "smp", From: from, To: to, Port: 1})
			if err != nil {
				t.Fatal(err)
			}
			r.wait(t, j.ID, StateDone)
			return j.ID
		}
		second := move("b", "c")
		r.w.set(func() { c := r.w.nodes["c"]; delete(c.servers, "smp"); clear(c.data); c.running, c.ran = false, false })
		if err := r.Release(ctx, first, false); err != nil { // a has the server again, with its old definition
			t.Fatal(err)
		}
		third := move("a", "d")
		if err := r.Delete(ctx, second); err != nil { // the old copy on b now depends on d
			t.Fatal(err)
		}
		if err := r.Delete(ctx, third); err != nil {
			t.Fatal(err)
		}
	}
}

func TestKeepWithAReplacedTargetAndALostSource(t *testing.T) {
	r := setup(t, true)
	r.w.atCall("a.Moved", false, func() { r.w.set(func() { r.w.nodes["a"].down = true }) })
	id := r.begin(t)
	until(t, "only the source is missing", func() bool { j, _ := r.Get(id); return j.SourceOnly })
	r.w.replace("b")
	if err := r.Keep(id); err != nil {
		t.Fatal("no way out: ", err)
	}
}

func TestLateGrantsDoNotReachAnotherServer(t *testing.T) {
	r := setup(t, true)
	heal := r.w.refuse("Grants a>b")
	id := r.begin(t)
	r.wait(t, id, StateDone)
	r.w.replace("b")
	heal()
	until(t, "the debt is dropped", func() bool { j, _ := r.get(id); return !j.Owed.Grants })
	if g := r.w.grantsOn(); g != "a" {
		t.Fatalf("grants on %q", g)
	}
}

func TestRollbackEndsWhenTheTargetWasReplaced(t *testing.T) {
	r := setup(t, true)
	r.w.nodes["b"].abortFails = -1
	r.w.fail("b.Start", false, -1, errRefused)
	id := r.begin(t)
	r.waiting(t, id, StateRollback, errPartial.Error())
	r.w.set(func() { r.w.forced = true })
	r.w.replace("b")
	r.wait(t, id, StateFailed)
	if !r.w.nodes["a"].running {
		t.Fatal("the original is still down")
	}
}

// older starts a dashboard with an older version of the job.
func (r *rig) older(t *testing.T, id string, s State, fn func(c *record)) *rig {
	t.Helper()
	r.Close()
	jobs, err := load(r.path)
	if err != nil {
		t.Fatal(err)
	}
	for i := range jobs {
		c := &jobs[i]
		if c.ID != id {
			continue
		}
		c.State, c.Finished, c.Decision, c.Good, c.Error = s, time.Time{}, "", !s.beforeCommit() && s != StateCommit, ""
		c.Staged, c.Locked = s != StatePrepare, s != StatePrepare && s != StateLock
		def := definition(&server.Server{ID: "smp", Name: "SMP", CreatedAt: c.Born, ExtraEnv: []server.KV{{Key: "TOKEN"}}}, c.Job)
		switch s {
		case StatePrepare, StateLock:
			if s == StatePrepare {
				c.Born, c.WasRunning = time.Time{}, false
			}
		case StateFinish:
			c.handOver()
		default:
			c.Def = def
		}
		if fn != nil {
			fn(c)
		}
	}
	path := filepath.Join(t.TempDir(), "old.json")
	if err := save(path, jobs); err != nil {
		t.Fatal(err)
	}
	n := open(t, r.w, path)
	n.Resume()
	return n
}

// ended waits for the end of the job without expecting a result.
func (r *rig) ended(t *testing.T, id string) Job {
	t.Helper()
	until(t, "end of the job", func() bool { j, _ := r.get(id); return !j.Active() && j.Owed == (debts{}) })
	j, _ := r.Get(id)
	return j
}

// TestOlderFile restores migrations.json from every step of a move that was completed long ago, whatever has become
// of the two copies since.
func TestOlderFile(t *testing.T) {
	ctx := context.Background()
	states := []State{StatePrepare, StateLock, StateCopy, StateVerify, StateCommit, StateStart, StateFinish}
	for _, s := range states {
		for _, created := range []time.Time{{}, time.Now().Add(-time.Hour)} {
			run := func(name string, prepare func(w *world, id string), check func(t *testing.T, r *rig, id string)) {
				t.Run(fmt.Sprintf("%s/%s/zero=%v", s, name, created.IsZero()), func(t *testing.T) {
					r, id := doneWith(t, created)
					r.w.set(func() { prepare(r.w, id) })
					r = r.older(t, id, s, nil)
					r.ended(t, id)
					check(t, r, id)
				})
			}
			for _, phase := range []string{server.MoveMoved, server.MoveMoving} {
				for _, ready := range []bool{true, false} {
					run(fmt.Sprintf("%s/ready=%v", phase, ready), func(w *world, id string) {
						w.nodes["a"].servers["smp"].Move.Phase = phase
						if !ready {
							w.nodes["b"].marker = id
						}
					}, func(t *testing.T, r *rig, id string) {
						r.moved(t, true)
						if r.w.nodes["a"].started != 0 || r.w.nodes["b"].started > 2 {
							t.Fatal("started again")
						}
						if j, _ := r.Get(id); j.State != StateDone || j.Decision != "" {
							t.Fatalf("%+v", j)
						}
						if err := r.Delete(ctx, id); err != nil {
							t.Fatal("no way to delete the old copy: ", err)
						}
					})
				}
			}
			run("never started on the target", func(w *world, id string) { // a stopped server, its mark is still owed
				w.nodes["a"].servers["smp"].Move.Phase, w.nodes["a"].servers["smp"].Move.WasRunning = server.MoveMoving, false
				b := w.nodes["b"]
				b.running, b.ran = false, false
			}, func(t *testing.T, r *rig, id string) {
				if r.w.lock("a") == nil || r.w.nodes["b"].servers["smp"] == nil || r.w.grantsOn() != "b" {
					t.Fatal("the move was undone")
				}
			})
			run("target deleted", func(w *world, id string) {
				b := w.nodes["b"]
				b.servers, b.data, b.running, b.ran = map[string]*server.Server{}, map[string][]byte{}, false, false
			}, func(t *testing.T, r *rig, id string) {
				if err := r.Release(ctx, id, false); err != nil || r.w.lock("a") != nil || r.w.grantsOn() != "a" {
					t.Fatal("no way back: ", err)
				}
			})
			run("target replaced", func(w *world, id string) {
				b := w.nodes["b"]
				b.servers = map[string]*server.Server{"smp": {ID: "smp", Name: "another", CreatedAt: time.Now()}}
				b.data, b.running, b.ran = map[string][]byte{}, false, false
			}, func(t *testing.T, r *rig, id string) {
				if err := r.Delete(ctx, id); !errors.Is(err, ErrTargetReplaced) {
					t.Fatal(err)
				}
				r.w.set(func() { r.w.forced = true })
				if err := r.Release(ctx, id, true); err != nil || r.w.lock("a") != nil || r.w.nodes["b"].servers["smp"].Name != "another" {
					t.Fatal("no way back: ", err)
				}
			})
			run("old copy deleted", func(w *world, id string) {
				a := w.nodes["a"]
				a.servers, a.data = map[string]*server.Server{}, map[string][]byte{}
			}, func(t *testing.T, r *rig, id string) {
				if b := r.w.nodes["b"]; b.servers["smp"] == nil || !b.running || r.w.grantsOn() != "b" {
					t.Fatal("the server on the target was touched")
				}
				if j, _ := r.Get(id); s == StatePrepare {
					return // that file does not know the server yet, so the job just ends
				} else if j.State != StateDone {
					t.Fatalf("%+v", j)
				}
				if err := r.Delete(ctx, id); err != nil {
					t.Fatal(err)
				}
			})
			run("old copy deleted, new server in its place", func(w *world, id string) {
				a := w.nodes["a"]
				a.servers["smp"], a.data = &server.Server{ID: "smp", Name: "another", CreatedAt: time.Now()}, map[string][]byte{}
				w.forced = true
			}, func(t *testing.T, r *rig, id string) {
				if b := r.w.nodes["b"]; b.servers["smp"] == nil || !b.running || r.w.nodes["a"].running || r.w.grantsOn() != "b" {
					t.Fatal("something was touched")
				}
				if r.Delete(ctx, id) == nil {
					t.Fatal("the other server on the source counts as the old copy")
				}
			})
			for _, there := range []bool{false, true} { // forced: the target came back with the server
				run(fmt.Sprintf("released/target=%v", there), func(w *world, id string) {
					a, b := w.nodes["a"], w.nodes["b"]
					a.servers["smp"].Move, a.running, w.grants = nil, true, "a"
					b.running = false
					if w.forced = there; there {
						b.marker = id
					} else {
						b.servers, b.data, b.ran = map[string]*server.Server{}, map[string][]byte{}, false
					}
				}, func(t *testing.T, r *rig, id string) {
					a, b := r.w.nodes["a"], r.w.nodes["b"]
					if !a.running || a.servers["smp"].Move != nil || a.started != 0 || r.w.grantsOn() != "a" {
						t.Fatalf("the original was touched, grants on %s", r.w.grantsOn())
					}
					if b.running || b.started != 1 || (b.servers["smp"] != nil) != there || there && b.marker == "" {
						t.Fatal("the other copy was made usable")
					}
				})
			}
		}
	}
}

// TestOlderFileOfAnUnreachableTarget: the target is asked for a while. After that the original comes back as after
// every restart, and the job follows the target once that says that it has the server.
func TestOlderFileOfAnUnreachableTarget(t *testing.T) {
	r, id := done(t)
	r.w.set(func() {
		r.w.forced = true
		r.w.nodes["a"].servers["smp"].Move.Phase = server.MoveMoving
		r.w.nodes["b"].marker, r.w.nodes["b"].down = id, true
	})
	r = r.older(t, id, StateCopy, nil)
	until(t, "original", func() bool { return r.w.lock("a") == nil })
	if n := r.w.count("b.Abort"); n < refusals-1 {
		t.Fatalf("the target was asked only %d times", n)
	}
	r.w.set(func() { r.w.nodes["b"].down = false })
	if j := r.ended(t, id); j.State != StateDone || j.Error != textTwice {
		t.Fatalf("%+v", j)
	}
	if b := r.w.nodes["b"]; b.marker != "" || r.w.grantsOn() != "b" {
		t.Fatal("the new server is not usable")
	}
	if err := r.Keep(id); err != nil {
		t.Fatal(err)
	}
}

func TestOlderFileOfAnUnreachableSource(t *testing.T) {
	for _, s := range []State{StatePrepare, StateLock, StateCopy, StateCommit} {
		for _, abandon := range []bool{false, true} {
			r, id := done(t)
			r.w.set(func() { r.w.nodes["a"].down = true })
			r = r.older(t, id, s, nil)
			r.waiting(t, id, StateRollback, "")
			if abandon {
				if s != StatePrepare {
					continue // the target has the server, so nothing can be abandoned
				}
				until(t, "the way out", func() bool { j, _ := r.Get(id); return j.ForceRelease })
				if err := r.Release(context.Background(), id, true); err != nil {
					t.Fatal(err)
				}
			}
			r.w.set(func() { r.w.nodes["a"].down = false })
			r.ended(t, id)
			r.moved(t, true)
		}
	}
}

// TestRestartWithoutTheTarget: an ordinary restart gives the original back even if the target does not answer.
func TestRestartWithoutTheTarget(t *testing.T) {
	for _, call := range beforeCommit {
		r := setup(t, true)
		crash(t, r, call, true)
		r.w.set(func() { r.w.nodes["b"].down = true })
		r2 := open(t, r.w, r.path+".crash")
		r2.Resume()
		id := r2.Jobs()[0].ID
		until(t, call, func() bool {
			return r.w.lock("a") == nil && func() bool { r.w.mu.Lock(); defer r.w.mu.Unlock(); return r.w.nodes["a"].running }()
		})
		r.w.set(func() { r.w.nodes["b"].down = false })
		if j := r2.wait(t, id, StateFailed); j.Error != textRestarted {
			t.Fatalf("%s: %q", call, j.Error)
		}
		r2.restored(t, true)
	}
}

// TestRestartWithLeftovers: files without a definition do not keep the original locked, also after a restart.
func TestRestartWithLeftovers(t *testing.T) {
	r := setup(t, true)
	crash(t, r, "b.Imported", true)
	r.w.nodes["b"].abortFails = -1
	r2 := open(t, r.w, r.path+".crash")
	r2.Resume()
	r2.wait(t, r2.Jobs()[0].ID, StateFailed)
	if !r.w.nodes["a"].running || slices.Contains(r.w.calls, "b.Commit") {
		t.Fatal("the original is still down")
	}
}

func TestForcedReleaseOfAMarkedSource(t *testing.T) {
	r := setup(t, true)
	r.w.atCall("Grants a>b", false, func() { r.w.set(func() { r.w.nodes["b"].down = true }) })
	id := r.begin(t)
	until(t, "mark", func() bool {
		r.w.mu.Lock()
		defer r.w.mu.Unlock()
		m := r.w.nodes["a"].servers["smp"].Move
		return m != nil && m.Phase == server.MoveMoved
	})
	r.w.set(func() { r.w.forced = true })
	if err := r.Release(context.Background(), id, true); err != nil {
		t.Fatal(err)
	}
	r.wait(t, id, StateFailed)
	if r.w.lock("a") != nil || r.w.grantsOn() != "a" {
		t.Fatal("the user's decision was overruled")
	}
}

// TestOlderFileBeforeTheFirstStart: the target has the definition but has never run it, so the move is undone, in the
// right order.
func TestOlderFileBeforeTheFirstStart(t *testing.T) {
	for _, s := range []State{StatePrepare, StateLock, StateCopy, StateVerify} {
		r, id := done(t)
		r.w.set(func() {
			r.w.nodes["a"].servers["smp"].Move.Phase = server.MoveMoving
			b := r.w.nodes["b"]
			b.marker, b.running, b.ran = id, false, false
		})
		r = r.older(t, id, s, nil)
		r.wait(t, id, StateFailed)
		r.restored(t, true)
	}
}

func TestRestartWithATargetThatAnswersLate(t *testing.T) {
	r := setup(t, true)
	crash(t, r, "b.Imported", true)
	r.w.fail("b.Server", false, 1, errLost)
	r2 := open(t, r.w, r.path+".crash")
	r2.Resume()
	r2.wait(t, r2.Jobs()[0].ID, StateFailed)
	r2.restored(t, true)
}
