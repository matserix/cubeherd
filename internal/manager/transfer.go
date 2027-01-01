package manager

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"encoding/csv"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"cubeherd/internal/api"
	"cubeherd/internal/docker"
	"cubeherd/internal/host"
	"cubeherd/internal/server"
)

// Moving a server to another node: the steps that the source and the target carry out (see node.Transfer). The
// dashboard decides their order and passes the data from one to the other.
//
// Every step runs as the operation of its server, so two of them never overlap. Steps that must not stop halfway
// (lock, unlock, start, removing) go on when the caller gives up; asked again meanwhile, they answer ErrBusy.
//
// On the target servers/<id> has no definition until TransferCommit. The marker (server.MoveMarker) says which move
// it belongs to; a folder without the right marker is never changed.

// Files of a staged folder next to the marker.
const (
	moveImage = server.MoveMarker + "-image" // image of the server, needed before there is a definition
	moveRan   = server.MoveMarker + "-ran"   // exists before the container is started for the first time
)

// unlockNote holds the id of a move whose unlocking is not complete: the lock may be gone already, but the server may
// still have to be started. Without it a repeated TransferUnlock could not tell its own move from another one.
const unlockNote = ".cubeherd-unlocking"

// ErrHasRun is returned by TransferAbort, and only there, when the copy on the target has run or may have run. Its
// world may be newer than the original's.
var ErrHasRun = errors.New("Der Server lief auf dem Ziel schon, deshalb wird er dort nicht gelöscht")

// stopGrace is how long a server gets to stop. After a signal from Docker the image itself kills the server after
// STOP_DURATION (60 s).
const stopGrace = 5 * time.Minute

// Waiting times, short in tests.
var (
	writerWait = time.Minute      // for containers that still write to the data
	flushRetry = 3 * time.Second  // between attempts to reach a paused server
	exitWait   = 30 * time.Second // for a server whose RCON connection broke during "stop"
)

var moveID = regexp.MustCompile(`\A[a-f0-9]{16}\z`)

func checkID(id string) error {
	if id == "" || strings.ContainsAny(id, `/\.`) {
		return server.ErrNotFound
	}
	return nil
}

func checkIDs(id, move string) error {
	if !moveID.MatchString(move) {
		return errors.New("invalid move id")
	}
	return checkID(id)
}

// detached is for steps that go on when the caller gives up.
func detached(ctx context.Context, limit time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), limit)
}

// transferOp runs fn as the server's operation through start (run or runLocked) and waits until it has ended.
func (m *Manager) transferOp(start func(string, server.Status, func(*Op) error) error, id string, fn func(o *Op) error) error {
	own := make(chan *Op, 1)
	if err := start(id, server.StatusMoving, func(o *Op) error {
		own <- o
		return fn(o)
	}); err != nil {
		return err
	}
	o := <-own
	for {
		_, changed, done := o.Since(math.MaxInt)
		if done {
			return o.Err
		}
		<-changed
	}
}

func (o *Op) setStatus(st server.Status) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.Status = st
}

func exists(path string) (bool, error) {
	_, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

// hasStarted reports whether the container has ever run.
func hasStarted(c *docker.ContainerJSON) bool { return c != nil && !c.State.StartedAt.IsZero() }

// container inspects the server's container; nil means that there is none.
func (m *Manager) container(ctx context.Context, s *server.Server) (*docker.ContainerJSON, error) {
	c, err := m.Docker.Inspect(ctx, s.Container())
	if errors.Is(err, docker.ErrNotFound) {
		return nil, nil
	}
	return c, err
}

// owns reports whether c is the container that Cubeherd created for the server, not just one with its name.
func owns(s *server.Server, c *docker.ContainerJSON) bool {
	return c != nil && c.Config.Labels["cubeherd.id"] == s.ID
}

// ownContainer is container, but a foreign one counts as none.
func (m *Manager) ownContainer(ctx context.Context, s *server.Server) (*docker.ContainerJSON, error) {
	c, err := m.container(ctx, s)
	if !owns(s, c) {
		c = nil
	}
	return c, err
}

// removeStopped removes exactly the container c, which must not be running.
func (m *Manager) removeStopped(ctx context.Context, c *docker.ContainerJSON) error {
	err := m.Docker.Remove(ctx, c.ID, false)
	if errors.Is(err, docker.ErrNotFound) {
		return nil
	}
	return err
}

func isUp(c *docker.ContainerJSON) bool {
	return c != nil && (c.State.Running || c.State.Restarting)
}

// ---------------- Source ----------------

// TransferSource measures a server that is about to move.
func (m *Manager) TransferSource(ctx context.Context, id string) (api.TransferSource, error) {
	var out api.TransferSource
	if err := checkID(id); err != nil {
		return out, err
	}
	s, err := m.definition(id)
	if err != nil {
		return out, err
	}
	c, err := m.container(ctx, s)
	if err != nil {
		return out, err
	}
	out.Running = isUp(c)
	out.ExternalData = s.DataDir
	if s.DataVol != "" {
		out.ExternalData = s.DataVol
		out.Bytes, err = m.volumeSize(ctx, s)
	} else {
		out.Bytes, err = folderSize(ctx, m.Store.DataDir(s))
	}
	if err != nil {
		return api.TransferSource{}, err
	}
	names, err := m.backupFiles(id)
	if err != nil {
		return api.TransferSource{}, err
	}
	for _, n := range names {
		fi, err := os.Stat(filepath.Join(m.Store.Dir(id), n))
		if err != nil {
			return api.TransferSource{}, err
		}
		out.Bytes += fi.Size()
	}
	return out, nil
}

// folderSize adds up the files below dir. Unlike measure it fails when it cannot see all of them; files that
// disappear meanwhile (the server may be running) are fine.
func folderSize(ctx context.Context, dir string) (total int64, err error) {
	if dir, err = filepath.EvalSymlinks(dir); err != nil {
		return 0, err
	}
	err = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var fi fs.FileInfo
		if err == nil && !d.IsDir() {
			if fi, err = d.Info(); err == nil {
				total += fi.Size()
			}
		}
		if p != dir && errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	})
	return total, err
}

// volumeSize is folderSize for data in a Docker volume.
func (m *Manager) volumeSize(ctx context.Context, s *server.Server) (int64, error) {
	mount, err := m.moveMount(ctx, s, true)
	if err != nil {
		return 0, err
	}
	var sum lineSum
	// Several people may ask at once, so the name is unique.
	task := fmt.Sprintf("size-%d", time.Now().UnixNano())
	err = m.moveHelper(ctx, s, task, s.ImageRef(), mount, nil, &sum, "find", "/data", "-ignore_readdir_race", "-type", "f", "-printf", `%s\n`)
	return sum.total, err
}

// lineSum adds up the decimal numbers written to it, one per line.
type lineSum struct{ total, cur int64 }

func (l *lineSum) Write(p []byte) (int, error) {
	for i, c := range p {
		switch {
		case c == '\n':
			l.total, l.cur = l.total+l.cur, 0
		case c >= '0' && c <= '9':
			l.cur = l.cur*10 + int64(c-'0')
		default:
			return i, fmt.Errorf("unexpected output %q", c)
		}
	}
	return len(p), nil
}

// lockedBy returns the definition of a server that is locked by exactly this move, in the given phase ("" = any).
func (m *Manager) lockedBy(id, move, phase string) (*server.Server, error) {
	s, err := m.definition(id)
	if err != nil {
		return nil, err
	}
	if s.Move == nil {
		return nil, errors.New("the server is not locked by this move")
	}
	if s.Move.ID != move || phase != "" && s.Move.Phase != phase {
		return nil, ErrMoving
	}
	return s, nil
}

// TransferLock locks a server and stops it. On success nothing changes its data any more. When it fails after
// setting the lock, the lock stays until TransferUnlock.
func (m *Manager) TransferLock(ctx context.Context, id string, mv server.Move) (*server.Server, error) {
	if err := checkIDs(id, mv.ID); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err // from here on the server is stopped even if the caller gives up
	}
	// The slot comes first, before anything that may have to wait: a TransferUnlock that follows then gets ErrBusy
	// and cannot take the server for unlocked. runLocked, because the call may be a repetition; setMove refuses a
	// server that is locked otherwise.
	var s *server.Server
	err := m.transferOp(m.runLocked, id, func(o *Op) (err error) {
		ctx, cancel := detached(ctx, 2*stopGrace+15*time.Minute)
		defer cancel()
		if s, err = m.definition(id); err != nil {
			return err
		}
		c, err := m.container(ctx, s)
		if err != nil {
			return err
		}
		if c != nil && !owns(s, c) {
			return errors.New(m.t("Der Container %s stammt nicht von Cubeherd. Benenne ihn um oder entferne ihn und versuche es noch einmal.", s.Container()))
		}
		if err := m.checkEnded(id, mv.ID); err != nil {
			return err
		}
		if s.Move == nil {
			mv.Phase, mv.WasRunning = server.MoveMoving, isUp(c)
			if s, err = m.setMove(id, o, mv); err != nil {
				return err
			}
		} else if s, err = m.lockedBy(id, mv.ID, server.MoveMoving); err != nil {
			return err
		}
		// Neither Docker nor the end of the server may start the old copy again, for example after a reboot.
		if err := m.setRestart(ctx, c, "no"); err != nil {
			return err
		}
		return m.stopForMove(ctx, s, c, o)
	})
	if err != nil {
		return nil, err
	}
	return s, nil
}

// setRestart changes the restart policy of the container c, if there is one.
func (m *Manager) setRestart(ctx context.Context, c *docker.ContainerJSON, policy string) error {
	if c == nil || c.HostConfig.RestartPolicy.Name == policy {
		return nil
	}
	err := m.Docker.SetRestartPolicy(ctx, c.ID, policy)
	if errors.Is(err, docker.ErrNotFound) {
		return nil
	}
	return err
}

// stopForMove stops the server and makes sure that its world is on the disk. c is its container before.
func (m *Manager) stopForMove(ctx context.Context, s *server.Server, c *docker.ContainerJSON, o *Op) error {
	saved := false
	if isUp(c) {
		m.event(s.ID, "stop", "")
		o.add("[cubeherd] " + m.t("Server wird gestoppt, Welt wird gespeichert"))
		saved = m.flushWorld(ctx, s)
		// The server is asked first: a signal does not reach it in a hardened container, and players could go on
		// after the world was saved.
		var err error
		if c, err = m.stopByRCON(ctx, s, saved); err != nil {
			return err
		}
		if isUp(c) {
			if err := m.Docker.Stop(ctx, s.Container(), stopGrace); err != nil && !errors.Is(err, docker.ErrNotFound) {
				return err
			}
			if c, err = m.container(ctx, s); err != nil {
				return err
			}
		}
	}
	if isUp(c) {
		return errors.New(m.t("Der Container läuft nach dem Stoppen weiter"))
	}
	// A server that was killed exits with 137 (by Docker) or 255 (by the image, which gives it 60 s). It may have
	// lost what it had not written. This also holds for a repeated call, which finds the container stopped.
	if s.Move.WasRunning && !saved && (c == nil || c.State.ExitCode != 0) {
		return errors.New(m.t("Der Server hat sich nicht sauber beendet, und die Welt ließ sich vorher nicht speichern. Damit nichts verloren geht, wurde nichts kopiert. Stoppe den Server und versuche es dann noch einmal."))
	}
	return nil
}

// stopByRCON tells the server to stop, waits for it and returns its container. That the server did not stop is not an
// error. reachable means that RCON has just worked.
func (m *Manager) stopByRCON(ctx context.Context, s *server.Server, reachable bool) (*docker.ContainerJSON, error) {
	ectx, cancel := context.WithTimeout(ctx, 30*time.Second)
	_, code, err := m.Docker.Exec(ectx, s.Container(), "rcon-cli", "stop")
	cancel()
	wait := time.Duration(0)
	if err == nil && code == 0 {
		wait = stopGrace
	} else if reachable {
		wait = exitWait // the connection may have ended because the server did
	}
	for deadline := time.Now().Add(wait); ; sleepCtx(ctx, time.Second) {
		c, err := m.container(ctx, s)
		if err != nil || !isUp(c) || !time.Now().Before(deadline) {
			return c, err
		}
	}
}

// worldSaved matches the answer of "save-all flush" (1.13 and later, before).
var worldSaved = regexp.MustCompile(`(?i)saved the (game|world)`)

// flushWorld writes the world to disk and reports whether the server confirmed it.
func (m *Manager) flushWorld(ctx context.Context, s *server.Server) bool {
	tries := 1
	paused := m.paused(ctx, s)
	if paused {
		// itzg's autopause has suspended Java, which could then neither save nor stop. This wakes it up; where the
		// container may not send signals, the image wakes it itself within 5 s of an rcon-cli call.
		tries = 3
		_, _, _ = m.Docker.Exec(ctx, s.Container(), "pkill", "-CONT", "java")
	}
	for i := range tries {
		if i > 0 {
			sleepCtx(ctx, flushRetry)
		}
		// Not RCON, whose time limit is too short for a large world.
		ectx, cancel := context.WithTimeout(ctx, 3*time.Minute)
		out, code, err := m.Docker.Exec(ectx, s.Container(), "rcon-cli", "save-all flush")
		cancel()
		if err == nil && code == 0 && worldSaved.MatchString(server.CleanLine(out)) {
			if paused { // the image would not remove the marker of a server it did not wake itself
				_, _, _ = m.Docker.Exec(ctx, s.Container(), "rm", "-f", "/data/.paused")
			}
			return true
		}
	}
	return false
}

// TransferUnlock removes the lock, in any phase, and starts the server again if start is set. Otherwise a stopped
// server stays down, also after a reboot. A server that this move did not lock is left alone. The move is over then:
// TransferLock refuses it from now on.
func (m *Manager) TransferUnlock(ctx context.Context, id, move string, start bool) error {
	if err := checkIDs(id, move); err != nil {
		return err
	}
	locking := m.opStatus(id) == server.StatusMoving // asked first: it may be about to set the lock
	if _, err := m.definition(id); err != nil {
		return err
	}
	if err := m.endMove(id, move); err != nil {
		return err
	}
	s, err := m.definition(id) // again: from now on this move cannot set the lock any more
	if err != nil {
		return err
	}
	if s.Move == nil && !locking {
		if pending, err := m.unlocking(id, move); err != nil || !pending {
			return err // done, or never locked, e.g. because of a running backup
		}
	}
	err = m.transferOp(m.runLocked, id, func(o *Op) error {
		ctx, cancel := detached(ctx, 2*stopGrace+25*time.Minute)
		defer cancel()
		s, err := m.definition(id)
		if err != nil {
			return err
		}
		if s.Move == nil {
			if pending, err := m.unlocking(id, move); err != nil || !pending {
				return err
			}
		} else if s, err = m.lockedBy(id, move, ""); err != nil {
			return err
		}
		starting := start && !s.Suspended
		c, err := m.ownContainer(ctx, s)
		if err != nil {
			return err
		}
		if starting && s.Move != nil && isUp(c) {
			// A stop that was interrupted may still be under way in Docker and would take the server down after
			// its start.
			if err := m.stopForMove(ctx, s, c, o); err != nil {
				o.add("[cubeherd] " + m.t("Warnung: %s", err.Error()))
			}
			if c, err = m.ownContainer(ctx, s); err != nil {
				return err
			}
		}
		// The container still has the restart policy "no". It is dealt with before the lock goes, so that a failure
		// can be repeated.
		if isUp(c) {
			err = m.setRestart(ctx, c, s.RestartPolicy())
		} else if c != nil {
			// The next start creates it again. With its old policy Docker would start it after a reboot, because
			// a server that ended by itself does not count as stopped by hand.
			err = m.removeStopped(ctx, c)
		}
		if err != nil {
			return err
		}
		if s.Move != nil {
			if err := os.WriteFile(m.stagePath(id, unlockNote), []byte(move), 0o600); err != nil {
				return err
			}
			if s, err = m.Store.Update(id, m.globals(), func(d *server.Server) { d.Move = nil }); err != nil {
				return err
			}
		}
		if starting {
			m.event(id, "start", "")
			o.setStatus(server.StatusStarting)
			if err := m.compose(ctx, s, o, "up", "-d"); err != nil {
				return err
			}
		}
		return os.Remove(m.stagePath(id, unlockNote))
	})
	if !errors.Is(err, ErrBusy) { // an overdue backup would find the server busy too and be skipped
		m.WakeScheduler()
	}
	return err
}

// unlocking reports whether this move has begun to unlock the server and not finished it.
func (m *Manager) unlocking(id, move string) (bool, error) {
	b, err := os.ReadFile(m.stagePath(id, unlockNote))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return err == nil && string(b) == move, err
}

// TransferMoved marks the source as the old copy.
func (m *Manager) TransferMoved(ctx context.Context, id, move string) error {
	if err := checkIDs(id, move); err != nil {
		return err
	}
	return m.transferOp(m.runLocked, id, func(*Op) error {
		if _, err := m.lockedBy(id, move, ""); err != nil {
			return err
		}
		_, err := m.Store.Update(id, m.globals(), func(d *server.Server) { d.Move.Phase = server.MoveMoved })
		return err
	})
}

// TransferExport writes one part of a locked server to w.
func (m *Manager) TransferExport(ctx context.Context, id, move, part string, w io.Writer) error {
	if err := checkIDs(id, move); err != nil {
		return err
	}
	return m.transferOp(m.runLocked, id, func(*Op) error {
		s, err := m.lockedBy(id, move, server.MoveMoving)
		if err != nil {
			return err
		}
		if part != api.PartData {
			return m.sendPart(ctx, s, "export", s.ImageRef(), part, w)
		}
		before, err := m.container(ctx, s)
		if err != nil {
			return err
		}
		if err := m.waitForWriters(ctx, s); err != nil {
			return err
		}
		if err := m.sendPart(ctx, s, "export", s.ImageRef(), part, w); err != nil {
			return err
		}
		// Whoever began to write meanwhile is noticed here; the server itself also if it is down again.
		if name, err := m.writer(ctx, s); err != nil {
			return err
		} else if name != "" {
			return m.writerError(name)
		}
		after, err := m.container(ctx, s)
		if err != nil {
			return err
		}
		if hasStarted(after) && (before == nil || !after.State.StartedAt.Equal(before.State.StartedAt)) {
			return errors.New(m.t("Der Container %s wurde während des Kopierens gestartet", s.Container()))
		}
		return nil
	})
}

// waitForWriters returns once no container can write to the server's data. A write that was cancelled leaves its
// container behind for a moment; one that stays is not ours to stop.
func (m *Manager) waitForWriters(ctx context.Context, s *server.Server) error {
	for deadline := time.Now().Add(writerWait); ; sleepCtx(ctx, time.Second) {
		name, err := m.writer(ctx, s)
		if err != nil || name == "" {
			return err
		}
		if !time.Now().Before(deadline) {
			return m.writerError(name)
		}
	}
}

func (m *Manager) writerError(name string) error {
	return errors.New(m.t("Der Container %s kann noch in die Daten dieses Servers schreiben. Stoppe ihn und versuche es noch einmal.", name))
}

// writer names a running container that can write to the server's data; "" means there is none.
func (m *Manager) writer(ctx context.Context, s *server.Server) (string, error) {
	dir := m.Store.DataDir(s)
	if dir != "" {
		var err error
		if dir, err = filepath.EvalSymlinks(dir); err != nil {
			return "", err
		}
	}
	list, err := m.Docker.List(ctx, false, nil)
	if err != nil {
		return "", err
	}
	for _, c := range list {
		if c.Name() == s.Container() {
			return c.Name(), nil
		}
		for _, mt := range c.Mounts {
			if mt.RW && (s.DataVol != "" && mt.Name == s.DataVol || dir != "" && within(dir, mt.Source)) {
				return c.Name(), nil
			}
		}
	}
	return "", nil
}

// within reports whether the source of a bind mount is dir or a folder inside.
func within(dir, source string) bool {
	if source == "" {
		return false
	}
	source = strings.TrimPrefix(source, "/host_mnt") // Docker Desktop
	if p, err := filepath.EvalSymlinks(source); err == nil {
		source = p
	}
	return source == dir || strings.HasPrefix(source, dir+string(filepath.Separator))
}

// TransferDelete removes the old copy. Backups in the external storage and external data stay.
func (m *Manager) TransferDelete(ctx context.Context, id, move string) error {
	if err := checkIDs(id, move); err != nil {
		return err
	}
	if entries, err := os.ReadDir(m.Store.Dir(id)); errors.Is(err, fs.ErrNotExist) {
		return nil // deleted before
	} else if err == nil && len(entries) == 0 {
		return os.Remove(m.Store.Dir(id)) // almost
	}
	if _, err := m.lockedBy(id, move, server.MoveMoved); err != nil {
		return err
	}
	return m.transferOp(m.runLocked, id, func(o *Op) error {
		ctx, cancel := detached(ctx, 30*time.Minute)
		defer cancel()
		s, err := m.lockedBy(id, move, server.MoveMoved)
		if err != nil {
			return err
		}
		if err := m.removeHelper(helperName(s, "export")); err != nil {
			return err
		}
		if c, err := m.container(ctx, s); err != nil {
			return err
		} else if c == nil || owns(s, c) {
			if err := m.removeContainer(ctx, s, o); err != nil {
				return err
			}
		}
		return m.removeFolder(ctx, id, s, s.ImageRef(), o)
	})
}

// ---------------- Target ----------------

// TransferCheck reports what speaks against taking a server.
func (m *Manager) TransferCheck(ctx context.Context, c api.TransferCheck) (api.TransferReport, error) {
	var r api.TransferReport
	s := c.Server
	if s == nil || c.Bytes < 0 {
		return r, errors.New("invalid request")
	}
	if err := checkID(s.ID); err != nil {
		return r, err
	}
	fail := func(err error) (api.TransferReport, error) { return api.TransferReport{}, err }
	bad := func(msg string) { r.Errors = append(r.Errors, msg) }

	if _, err := os.Lstat(m.Store.Dir(s.ID)); err == nil {
		bad(m.t("Auf dem Ziel gibt es schon den Ordner %s", m.Store.Dir(s.ID)))
	} else if !errors.Is(err, fs.ErrNotExist) {
		return fail(err)
	}
	if ct, err := m.container(ctx, s); err != nil {
		return fail(err)
	} else if ct != nil {
		bad(m.t("Auf dem Ziel gibt es schon den Container %s", s.Container()))
	}
	if msg, err := m.portConflict(ctx, s); err != nil {
		return fail(err)
	} else if msg != "" {
		bad(msg)
	}
	if s.BindIP != "" && !slices.Contains(c.BindIPs, s.BindIP) {
		bad(m.t("Die Adresse %s ist auf dem Ziel nicht freigegeben", s.BindIP))
	}

	info, err := m.Docker.Info(ctx)
	if err != nil {
		return fail(err)
	}
	stats := m.HostStats(ctx)
	if info.NCPU <= 0 || info.MemTotal == 0 || stats.MemTotal == 0 {
		return fail(errors.New("the size of the host is unknown"))
	}
	if s.CPUs > float64(info.NCPU) {
		bad(m.t("Das CPU-Limit von %g liegt über den %d Kernen des Ziels", s.CPUs, info.NCPU))
	}
	need := uint64(max(s.MemoryGB, 0)) << 30
	if need > info.MemTotal {
		bad(m.t("Der Server braucht %d GB Arbeitsspeicher, das Ziel hat insgesamt nur %s", s.MemoryGB, byteSize(int64(info.MemTotal))))
	} else if stats.Source == "host" { // elsewhere the used memory is unknown
		if free := stats.MemTotal - min(stats.MemUsed, stats.MemTotal); need > free {
			r.Warnings = append(r.Warnings, m.t("Der Server braucht %d GB Arbeitsspeicher, auf dem Ziel sind gerade nur %s frei", s.MemoryGB, byteSize(int64(free))))
		}
	}
	free, err := host.Free(filepath.Join(m.Store.Root(), "servers"))
	if err != nil {
		return fail(err)
	}
	if want := int64(float64(c.Bytes)*1.05) + 1<<30; free < want {
		bad(m.t("Zu wenig Speicherplatz auf dem Ziel: %s nötig, %s frei", byteSize(want), byteSize(free)))
	}
	return r, nil
}

// portConflict names what already uses the server's port on this host; "" means it is free.
func (m *Manager) portConflict(ctx context.Context, s *server.Server) (string, error) {
	if s.Port < 1 || s.Port > 65535 {
		return m.t("Bitte einen gültigen Port angeben."), nil
	}
	list, err := m.Store.ListStrict() // a definition that cannot be read may hold the port
	if err != nil {
		return "", err
	}
	for _, o := range list {
		if o.ID != s.ID && o.Port == s.Port {
			return m.t("Port %d nutzt schon ein anderer Server.", s.Port), nil
		}
	}
	running, err := m.Docker.List(ctx, false, nil)
	if err != nil {
		return "", err
	}
	all := func(ip string) bool { return ip == "" || ip == "0.0.0.0" || ip == "::" }
	for _, c := range running {
		for _, p := range c.Ports {
			if c.Name() != s.Container() && p.PublicPort == s.Port && p.Type == "tcp" && (all(p.IP) || all(s.BindIP) || p.IP == s.BindIP) {
				return m.t("Port %d belegt auf dem Ziel schon der Container %s", s.Port, c.Name()), nil
			}
		}
	}
	return "", nil
}

func (m *Manager) stagePath(id, name string) string { return filepath.Join(m.Store.Dir(id), name) }

// stagedBy reports whether servers/<id> was staged by this move.
func (m *Manager) stagedBy(id, move string) (bool, error) {
	b, err := os.ReadFile(m.stagePath(id, server.MoveMarker))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return err == nil && string(b) == move, err
}

func (m *Manager) hasDefinition(id string) (bool, error) {
	return exists(m.stagePath(id, "cubeherd.json"))
}

// staged makes sure that servers/<id> was staged by this move and has a definition, or none yet.
func (m *Manager) staged(id, move string, definition bool) error {
	if ok, err := m.stagedBy(id, move); err != nil {
		return err
	} else if !ok {
		return errors.New(m.t("Der Ordner %s gehört nicht zu diesem Umzug", m.Store.Dir(id)))
	}
	if has, err := m.hasDefinition(id); err != nil {
		return err
	} else if has != definition {
		return errors.New("this step of the move does not fit the state of the server")
	}
	return nil
}

// TransferPrepare reserves the folder of a server and pulls its image, while the server still runs on the source.
func (m *Manager) TransferPrepare(ctx context.Context, s *server.Server, move string) error {
	if err := checkIDs(s.ID, move); err != nil {
		return err
	}
	return m.transferOp(m.runLocked, s.ID, func(o *Op) error {
		ctx, cancel := context.WithTimeout(ctx, time.Hour)
		defer cancel()
		if err := m.stage(ctx, s, move); err != nil {
			return err
		}
		image := s.ImageRef()
		o.add("[cubeherd] docker pull " + image)
		cmd := exec.CommandContext(ctx, "docker", "pull", "--quiet", image)
		cmd.WaitDelay = time.Minute
		var stderr headBuffer
		cmd.Stderr = &stderr
		err := cmd.Run()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			if _, ierr := m.Docker.ImageEnv(ctx, image); ierr != nil {
				return errors.New(firstLine(stderr.String(), err))
			}
			o.add("[cubeherd] " + m.t("Warnung: %s", firstLine(stderr.String(), err))) // the local image will do
		}
		return nil
	})
}

func (m *Manager) stage(ctx context.Context, s *server.Server, move string) error {
	taken := errors.New(m.t("Auf dem Ziel gibt es schon den Ordner %s", m.Store.Dir(s.ID)))
	if ours, err := m.stagedBy(s.ID, move); err != nil {
		return err
	} else if ours {
		if has, err := m.hasDefinition(s.ID); err != nil {
			return err
		} else if has {
			return taken
		}
		return os.WriteFile(m.stagePath(s.ID, moveImage), []byte(s.ImageRef()), 0o600)
	}
	// From here on a container of this name can only come from this move.
	if c, err := m.container(ctx, s); err != nil {
		return err
	} else if c != nil {
		return errors.New(m.t("Auf dem Ziel gibt es schon den Container %s", s.Container()))
	}
	err := m.Store.Stage(s.ID, map[string]string{server.MoveMarker: move, moveImage: s.ImageRef()})
	if errors.Is(err, fs.ErrExist) {
		return taken
	}
	return err
}

// TransferImport replaces one part of a staged server with the stream of TransferExport.
func (m *Manager) TransferImport(ctx context.Context, id, move, part string, r io.Reader) error {
	if err := checkIDs(id, move); err != nil {
		return err
	}
	return m.transferOp(m.runLocked, id, func(*Op) error {
		if err := m.staged(id, move, false); err != nil {
			return err
		}
		switch part {
		case api.PartBackups:
			return m.readBackups(ctx, id, r)
		case api.PartData:
			image, err := os.ReadFile(m.stagePath(id, moveImage))
			if err != nil {
				return err
			}
			s := &server.Server{ID: id}
			mount, err := m.moveMount(ctx, s, false)
			if err != nil {
				return err
			}
			return m.moveHelper(ctx, s, "import", string(image), mount, r, io.Discard, "sh", "-c", importScript)
		}
		return errUnknownPart
	})
}

// TransferDigest hashes what TransferExport would write for the staged server.
func (m *Manager) TransferDigest(ctx context.Context, id, move, part string) (string, error) {
	if err := checkIDs(id, move); err != nil {
		return "", err
	}
	sum := sha256.New()
	err := m.transferOp(m.runLocked, id, func(*Op) error {
		if err := m.staged(id, move, false); err != nil {
			return err
		}
		image, err := os.ReadFile(m.stagePath(id, moveImage))
		if err != nil {
			return err
		}
		s := &server.Server{ID: id}
		// An import whose agent was restarted may still be running.
		if err := m.removeHelper(helperName(s, "import")); part == api.PartData && err != nil {
			return errors.Join(errHelperRuns, err)
		}
		return m.sendPart(ctx, s, "digest", string(image), part, sum)
	})
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(sum.Sum(nil)), nil
}

// TransferCommit stores the definition of a staged server. From then on the node knows the server.
func (m *Manager) TransferCommit(ctx context.Context, s *server.Server, move string) error {
	if err := checkIDs(s.ID, move); err != nil {
		return err
	}
	return m.transferOp(m.runLocked, s.ID, func(*Op) error {
		if has, err := m.hasDefinition(s.ID); err != nil {
			return err
		} else if has {
			// Repeated: only the compose file may be missing.
			if err := m.staged(s.ID, move, true); err != nil {
				return err
			}
			_, err := m.Store.Update(s.ID, m.globals(), func(*server.Server) {})
			return err
		}
		if err := m.staged(s.ID, move, false); err != nil {
			return err
		}
		if msg, err := m.portConflict(ctx, s); err != nil {
			return err
		} else if msg != "" {
			return errors.New(msg)
		}
		d := *s
		d.DataDir, d.DataVol, d.Move = "", "", nil // they describe the source
		return m.Store.SaveStaged(&d, move, m.globals())
	})
}

// TransferStart starts a committed server. ran is only false if the container certainly has never run.
func (m *Manager) TransferStart(ctx context.Context, id, move string) (ran bool, err error) {
	if err := checkIDs(id, move); err != nil {
		return true, err
	}
	ran = true
	err = m.transferOp(m.runLocked, id, func(o *Op) error {
		ctx, cancel := detached(ctx, 15*time.Minute)
		defer cancel()
		if err := m.staged(id, move, true); err != nil {
			return err
		}
		s, err := m.definition(id)
		if err != nil {
			return err
		}
		note := m.stagePath(id, moveRan)
		noted, err := exists(note)
		if err != nil {
			return err
		}
		c, err := m.ownContainer(ctx, s)
		if err != nil {
			return err
		}
		if hasStarted(c) {
			return os.WriteFile(note, nil, 0o600)
		}
		if s.Suspended {
			ran = noted
			return m.mayStart(s)
		}
		// Noted before: after a crash it counts as run, and the way back is closed.
		if err := os.WriteFile(note, nil, 0o600); err != nil {
			ran = noted
			return err
		}
		m.event(id, "start", "")
		o.setStatus(server.StatusStarting)
		uerr := m.compose(ctx, s, o, "up", "-d")
		ictx, icancel := context.WithTimeout(context.Background(), 30*time.Second) // ctx may have run out
		defer icancel()
		if c, err = m.ownContainer(ictx, s); err != nil {
			return errors.Join(uerr, err)
		}
		if hasStarted(c) {
			return uerr
		}
		if uerr == nil {
			uerr = errors.New("the container was not started")
		}
		// If the command was cut off, Docker may still be about to start the container.
		if !noted && ctx.Err() == nil {
			if err := os.Remove(note); err != nil {
				return errors.Join(uerr, err)
			}
			ran = false
		}
		return uerr
	})
	return ran, err
}

// TransferFinish makes a committed server an ordinary one.
func (m *Manager) TransferFinish(ctx context.Context, id, move string) error {
	if err := checkIDs(id, move); err != nil {
		return err
	}
	err := m.transferOp(m.runLocked, id, func(*Op) error {
		if _, err := os.Lstat(m.stagePath(id, server.MoveMarker)); errors.Is(err, fs.ErrNotExist) {
			if _, err := m.Store.Get(id); err != nil {
				return err
			}
			return m.dropStageNotes(id) // finished before, perhaps not completely
		}
		if err := m.staged(id, move, true); err != nil {
			return err
		}
		// The marker first: as long as it is there, the note about the first start protects the server.
		if err := os.Remove(m.stagePath(id, server.MoveMarker)); err != nil {
			return err
		}
		return m.dropStageNotes(id)
	})
	if !errors.Is(err, ErrBusy) {
		m.WakeScheduler()
	}
	return err
}

func (m *Manager) dropStageNotes(id string) error {
	for _, n := range []string{moveImage, moveRan} {
		if err := os.Remove(m.stagePath(id, n)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}

// TransferAbort removes a staged server unless it has run (ErrHasRun).
func (m *Manager) TransferAbort(ctx context.Context, id, move string) error {
	if err := checkIDs(id, move); err != nil {
		return err
	}
	return m.transferOp(m.runLocked, id, func(o *Op) error {
		ctx, cancel := detached(ctx, 30*time.Minute)
		defer cancel()
		if ok, err := m.stagedBy(id, move); err != nil || !ok {
			return err // a folder of somebody else, or none
		}
		s := &server.Server{ID: id}
		if noted, err := exists(m.stagePath(id, moveRan)); err != nil {
			return err
		} else if noted {
			return ErrHasRun
		}
		c, err := m.ownContainer(ctx, s)
		if err != nil {
			return err
		}
		if hasStarted(c) {
			return ErrHasRun
		}
		for _, task := range []string{"import", "digest"} {
			if err := m.removeHelper(helperName(s, task)); err != nil {
				return errors.Join(errHelperRuns, err)
			}
		}
		if c != nil {
			// Not forced, so a container that was started a moment ago survives.
			if err := m.removeStopped(ctx, c); err != nil {
				if c, ierr := m.ownContainer(ctx, s); ierr == nil && hasStarted(c) {
					return ErrHasRun
				}
				return err
			}
		}
		// The network of our compose file. One that stays is harmless and must not keep the original locked.
		network := s.Project() + "_default"
		if err := m.Docker.RemoveNetwork(ctx, network); err != nil && !errors.Is(err, docker.ErrNotFound) {
			o.add("[cubeherd] " + m.t("Warnung: %s", err.Error()))
			log.Printf("%s: network %s not removed: %v", id, network, err)
		}
		// Before the data: half of it must not look like a server.
		if err := os.Remove(m.stagePath(id, "cubeherd.json")); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		image, _ := os.ReadFile(m.stagePath(id, moveImage)) // only needed for files of the container user
		return m.removeFolder(ctx, id, s, string(image), o)
	})
}

// ---------------- Data ----------------

var errUnknownPart = errors.New("unknown part")

// sendPart writes a part of servers/<id> to w. Export and digest share it: the same files give the same stream.
func (m *Manager) sendPart(ctx context.Context, s *server.Server, task, image, part string, w io.Writer) error {
	switch part {
	case api.PartBackups:
		return m.writeBackups(ctx, s.ID, w)
	case api.PartData:
		mount, err := m.moveMount(ctx, s, true)
		if err != nil {
			return err
		}
		return m.moveHelper(ctx, s, task, image, mount, nil, w, "tar", "--format=gnu", "--sort=name", "--numeric-owner", "--anchored",
			"--exclude=./.paused", "-C", "/data", "-cf", "-", ".")
	}
	return errUnknownPart
}

// importScript first removes what an earlier attempt left.
const importScript = `find /data -mindepth 1 -delete && tar -xpf - -C /data --numeric-owner --same-owner && sync`

// moveMount is the --mount option for /data. Unlike -v it does not create a missing folder. A missing volume would
// be created, so it is looked up: an empty world must never pass for the server's.
func (m *Manager) moveMount(ctx context.Context, s *server.Server, readOnly bool) (string, error) {
	fields := []string{"type=bind", "source=" + m.Store.DataDir(s), "target=/data"}
	if s.DataVol != "" {
		if err := m.Docker.Volume(ctx, s.DataVol); errors.Is(err, docker.ErrNotFound) {
			return "", errors.New(m.t("Das Docker-Volume %s gibt es nicht", s.DataVol))
		} else if err != nil {
			return "", err
		}
		fields[0], fields[1] = "type=volume", "source="+s.DataVol
	}
	if readOnly {
		fields = append(fields, "readonly")
	}
	var b strings.Builder
	cw := csv.NewWriter(&b)
	if err := cw.Write(fields); err != nil {
		return "", err
	}
	cw.Flush()
	return strings.TrimSuffix(b.String(), "\n"), cw.Error()
}

// moveHelper runs a command in a one-off container that sees nothing but the data. Its output is not logged:
// Docker would keep a second copy of the world. It ends with ctx, and any exit code but 0 is an error.
func (m *Manager) moveHelper(ctx context.Context, s *server.Server, task, image, mount string, in io.Reader, out io.Writer, command ...string) error {
	name := helperName(s, task)
	return m.runHelper(name, func() error {
		cctx, cancel := context.WithCancel(ctx)
		defer cancel()
		args := []string{"run", "--rm", "--label", helperLabel, "--name", name, "--network", "none", "--log-driver", "none", "--no-healthcheck",
			"-e", "LC_ALL=C", "--mount", mount, "--entrypoint", command[0]}
		if in != nil {
			args = append(args, "-i")
		}
		cmd := exec.CommandContext(cctx, "docker", append(append(args, image), command[1:]...)...)
		cmd.WaitDelay = time.Minute // for a reader or writer that hangs
		var stderr headBuffer
		w := &stopWriter{w: out, stop: cancel}
		cmd.Stdin, cmd.Stdout, cmd.Stderr = in, w, &stderr
		err := cmd.Run()
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if cctx.Err() != nil { // out failed
			return w.err
		}
		return fmt.Errorf(m.t("Kopieren fehlgeschlagen: %s"), strings.TrimSpace(stderr.first(3)+"\n"+err.Error()))
	})
}

// stopWriter calls stop when w fails, so the command does not go on for nothing.
type stopWriter struct {
	w    io.Writer
	stop context.CancelFunc
	err  error
}

func (s *stopWriter) Write(p []byte) (int, error) {
	n, err := s.w.Write(p)
	if err != nil {
		s.err = err
		s.stop()
	}
	return n, err
}

// headBuffer keeps the first 4 KB. tar may print a line for every file.
type headBuffer struct{ b []byte }

func (h *headBuffer) Write(p []byte) (int, error) {
	h.b = append(h.b, p[:min(len(p), 4096-len(h.b))]...)
	return len(p), nil
}

func (h *headBuffer) String() string { return string(h.b) }

// first returns the first n lines. After a full disk, for example, tar complains about every file that follows.
func (h *headBuffer) first(n int) string {
	lines := strings.Split(strings.TrimSpace(h.String()), "\n")
	if len(lines) > n {
		lines = append(lines[:n:n], "…")
	}
	return strings.Join(lines, "\n")
}

var backupIndex = []string{"backup-health.json", "backup-meta.json"}

// backupFiles lists the files of the backups part relative to servers/<id>, sorted.
func (m *Manager) backupFiles(id string) ([]string, error) {
	var out []string
	for _, n := range backupIndex {
		if _, err := os.Lstat(m.stagePath(id, n)); err == nil {
			out = append(out, n)
		} else if !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
	}
	entries, err := os.ReadDir(m.stagePath(id, "backups")) // sorted
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	for _, e := range entries {
		if backupName.MatchString(e.Name()) {
			out = append(out, "backups/"+e.Name())
		}
	}
	return out, nil
}

func (m *Manager) writeBackups(ctx context.Context, id string, w io.Writer) error {
	names, err := m.backupFiles(id)
	if err != nil {
		return err
	}
	tw := tar.NewWriter(w)
	for _, n := range names {
		if err := addBackup(ctx, tw, n, m.stagePath(id, n)); err != nil {
			return err
		}
	}
	return tw.Close()
}

func addBackup(ctx context.Context, tw *tar.Writer, name, path string) error {
	// An archive may be a link to another disk; its content is copied.
	fi, err := os.Stat(path)
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("%s: %w", name, errNotRegular)
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := tw.WriteHeader(&tar.Header{Format: tar.FormatGNU, Typeflag: tar.TypeReg, Name: name, Mode: 0o644, Size: fi.Size(),
		ModTime: fi.ModTime().Truncate(time.Second)}); err != nil {
		return err
	}
	_, err = io.Copy(tw, ctxReader{ctx, f}) // a file of another size fails here or at the next header
	return err
}

// readBackups replaces the backups of a staged server. Only names that writeBackups produces are accepted.
func (m *Manager) readBackups(ctx context.Context, id string, r io.Reader) error {
	for _, n := range append([]string{"backups"}, backupIndex...) {
		if err := os.RemoveAll(m.stagePath(id, n)); err != nil {
			return err
		}
	}
	if err := os.Mkdir(m.stagePath(id, "backups"), 0o755); err != nil {
		return err
	}
	r = ctxReader{ctx, r}
	tr := tar.NewReader(r)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			_, err = io.Copy(io.Discard, r) // up to the end, so the sender does not see a broken connection
			return err
		}
		if err != nil {
			return err
		}
		archive, ok := strings.CutPrefix(h.Name, "backups/")
		if h.Typeflag != tar.TypeReg || !slices.Contains(backupIndex, h.Name) && !(ok && backupName.MatchString(archive)) {
			return fmt.Errorf("unexpected entry %q in the backups", h.Name)
		}
		if err := extractBackup(tr, m.stagePath(id, h.Name), h.ModTime); err != nil {
			return err
		}
	}
}

func extractBackup(r io.Reader, path string, mod time.Time) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	if _, err = io.Copy(f, r); err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	return os.Chtimes(path, mod, mod)
}

// ctxReader fails once ctx has ended.
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}
