package store

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"time"
)

// SweepResult counts what one sweep removed.
type SweepResult struct {
	Expired      int
	IdleSessions int
	Orphans      int
}

// Empty reports a sweep that found nothing to do.
func (r SweepResult) Empty() bool {
	return r.Expired == 0 && r.IdleSessions == 0 && r.Orphans == 0
}

// Sweep is the periodic pass: expired files and abandoned upload sessions.
func (s *Store) Sweep(ctx context.Context) (SweepResult, error) {
	var res SweepResult
	var err error
	if res.Expired, err = s.SweepExpired(ctx); err != nil {
		return res, err
	}
	res.IdleSessions, err = s.SweepIdleSessions(ctx)
	return res, err
}

// SweepExpired removes every available file whose TTL has passed. Each removal
// goes through Remove, so a file with active readers is delisted now but its
// bytes drain with the last reader (DESIGN §1). Returns the number removed.
func (s *Store) SweepExpired(ctx context.Context) (int, error) {
	ids, err := s.selectIDs(ctx, `WHERE state = ? AND expires_at <= ?`,
		string(Available), time.Now().UTC().UnixNano())
	if err != nil {
		return 0, err
	}

	removed := 0
	for _, id := range ids {
		switch err := s.Remove(ctx, id); {
		case err == nil:
			removed++
		case errors.Is(err, ErrNotFound): // an ack or manual delete won the race
		default:
			return removed, err
		}
	}
	return removed, nil
}

// SweepIdleSessions discards upload sessions that have taken no new bytes for
// the idle timeout (DESIGN §2), along with their tmp bytes. Live-relay
// followers of a discarded session are terminated, exactly as on an abort.
func (s *Store) SweepIdleSessions(ctx context.Context) (int, error) {
	cutoff := time.Now().UTC().Add(-s.cfg.UploadIdleTimeout).UnixNano()
	ids, err := s.selectIDs(ctx, `WHERE state = ? AND last_activity_at <= ?`, string(Uploading), cutoff)
	if err != nil {
		return 0, err
	}

	removed := 0
	for _, id := range ids {
		gone, err := s.discardIfIdle(ctx, id, cutoff)
		if err != nil {
			return removed, err
		}
		if gone {
			removed++
		}
	}
	return removed, nil
}

// discardIfIdle rechecks idleness while holding the session lock: a PATCH that
// landed since the scan must not have its session pulled out from under it.
func (s *Store) discardIfIdle(ctx context.Context, id string, cutoff int64) (bool, error) {
	unlock := s.locks.lock(id)
	defer unlock()

	var last int64
	err := s.db.QueryRowContext(ctx,
		`SELECT last_activity_at FROM files WHERE id = ? AND state = ?`, id, string(Uploading)).Scan(&last)
	switch {
	case errors.Is(err, sql.ErrNoRows): // finalized or aborted meanwhile
		return false, nil
	case err != nil:
		return false, err
	case last > cutoff:
		return false, nil
	}
	return true, s.destroySession(ctx, id)
}

func (s *Store) selectIDs(ctx context.Context, where string, args ...any) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id FROM files `+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// BootSweep reconciles disk with the database once at startup, before the
// listener accepts traffic: the periodic sweep runs, and then tmp/ or store/
// entries with no matching row — bytes orphaned by a crash mid-delete — are
// deleted (DESIGN §2). The reader table is empty at boot, so nothing here can
// race a download.
func (s *Store) BootSweep(ctx context.Context) (SweepResult, error) {
	res, err := s.Sweep(ctx)
	if err != nil {
		return res, err
	}
	res.Orphans, err = s.removeOrphans(ctx)
	return res, err
}

func (s *Store) removeOrphans(ctx context.Context) (int, error) {
	removed := 0
	for _, sub := range []string{"tmp", "store"} {
		entries, err := os.ReadDir(filepath.Join(s.dir, sub))
		if err != nil {
			return removed, err
		}
		for _, entry := range entries {
			if _, err := s.Get(ctx, entry.Name()); err == nil {
				continue
			} else if !errors.Is(err, ErrNotFound) {
				return removed, err
			}
			if err := os.Remove(filepath.Join(s.dir, sub, entry.Name())); err != nil {
				return removed, err
			}
			removed++
		}
	}
	return removed, nil
}
