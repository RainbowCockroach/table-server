package store

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"time"
)

// SweepExpired removes every available file whose TTL has passed. Each removal
// goes through Remove, so a file with active readers is delisted now but its
// bytes drain with the last reader (DESIGN §1). Returns the number removed.
func (s *Store) SweepExpired(ctx context.Context) (int, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id FROM files WHERE state = ? AND expires_at <= ?`,
		string(Available), time.Now().UTC().UnixNano())
	if err != nil {
		return 0, err
	}
	defer rows.Close()

	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return 0, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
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

// BootSweep reconciles disk with the database once at startup, before the
// listener accepts traffic: expired files are removed, and tmp/ or store/
// entries with no matching row — bytes orphaned by a crash mid-delete — are
// deleted (DESIGN §2). The reader table is empty at boot, so nothing here can
// race a download.
func (s *Store) BootSweep(ctx context.Context) (expired, orphans int, err error) {
	expired, err = s.SweepExpired(ctx)
	if err != nil {
		return expired, 0, err
	}
	orphans, err = s.removeOrphans(ctx)
	return expired, orphans, err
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
