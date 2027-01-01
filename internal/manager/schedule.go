package manager

import (
	"context"
	"errors"
	"log"
	"strconv"
	"strings"
	"time"

	"cubeherd/internal/server"
)

// catchUpDelay delays backups that were missed (e.g. while Cubeherd was down) after a restart.
const catchUpDelay = 2 * time.Minute

// NextBackup returns the next scheduled run after last (zero if the plan is off).
// An overdue run is returned as it is (in the past); catchUp delays those after a start.
func NextBackup(p server.BackupPlan, last, now time.Time) time.Time {
	step := map[string]time.Duration{"6h": 6 * time.Hour, "daily": 24 * time.Hour, "weekly": 24 * time.Hour}[p.Interval]
	if step == 0 {
		return time.Time{}
	}
	h, mi := parseClock(p.Time)
	from := last
	if from.IsZero() {
		from = now
	}
	// Walk occurrences from a week before "from" until the first one after it.
	y, mo, d := from.AddDate(0, 0, -7).Date()
	t := time.Date(y, mo, d, h, mi, 0, 0, from.Location())
	for !t.After(from) || (p.Interval == "weekly" && t.Weekday() != time.Monday) {
		t = t.Add(step)
	}
	return t
}

// catchUp moves runs that were missed while Cubeherd was down to shortly after its start, so a restart
// does not begin backing everything up at once. A fixed anchor (not "now") is essential: otherwise an
// overdue run would be pushed back each time the scheduler looks at it and never become due.
func catchUp(t, started time.Time) time.Time {
	if min := started.Add(catchUpDelay); !t.IsZero() && t.Before(min) {
		return min
	}
	return t
}

func parseClock(s string) (int, int) {
	hs, ms, _ := strings.Cut(s, ":")
	h, err1 := strconv.Atoi(hs)
	m, err2 := strconv.Atoi(ms)
	if err1 != nil || err2 != nil || h < 0 || h > 23 || m < 0 || m > 59 {
		return 4, 0
	}
	return h, m
}

// WakeScheduler recomputes the next backup time after a plan or server change.
func (m *Manager) WakeScheduler() {
	select {
	case m.wake <- struct{}{}:
	default:
	}
}

// lastScheduled is the newest scheduled backup or skipped attempt.
func (m *Manager) lastScheduled(s *server.Server) time.Time {
	var last time.Time
	if list, err := m.Backups(s); err == nil {
		for _, b := range list {
			if b.Reason == ReasonSchedule {
				last = b.Time
				break
			}
		}
	}
	m.mu.Lock()
	if t := m.attempts[s.ID]; t.After(last) {
		last = t
	}
	m.mu.Unlock()
	return last
}

// scheduleAnchor is the point after which the next run is looked for. Without any scheduled backup or
// attempt yet it is the creation of the server. Using "now" instead would skip the first run for good:
// the timer fires a moment after the planned time, "the next run after now" is then tomorrow, and nothing
// ever sets the anchor because no scheduled backup was ever made.
func (m *Manager) scheduleAnchor(s *server.Server) time.Time {
	if last := m.lastScheduled(s); !last.IsZero() {
		return last
	}
	if !s.CreatedAt.IsZero() {
		return s.CreatedAt
	}
	return m.started
}

// NextBackupFor is shown in the UI. A server locked by a move has no next backup.
func (m *Manager) NextBackupFor(s *server.Server) time.Time {
	if s.Move != nil {
		return time.Time{}
	}
	loc := m.Loc()
	return catchUp(NextBackup(s.Plan(), m.scheduleAnchor(s).In(loc), time.Now().In(loc)), m.started)
}

// RunScheduler sleeps until the next due backup; it does no periodic polling.
func (m *Manager) RunScheduler(ctx context.Context) {
	for ctx.Err() == nil {
		list, _ := m.Store.List()
		loc := m.Loc()
		now := time.Now().In(loc)
		var next time.Time
		var due []*server.Server
		for _, s := range list {
			// The stored definition decides: a copied folder is listed with the same id, but without the lock.
			if s.Move != nil || m.checkMove(s.ID) != nil {
				continue // whoever removes the lock wakes the scheduler
			}
			t := catchUp(NextBackup(s.Plan(), m.scheduleAnchor(s).In(loc), now), m.started)
			switch {
			case t.IsZero():
			case !t.After(now):
				due = append(due, s)
			case next.IsZero() || t.Before(next):
				next = t
			}
		}
		handled := false
		for _, s := range due {
			if ctx.Err() != nil {
				return
			}
			handled = m.scheduledBackup(ctx, s) || handled
		}
		if handled {
			continue // recompute after running
		}
		wait := 24 * time.Hour
		if !next.IsZero() {
			wait = time.Until(next)
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-m.wake:
			timer.Stop()
		case <-timer.C:
		}
	}
}

// scheduledBackup runs a due backup and waits for it. It returns false when the server is locked by a move: that is
// no attempt, so the run is due again after an unlock, and the caller must not retry before the next wake-up.
func (m *Manager) scheduledBackup(ctx context.Context, s *server.Server) bool {
	if m.checkMove(s.ID) != nil {
		return false // locked while other servers were backed up
	}
	m.mu.Lock()
	previous, tried := m.attempts[s.ID]
	m.attempts[s.ID] = time.Now()
	m.mu.Unlock()
	forget := func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		if tried {
			m.attempts[s.ID] = previous
		} else {
			delete(m.attempts, s.ID)
		}
	}
	v := m.View(ctx, s, false)
	if s.Plan().OnlyIfActive && (!v.Status.Up() || v.Status == server.StatusPaused) {
		if m.checkMove(s.ID) != nil {
			forget() // it is down because of the move
			return false
		}
		log.Printf("%s: scheduled backup skipped (%s)", s.ID, v.Status)
		return true
	}
	if err := m.BackupNow(s.ID, ReasonSchedule); errors.Is(err, ErrMoving) {
		forget() // locked since the check above
		return false
	} else if err != nil {
		log.Printf("%s: scheduled backup not started: %v", s.ID, err)
		return true
	}
	// Run scheduled backups one after another to keep the load low.
	if o := m.Op(s.ID); o != nil {
		for {
			_, ch, done := o.Since(1 << 30)
			if done {
				break
			}
			select {
			case <-ch:
			case <-ctx.Done():
				return true
			}
		}
		if o.Err != nil {
			log.Printf("%s: scheduled backup failed: %v", s.ID, o.Err)
		}
	}
	return true
}
