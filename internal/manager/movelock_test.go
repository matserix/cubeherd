package manager

import (
	"archive/zip"
	"context"
	"errors"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"cubeherd/internal/docker"
	"cubeherd/internal/server"
)

const lockBackup = "20260101-040000_manual.tar.zst"

// dockerLog records what a test would have changed through Docker.
type dockerLog struct {
	mu    sync.Mutex
	calls []string
	cli   string // file the fake docker command appends to
}

func (d *dockerLog) list() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := append([]string(nil), d.calls...)
	if b, err := os.ReadFile(d.cli); err == nil {
		out = append(out, strings.Fields(string(b))...)
	}
	return out
}

// lockFixture is a stored server with data and a backup. Docker is replaced completely: every container reports to
// be running, and requests and commands that would change something are recorded.
func lockFixture(t *testing.T) (*Manager, *server.Server, *dockerLog) {
	t.Helper()
	m, s, _ := remoteFixture(t)
	bin := t.TempDir()
	d := &dockerLog{cli: filepath.Join(bin, "calls")}
	script := "#!/bin/sh\necho \"cli:$1\" >>'" + d.cli + "'\n"
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/json") {
			io.WriteString(w, `{"Id":"abc","State":{"Status":"running","Running":true},"Config":{"Labels":{"cubeherd.id":"`+s.ID+`"}},
				"Mounts":[{"Type":"bind","Source":"/nowhere","Destination":"/data"}]}`)
			return
		}
		d.mu.Lock()
		d.calls = append(d.calls, r.Method+" "+r.URL.Path)
		d.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("DOCKER_HOST", "tcp://"+strings.TrimPrefix(srv.URL, "http://"))
	dc, err := docker.New()
	if err != nil {
		t.Fatal(err)
	}
	m.Docker = dc

	s.Kind, s.Type, s.Version, s.Port = server.KindSoftware, "PAPER", "1.21.4", 25565
	s.CreatedAt = time.Now().Add(-30 * 24 * time.Hour)
	s.Uploads = []string{"custom.jar"}
	if err := m.Store.Save(s, m.globals()); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{
		"data/server.properties": "motd=x", "data/plugins/custom.jar": "jar", "data/world/level.dat": "world", "backups/" + lockBackup: "archive",
	} {
		p := filepath.Join(m.Store.Dir(s.ID), name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return m, s, d
}

// lockMove sets the lock directly in the store.
func lockMove(t *testing.T, m *Manager, id, phase string) {
	t.Helper()
	_, err := m.Store.Update(id, m.globals(), func(d *server.Server) {
		d.Move = &server.Move{ID: "0123456789abcdef", Phase: phase, To: "n2", ToName: "Node 2", WasRunning: true}
	})
	if err != nil {
		t.Fatal(err)
	}
}

// tree returns every file below dir with its content.
func tree(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(dir, func(p string, e fs.DirEntry, err error) error {
		if err != nil || e.IsDir() {
			return err
		}
		b, err := os.ReadFile(p)
		out[strings.TrimPrefix(p, dir)] = string(b)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func worldZipFile(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "world.zip")
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	zw := zip.NewWriter(f)
	if _, err := zw.Create("w/level.dat"); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return p
}

func waitOp(t *testing.T, m *Manager, id string) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); m.Busy(id); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the operation does not end")
		}
	}
}

func TestMoveLockRefuses(t *testing.T) {
	ctx := context.Background()
	calls := []struct {
		name string
		call func(m *Manager, s *server.Server) error
	}{
		{"Start", func(m *Manager, s *server.Server) error { return m.Start(s.ID) }},
		{"Restart", func(m *Manager, s *server.Server) error { return m.Restart(s.ID) }},
		{"Stop", func(m *Manager, s *server.Server) error { return m.Stop(s.ID) }},
		{"Apply save only", func(m *Manager, s *server.Server) error { s.Name = "changed"; return m.Apply(s, false, false) }},
		{"Apply restart", func(m *Manager, s *server.Server) error { s.Name = "changed"; return m.Apply(s, false, true) }},
		{"ApplyUpdate", func(m *Manager, s *server.Server) error { return m.ApplyUpdate(s, true, true, true) }},
		{"Uninstall", func(m *Manager, s *server.Server) error { return m.Uninstall(s.ID, RemoveAll) }},
		{"Uninstall keep", func(m *Manager, s *server.Server) error { return m.Uninstall(s.ID, RemoveKeepData) }},
		{"BackupNow", func(m *Manager, s *server.Server) error { return m.BackupNow(s.ID, ReasonManual) }},
		{"Restore", func(m *Manager, s *server.Server) error { return m.Restore(s.ID, lockBackup, false) }},
		{"UploadBackup", func(m *Manager, s *server.Server) error { return m.UploadBackup(s.ID, lockBackup) }},
		{"VerifyBackup", func(m *Manager, s *server.Server) error { return m.VerifyBackup(s.ID, lockBackup) }},
		{"DeleteBackup", func(m *Manager, s *server.Server) error { return m.DeleteBackup(s, lockBackup) }},
		{"DeleteBackupEverywhere", func(m *Manager, s *server.Server) error { return m.DeleteBackupEverywhere(ctx, s, lockBackup) }},
		{"WriteFile", func(m *Manager, s *server.Server) error {
			return m.WriteFile(ctx, s, "new.txt", strings.NewReader("x"))
		}},
		{"Remove", func(m *Manager, s *server.Server) error { return m.Remove(ctx, s, "world") }},
		{"StageWorld", func(m *Manager, s *server.Server) error {
			_, err := m.StageWorld(s, strings.NewReader("zip"))
			return err
		}},
		{"ImportWorld", func(m *Manager, s *server.Server) error {
			zip := worldZipFile(t)
			err := m.ImportWorld(s, zip)
			if _, serr := os.Stat(zip); !errors.Is(serr, os.ErrNotExist) {
				t.Error("the staged ZIP is left behind")
			}
			return err
		}},
		{"UploadAddon", func(m *Manager, s *server.Server) error {
			return m.UploadAddon(ctx, s, "new.jar", strings.NewReader("x"))
		}},
		{"DeleteUpload", func(m *Manager, s *server.Server) error { return m.DeleteUpload(ctx, s, "custom.jar") }},
		// Importing the locked server's container under another name would start a second copy on the same data.
		{"Import", func(m *Manager, s *server.Server) error {
			_, err := m.Import(ctx, "mc-"+s.ID, "Second copy")
			return err
		}},
	}
	for _, phase := range []string{server.MoveMoving, server.MoveMoved} {
		for _, c := range calls {
			t.Run(phase+"/"+c.name, func(t *testing.T) {
				m, s, d := lockFixture(t) // s stays the caller's copy from before the lock: Move is nil
				lockMove(t, m, s.ID, phase)
				before := tree(t, m.Store.Root())
				if err := c.call(m, s); !errors.Is(err, ErrMoving) {
					t.Errorf("err = %v, want ErrMoving", err)
				}
				if m.Op(s.ID) != nil {
					t.Error("an operation was started")
					waitOp(t, m, s.ID)
				}
				if after := tree(t, m.Store.Root()); !maps.Equal(before, after) {
					t.Errorf("files changed:\nbefore %q\nafter  %q", before, after)
				}
				if calls := d.list(); len(calls) > 0 {
					t.Errorf("Docker was used: %v", calls)
				}
			})
		}
	}
}

func TestMoveLockKeepsReading(t *testing.T) {
	m, s, _ := lockFixture(t)
	lockMove(t, m, s.ID, server.MoveMoved)
	ctx := context.Background()
	if txt, ok, err := m.ReadText(ctx, s, "server.properties"); err != nil || !ok || txt != "motd=x" {
		t.Errorf("ReadText = %q, %v, %v", txt, ok, err)
	}
	if f, _, _, err := m.OpenBackup(ctx, s, lockBackup); err != nil {
		t.Errorf("OpenBackup: %v", err)
	} else {
		f.Close()
	}
}

// A copy loaded before the lock changed must neither remove the lock nor bring it back.
func TestMoveLockSurvivesStaleCopies(t *testing.T) {
	m, s, _ := lockFixture(t)
	lockMove(t, m, s.ID, server.MoveMoving)
	if err := m.Store.Save(s, m.globals()); !errors.Is(err, ErrMoving) {
		t.Fatalf("Save over the lock = %v, want ErrMoving", err)
	}
	locked, err := m.Store.Get(s.ID)
	if err != nil || locked.Move == nil {
		t.Fatalf("the lock is gone: %+v, %v", locked, err)
	}
	if _, err := m.Store.Update(s.ID, m.globals(), func(d *server.Server) { d.Move = nil }); err != nil {
		t.Fatal(err)
	}
	if err := m.Apply(locked, false, false); err != nil {
		t.Fatalf("Apply after unlocking: %v", err)
	}
	if got, err := m.Store.Get(s.ID); err != nil || got.Move != nil {
		t.Fatalf("a stale copy locked the server again: %+v, %v", got, err)
	}
	// A damaged definition may have been a locked one.
	if err := os.WriteFile(filepath.Join(m.Store.Dir(s.ID), "cubeherd.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := m.Apply(s, false, false); err == nil {
		t.Error("a definition that cannot be read was overwritten")
	}
}

// run looks at the lock itself: an operation that passed an earlier check must not start once the lock is set.
func TestRunChecksMoveLock(t *testing.T) {
	m, s, _ := lockFixture(t)
	lockMove(t, m, s.ID, server.MoveMoving)
	ran := make(chan string, 2)
	if err := m.run(s.ID, server.StatusStarting, func(*Op) error { ran <- "run"; return nil }); !errors.Is(err, ErrMoving) {
		t.Errorf("run = %v, want ErrMoving", err)
	}
	waitOp(t, m, s.ID)
	hold := make(chan struct{})
	if err := m.runLocked(s.ID, server.StatusMoving, func(*Op) error { ran <- "runLocked"; <-hold; return nil }); err != nil {
		t.Fatalf("runLocked = %v", err)
	}
	if got := <-ran; got != "runLocked" {
		t.Errorf("%s was executed first", got)
	}
	if err := m.runLocked(s.ID, server.StatusMoving, func(*Op) error { return nil }); !errors.Is(err, ErrBusy) {
		t.Errorf("second runLocked = %v, want ErrBusy", err)
	}
	close(hold)
	waitOp(t, m, s.ID)
}

// A running upload is visible until it is stored completely, including the definition.
func TestWritingCoversWholeUpload(t *testing.T) {
	m, s, _ := lockFixture(t)
	writing := func() bool {
		m.mu.Lock()
		defer m.mu.Unlock()
		return m.writing(s.ID)
	}
	if writing() {
		t.Fatal("writing without a write")
	}
	pr, pw := io.Pipe()
	res := make(chan error, 1)
	go func() { res <- m.UploadAddon(context.Background(), s, "new.jar", pr) }()
	if _, err := pw.Write([]byte("half")); err != nil { // returns once the upload reads
		t.Fatal(err)
	}
	if !writing() {
		t.Error("a running upload is not counted")
	}
	pw.Close()
	if err := <-res; err != nil {
		t.Fatal(err)
	}
	if writing() {
		t.Error("the upload is still counted after its end")
	}

	first, err := m.beginWrite(s.ID)
	if err != nil {
		t.Fatal(err)
	}
	second, err := m.beginWrite(s.ID)
	if err != nil {
		t.Fatal(err)
	}
	first()
	first() // must not take the second write's place
	if !writing() {
		t.Error("the second write is not counted")
	}
	second()
	if writing() {
		t.Error("counted after both ended")
	}
}

// Setting the lock the documented way never overlaps with a write or an operation, whoever comes first.
func TestMoveLockRace(t *testing.T) {
	m, s, _ := lockFixture(t)
	for i := range 100 {
		if _, err := m.Store.Update(s.ID, m.globals(), func(d *server.Server) { d.Move = nil }); err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		var locked, wrote, ran bool
		hold := make(chan struct{})
		wg.Add(3)
		go func() {
			defer wg.Done()
			m.mu.Lock()
			defer m.mu.Unlock()
			if o := m.ops[s.ID]; m.writing(s.ID) || o != nil && o.running() {
				return
			}
			_, err := m.Store.Update(s.ID, m.globals(), func(d *server.Server) { d.Move = &server.Move{ID: "x", Phase: server.MoveMoving} })
			locked = err == nil
		}()
		var done func()
		go func() {
			defer wg.Done()
			var err error
			done, err = m.beginWrite(s.ID)
			wrote = err == nil
		}()
		go func() {
			defer wg.Done()
			ran = m.run(s.ID, server.StatusStarting, func(*Op) error { <-hold; return nil }) == nil
		}()
		wg.Wait()
		if locked == (wrote || ran) {
			t.Fatalf("round %d: locked=%v wrote=%v ran=%v", i, locked, wrote, ran)
		}
		if wrote {
			done()
		}
		close(hold)
		waitOp(t, m, s.ID)
	}
}

// waitSchedulerSleeps returns once the scheduler sleeps. It takes a wake-up only then, so two of them pass only if
// it neither spins nor hangs.
func waitSchedulerSleeps(t *testing.T, m *Manager) {
	t.Helper()
	timeout := time.After(5 * time.Second)
	for range 2 {
		select {
		case m.wake <- struct{}{}:
		case <-timeout:
			t.Fatal("the scheduler does not get to sleep")
		}
	}
	for len(m.wake) > 0 {
		select {
		case <-time.After(time.Millisecond):
		case <-timeout:
			t.Fatal("the scheduler does not get to sleep")
		}
	}
}

// overdue gives the stored server a plan whose run is due now.
func overdue(t *testing.T, m *Manager, s *server.Server, onlyIfActive bool) {
	t.Helper()
	s.Backup = &server.BackupPlan{Interval: "daily", Time: "04:00", Keep: 7, OnlyIfActive: onlyIfActive}
	if err := m.Store.Save(s, m.globals()); err != nil {
		t.Fatal(err)
	}
	m.started = time.Now().Add(-24 * time.Hour)
	if m.NextBackupFor(s).After(time.Now()) {
		t.Fatal("the fixture has no overdue backup")
	}
}

func (m *Manager) attempt(id string) time.Time {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.attempts[id]
}

// A copied folder is listed under the id of the original but does not carry its lock. The scheduler must neither
// back it up nor spin on it, and still end with its context.
func TestSchedulerSleepsWithCopyOfLockedServer(t *testing.T) {
	m, s, d := lockFixture(t)
	overdue(t, m, s, false)
	def, err := os.ReadFile(filepath.Join(m.Store.Dir(s.ID), "cubeherd.json"))
	if err != nil {
		t.Fatal(err)
	}
	dup := m.Store.Dir(s.ID) + "-copy"
	if err := os.MkdirAll(dup, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dup, "cubeherd.json"), def, 0o600); err != nil {
		t.Fatal(err)
	}
	lockMove(t, m, s.ID, server.MoveMoved)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stopped := make(chan struct{})
	go func() { m.RunScheduler(ctx); close(stopped) }()
	waitSchedulerSleeps(t, m)
	cancel()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("the scheduler ignores the end of its context")
	}
	if m.Op(s.ID) != nil || !m.attempt(s.ID).IsZero() || len(d.list()) > 0 {
		t.Errorf("op %v, attempt %s, Docker %v; want none", m.Op(s.ID), m.attempt(s.ID), d.list())
	}
}

// The lock arrives after the scheduler's check. The run must stay due for the time after an unlock.
func TestSchedulerKeepsRunLostToLock(t *testing.T) {
	for name, c := range map[string]struct {
		onlyIfActive bool
		container    string
		previous     time.Time
	}{
		"refused":                       {false, `{"State":{"Status":"running","Running":true}}`, time.Time{}},
		"refused with earlier attempt":  {false, `{"State":{"Status":"running","Running":true}}`, time.Now().Add(-72 * time.Hour)},
		"stopped by the move meanwhile": {true, `{"State":{"Status":"exited"}}`, time.Time{}},
	} {
		t.Run(name, func(t *testing.T) {
			m, s, _ := lockFixture(t)
			overdue(t, m, s, c.onlyIfActive)
			if !c.previous.IsZero() {
				m.attempts[s.ID] = c.previous
			}
			// The scheduler inspects the container between its check and the backup.
			var once sync.Once
			inspected := make(chan struct{})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				once.Do(func() { lockMove(t, m, s.ID, server.MoveMoving); close(inspected) })
				io.WriteString(w, c.container)
			}))
			defer srv.Close()
			t.Setenv("DOCKER_HOST", "tcp://"+strings.TrimPrefix(srv.URL, "http://"))
			dc, err := docker.New()
			if err != nil {
				t.Fatal(err)
			}
			m.Docker = dc

			ctx, cancel := context.WithCancel(context.Background())
			stopped := make(chan struct{})
			go func() { m.RunScheduler(ctx); close(stopped) }()
			defer func() { cancel(); <-stopped }()
			select {
			case <-inspected:
			case <-time.After(5 * time.Second):
				t.Fatal("the due backup was not tried")
			}
			waitSchedulerSleeps(t, m)
			if got := m.attempt(s.ID); !got.Equal(c.previous) {
				t.Errorf("attempt = %s, want %s", got, c.previous)
			}
			if m.Op(s.ID) != nil {
				t.Error("an operation was started")
			}
		})
	}
}

func TestSchedulerStartsNothingAfterItsContextEnded(t *testing.T) {
	m, s, _ := lockFixture(t)
	overdue(t, m, s, false)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	m.RunScheduler(ctx)
	if m.Op(s.ID) != nil {
		t.Error("a backup was started")
		waitOp(t, m, s.ID)
	}
}

func TestMoveLockKeepsSchedulerAndQuotaQuiet(t *testing.T) {
	old := quotaUnit
	quotaUnit = 1
	t.Cleanup(func() { quotaUnit = old })
	for _, phase := range []string{server.MoveMoving, server.MoveMoved} {
		t.Run(phase, func(t *testing.T) {
			m, s, d := lockFixture(t)
			s.Backup = &server.BackupPlan{Interval: "daily", Time: "04:00", Keep: 7}
			s.DiskGB = 1 // one byte: far over the limit
			if err := m.Store.Save(s, m.globals()); err != nil {
				t.Fatal(err)
			}
			m.started = time.Now().Add(-24 * time.Hour) // so the overdue run is due now
			if m.NextBackupFor(s).After(time.Now()) {
				t.Fatal("the fixture has no overdue backup")
			}
			lockMove(t, m, s.ID, phase)
			locked, err := m.Store.Get(s.ID)
			if err != nil {
				t.Fatal(err)
			}
			if next := m.NextBackupFor(locked); !next.IsZero() {
				t.Errorf("NextBackupFor = %s for a locked server", next)
			}
			before := tree(t, m.Store.Root())

			ctx, cancel := context.WithCancel(context.Background())
			stopped := make(chan struct{})
			go func() { m.RunScheduler(ctx); close(stopped) }()
			waitSchedulerSleeps(t, m)
			m.checkQuotas(ctx)
			m.scheduledBackup(ctx, s) // the list of due servers may be older than the lock
			cancel()
			<-stopped

			m.mu.Lock()
			_, tried := m.attempts[s.ID]
			m.mu.Unlock()
			if tried {
				t.Error("the skipped run counts as an attempt, so it would be missing after an unlock")
			}
			if m.Op(s.ID) != nil {
				t.Error("an operation was started")
				waitOp(t, m, s.ID)
			}
			if calls := d.list(); len(calls) > 0 {
				t.Errorf("Docker was used: %v", calls)
			}
			if after := tree(t, m.Store.Root()); !maps.Equal(before, after) {
				t.Error("files changed")
			}
		})
	}
}

func TestMoveLockShowsInView(t *testing.T) {
	for phase, want := range map[string]server.Status{server.MoveMoving: server.StatusMoving, server.MoveMoved: server.StatusMoved} {
		m, s, _ := lockFixture(t)
		lockMove(t, m, s.ID, phase)
		views, err := m.Views(context.Background(), true)
		if err != nil || len(views) != 1 {
			t.Fatalf("Views = %v, %v", views, err)
		}
		v := views[0]
		if v.Status != want || v.Status.Up() || v.Status.Live() || v.S.Move == nil || v.S.Move.ToName != "Node 2" {
			t.Errorf("%s: view = %+v, move = %+v", phase, v.Status, v.S.Move)
		}
		label, css := "Zieht um", "starting"
		if phase == server.MoveMoved {
			label, css = "Umgezogen", "stopped"
		}
		if want.Label() != label || want.CSS() != css || want.Busy() != (phase == server.MoveMoving) {
			t.Errorf("%s: label %q, CSS %q, busy %v", phase, want.Label(), want.CSS(), want.Busy())
		}
		// A transfer operation reports its own status.
		hold := make(chan struct{})
		if err := m.runLocked(s.ID, server.StatusStopping, func(*Op) error { <-hold; return nil }); err != nil {
			t.Fatal(err)
		}
		if got := m.View(context.Background(), v.S, false).Status; got != server.StatusStopping {
			t.Errorf("%s: status during an operation = %s", phase, got)
		}
		close(hold)
		waitOp(t, m, s.ID)
	}
}
