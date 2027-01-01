package manager

import (
	"errors"
	"io/fs"
	"os"
	"slices"
	"strings"
	"sync"

	"cubeherd/internal/server"
)

// The move lock. While a server moves to another node, and on the old copy afterwards, its stored definition carries
// server.Move. Nothing may then change the server here: the copy would lose data, or two copies would run. It is
// enforced in three places:
//   - Store.Save refuses to replace a locked definition, so a copy loaded earlier cannot remove the lock.
//   - run refuses to start an operation, looking at the lock in the same step as it claims the operation slot.
//   - beginWrite does the same for writes that are not operations and counts them while they run.
//
// On the target a folder that carries the marker of a move (server.MoveMarker) is locked in the same way until the
// move is finished: only its own steps, which use runLocked, may touch the server.
//
// setMove sets the lock without racing any of them. Do not set it in another way: setting it first and checking
// afterwards would break an upload that is about to store its result. After removing the lock call WakeScheduler,
// because the scheduler skips locked servers and may sleep for a day.
//
// Lock order: m.mu before the Store's own lock. The Store never calls back into the Manager.

// ErrMoving is returned for a server that is locked by a move (translated where it is shown).
var ErrMoving = server.ErrMoving

// checkMove refuses changes to a locked server. It reads the stored definition: what a caller passes along may be
// older than the lock. A definition that cannot be read counts as locked; a server that is not stored yet does not.
func (m *Manager) checkMove(id string) error {
	if checkID(id) != nil {
		return nil // such a server cannot be stored
	}
	if _, err := os.Lstat(m.stagePath(id, server.MoveMarker)); err == nil {
		return ErrMoving
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	s, err := m.Store.Get(id)
	switch {
	case errors.Is(err, server.ErrNotFound):
		return nil
	case err != nil:
		return err
	case s.Move != nil:
		return ErrMoving
	}
	return nil
}

// beginWrite announces a write to the server's folder that is not an operation. It fails with ErrMoving while the
// server is locked. done must be called once everything is stored, including the definition; until then the lock
// must not be set (see above).
func (m *Manager) beginWrite(id string) (done func(), err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.checkMove(id); err != nil {
		return nil, err
	}
	if m.writes == nil {
		m.writes = map[string]int{}
	}
	m.writes[id]++
	return sync.OnceFunc(func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		if m.writes[id]--; m.writes[id] == 0 {
			delete(m.writes, id)
		}
	}), nil
}

// writing reports whether a write started with beginWrite is still running. The caller holds m.mu and keeps it
// until the lock is stored; otherwise the answer may be outdated.
func (m *Manager) writing(id string) bool { return m.writes[id] > 0 }

// setMove locks the server for mv. It holds m.mu while it makes sure that no write and no operation except own, the
// caller's (nil if it has none), is running, and until the lock is stored.
func (m *Manager) setMove(id string, own *Op, mv server.Move) (*server.Server, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.checkMove(id); err != nil {
		return nil, err
	}
	if err := m.checkEnded(id, mv.ID); err != nil {
		return nil, err
	}
	if o := m.ops[id]; m.writing(id) || o != nil && o != own && o.running() {
		return nil, ErrBusy
	}
	if err := os.Remove(m.stagePath(id, unlockNote)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err // of an earlier move
	}
	return m.Store.Update(id, m.globals(), func(d *server.Server) { d.Move = &mv })
}

// endedMoves is a file in servers/<id> with the ids of the last moves that TransferUnlock has ended, one per line. A
// lock request that was held up in the network may arrive after that, and nobody would remove its lock. The file
// belongs to this copy of the server: it is neither copied nor part of a backup.
const endedMoves = ".cubeherd-ended-moves"

func (m *Manager) ended(id string) ([]string, error) {
	b, err := os.ReadFile(m.stagePath(id, endedMoves))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	return strings.Fields(string(b)), err
}

// checkEnded refuses a move that was ended here.
func (m *Manager) checkEnded(id, move string) error {
	list, err := m.ended(id)
	if err == nil && slices.Contains(list, move) {
		err = errors.New(m.t("Dieser Umzug wurde schon beendet"))
	}
	return err
}

// endMove notes that a move is over. It holds m.mu, so setMove either comes before it, and its lock is visible
// afterwards, or it refuses the move.
func (m *Manager) endMove(id, move string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	list, err := m.ended(id)
	if err != nil || slices.Contains(list, move) {
		return err
	}
	list = append(list, move)
	list = list[max(0, len(list)-20):]
	path := m.stagePath(id, endedMoves)
	if err := os.WriteFile(path+".tmp", []byte(strings.Join(list, "\n")+"\n"), 0o600); err != nil {
		return err
	}
	return os.Rename(path+".tmp", path)
}
