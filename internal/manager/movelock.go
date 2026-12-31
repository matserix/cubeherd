package manager

import (
	"errors"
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
// To set the lock without racing any of them, hold m.mu while making sure that no foreign operation is running
// (or while owning the slot through runLocked) and that m.writing(id) is false, and store the lock with
// m.Store.Update before releasing it. Do not set the lock first and check afterwards: that would break an upload
// that is about to store its result. After removing the lock call WakeScheduler, because the scheduler skips
// locked servers and may sleep for a day.
//
// Lock order: m.mu before the Store's own lock. The Store never calls back into the Manager.

// ErrMoving is returned for a server that is locked by a move (translated where it is shown).
var ErrMoving = server.ErrMoving

// checkMove refuses changes to a locked server. It reads the stored definition: what a caller passes along may be
// older than the lock. A definition that cannot be read counts as locked; a server that is not stored yet does not.
func (m *Manager) checkMove(id string) error {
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
