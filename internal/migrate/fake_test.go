package migrate

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"sync"
	"testing"

	"cubeherd/internal/api"
	"cubeherd/internal/manager"
	"cubeherd/internal/server"
)

// world is two nodes in memory. After every call it checks what a move must never break: at most one copy can be
// started, at most one runs, and one copy is complete.
type world struct {
	mu         sync.Mutex
	nodes      map[string]*fakeNode
	grants     string // node that holds the access grants of "smp"
	stale      bool   // the target still has grants of an earlier server
	extra      bool   // an admin has added a grant on the target after the commit
	calls      []string
	violations []string
	forced     bool // the user released the source although the target is unreachable
	audits     []string

	// hook runs around the effect of every call; an error before the effect prevents it, one after it hides the success.
	hook func(ctx context.Context, call string, after bool) error
}

type fakeNode struct {
	w         *world
	id        string
	down      bool
	servers   map[string]*server.Server
	data      map[string][]byte // part -> content
	removed   bool              // from the settings of the dashboard
	marker    string
	running   bool
	ran       bool
	report    api.TransferReport
	check     api.TransferCheck
	started   int
	tarFails  bool
	wasLocked bool
	// abortFails makes that many aborts stop halfway (< 0: all): the data is gone, the definition only with abortDef.
	abortFails int
	abortDef   bool
}

// link is a node as one runner sees it; dead cuts it off, like the death of the dashboard.
type link struct {
	*fakeNode
	dead *dead
}

type dead struct {
	mu sync.Mutex
	on bool
}

func (d *dead) set() { d.mu.Lock(); d.on = true; d.mu.Unlock() }
func (d *dead) is() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.on
}

var (
	errDown    = &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}
	errLost    = &net.OpError{Op: "read", Net: "tcp", Err: errors.New("connection reset by peer")}
	errRefused = errors.New("refused by the node")
	errPartial = errors.New("unlinkat backups: input/output error")
	parts      = map[string][]byte{api.PartData: bytes.Repeat([]byte("level.dat "), 40_000), api.PartBackups: []byte("backups")}
)

func newWorld(running bool) *world {
	w := &world{nodes: map[string]*fakeNode{}, grants: "a", stale: true}
	for _, id := range []string{"a", "b"} {
		w.nodes[id] = &fakeNode{w: w, id: id, servers: map[string]*server.Server{}, data: map[string][]byte{}}
	}
	a := w.nodes["a"]
	a.servers["smp"] = &server.Server{ID: "smp", Name: "SMP", Port: 25565, DataDir: "/srv/old", ExtraEnv: []server.KV{{Key: "TOKEN", Value: "hunter2"}}}
	a.running, a.ran = running, running
	for k, v := range parts {
		a.data[k] = v
	}
	return w
}

func (w *world) verify(call string) {
	startable, up, complete := 0, 0, 0
	for _, n := range w.nodes {
		if s := n.servers["smp"]; s != nil {
			if bytes.Equal(n.data[api.PartData], parts[api.PartData]) {
				complete++
			}
			if s.Move == nil {
				startable++
			}
		}
		if n.running {
			up++
		}
	}
	if !w.forced && (startable > 1 || up > 1) || complete == 0 {
		w.violations = append(w.violations, fmt.Sprintf("%s: %d startable, %d running, %d complete", call, startable, up, complete))
	}
}

func (w *world) do(ctx context.Context, d *dead, n *fakeNode, method string, effect func() error) error {
	call := method
	if n != nil {
		call = n.id + "." + method
	}
	w.mu.Lock()
	hook := w.hook
	w.calls = append(w.calls, call)
	w.mu.Unlock()
	if hook != nil {
		if err := hook(ctx, call, false); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if d.is() {
		return errDown
	}
	w.mu.Lock()
	if n != nil && n.down {
		w.mu.Unlock()
		return errDown
	}
	err := effect()
	w.verify(call)
	w.mu.Unlock()
	if err != nil {
		return err
	}
	if hook != nil {
		return hook(ctx, call, true)
	}
	return nil
}

func (w *world) count(call string) int {
	w.mu.Lock()
	defer w.mu.Unlock()
	n := 0
	for _, c := range w.calls {
		if c == call {
			n++
		}
	}
	return n
}

func (w *world) set(fn func()) { w.mu.Lock(); defer w.mu.Unlock(); fn() }

func (l link) do(ctx context.Context, m string, effect func() error) error {
	return l.w.do(ctx, l.dead, l.fakeNode, m, effect)
}

func (l link) locked(id, move string) *server.Server {
	if s := l.servers[id]; s != nil && s.Move != nil && s.Move.ID == move {
		return s
	}
	return nil
}

func (l link) Server(id string) (s *server.Server, err error) {
	err = l.do(context.Background(), "Server", func() error {
		have := l.servers[id]
		if have == nil {
			return server.ErrNotFound
		}
		c := *have
		if c.Move != nil {
			mv := *c.Move
			c.Move = &mv
		}
		s = &c
		return nil
	})
	return s, err
}

func (l link) TransferSource(ctx context.Context, id string) (out api.TransferSource, err error) {
	err = l.do(ctx, "Source", func() error {
		out = api.TransferSource{Bytes: int64(len(parts[api.PartData]) + len(parts[api.PartBackups])), Running: l.running, ExternalData: "/srv/old"}
		return nil
	})
	return out, err
}

func (l link) TransferCheck(ctx context.Context, c api.TransferCheck) (out api.TransferReport, err error) {
	err = l.do(ctx, "Check", func() error { l.check, out = c, l.report; return nil })
	return out, err
}

func (l link) TransferPrepare(ctx context.Context, s *server.Server, move string) error {
	return l.do(ctx, "Prepare", func() error {
		if l.servers[s.ID] != nil || l.marker != "" && l.marker != move {
			return errRefused
		}
		l.marker = move
		return nil
	})
}

func (l link) TransferLock(ctx context.Context, id string, mv server.Move) (out *server.Server, err error) {
	err = l.do(ctx, "Lock", func() error {
		s := l.servers[id]
		if s == nil {
			return server.ErrNotFound
		}
		if l.marker != "" { // the target of an unfinished move is locked as well
			return manager.ErrMoving
		}
		if s.Move == nil {
			mv.WasRunning = l.running
			s.Move = &mv
		} else if s.Move.ID != mv.ID {
			return errRefused
		}
		l.running, l.wasLocked = false, true
		c, m := *s, *s.Move
		c.Move = &m
		out = &c
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (l link) TransferUnlock(ctx context.Context, id, move string, start bool) error {
	return l.do(ctx, "Unlock", func() error {
		if start && !l.wasLocked {
			l.w.violations = append(l.w.violations, "a start was requested for a server that was never locked")
		}
		s := l.locked(id, move)
		if s == nil {
			return nil
		}
		s.Move = nil
		if start {
			l.running = true
			l.started++
		}
		return nil
	})
}

func (l link) TransferMoved(ctx context.Context, id, move string) error {
	return l.do(ctx, "Moved", func() error {
		if l.servers[id] == nil {
			return server.ErrNotFound
		}
		s := l.locked(id, move)
		if s == nil {
			return errRefused
		}
		s.Move.Phase = server.MoveMoved
		return nil
	})
}

func (l link) TransferExport(ctx context.Context, id, move, part string, w io.Writer) error {
	var b []byte
	err := l.do(ctx, "Export", func() error {
		if l.locked(id, move) == nil || l.running {
			return errRefused
		}
		b = l.data[part]
		return nil
	})
	for len(b) > 0 && err == nil {
		n := min(len(b), 32<<10)
		_, err = w.Write(b[:n])
		b = b[n:]
		if l.w.exportFails(len(b)) {
			return errors.New("tar: disk error")
		}
	}
	return err
}

func (w *world) exportFails(left int) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.nodes["a"].tarFails && left < 200_000
}

func (l link) TransferImport(ctx context.Context, id, move, part string, r io.Reader) error {
	if err := l.do(ctx, "Import", func() error {
		if l.marker != move {
			return errRefused
		}
		return nil
	}); err != nil {
		return err
	}
	b, err := io.ReadAll(r)
	if err != nil {
		return fmt.Errorf("import: %w", err)
	}
	return l.do(ctx, "Imported", func() error { l.data[part] = b; return nil })
}

func (l link) TransferDigest(ctx context.Context, id, move, part string) (sum string, err error) {
	err = l.do(ctx, "Digest", func() error {
		h := sha256.Sum256(l.data[part])
		sum = hex.EncodeToString(h[:])
		return nil
	})
	return sum, err
}

func (l link) TransferCommit(ctx context.Context, s *server.Server, move string) error {
	return l.do(ctx, "Commit", func() error {
		if l.marker != move {
			return errRefused
		}
		c := *s
		l.servers[s.ID] = &c
		return nil
	})
}

func (l link) TransferStart(ctx context.Context, id, move string) (ran bool, err error) {
	err = l.do(ctx, "Start", func() error {
		if l.servers[id] == nil {
			return server.ErrNotFound
		}
		if l.marker != move {
			return errRefused
		}
		l.running, l.ran = true, true
		l.started++
		return nil
	})
	return err == nil, err
}

func (l link) TransferFinish(ctx context.Context, id, move string) error {
	return l.do(ctx, "Finish", func() error {
		if l.servers[id] == nil {
			return server.ErrNotFound
		}
		l.marker = ""
		return nil
	})
}

func (l link) TransferAbort(ctx context.Context, id, move string) error {
	return l.do(ctx, "Abort", func() error {
		if l.marker != move {
			return nil
		}
		if l.ran {
			return manager.ErrHasRun
		}
		if l.abortFails != 0 {
			l.abortFails--
			delete(l.data, api.PartData)
			if l.abortDef {
				delete(l.servers, id)
			}
			return errPartial
		}
		l.marker = ""
		clear(l.data)
		delete(l.servers, id)
		return nil
	})
}

func (l link) TransferDelete(ctx context.Context, id, move string) error {
	return l.do(ctx, "Delete", func() error {
		if l.servers[id] == nil {
			return server.ErrNotFound
		}
		if s := l.locked(id, move); s == nil || s.Move.Phase != server.MoveMoved {
			return errRefused
		}
		delete(l.servers, id)
		return nil
	})
}

// moveGrants behaves like access.Store.MoveServerGrants.
func (w *world) moveGrants(d *dead, from, to string) error {
	return w.do(context.Background(), d, nil, "Grants "+from+">"+to, func() error {
		if from == "" {
			if w.grants == to {
				w.grants = "lost"
			}
			w.stale, w.extra = false, false
		} else if w.grants == from {
			w.grants = to
		}
		return nil
	})
}

func (w *world) check(t *testing.T) {
	t.Helper()
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, v := range w.violations {
		t.Errorf("invariant broken after %s", v)
	}
	if w.violations != nil {
		t.Logf("calls: %v", slices.Clone(w.calls))
	}
}
