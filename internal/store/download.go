package store

import (
	"context"
	"errors"
	"os"
	"sync"
)

// ErrGone reports a file that is deleted but still draining active readers —
// new downloads are refused while in-flight streams finish (DESIGN §1).
var ErrGone = errors.New("gone")

// readerTable is the in-memory active-reader count per file id. It is rebuilt
// empty on boot: no streams survive a restart (DESIGN §2).
type readerTable struct {
	mu      sync.Mutex
	entries map[string]*readerEntry
}

type readerEntry struct {
	count int
	// deleting defers byte removal to the last reader's release and makes
	// new downloads answer ErrGone.
	deleting bool
}

// OpenDownload registers a reader on a finalized file and returns its metadata,
// an open handle on its bytes, and a release the caller must run when the
// stream ends. The reader is registered before the row lookup and the handle is
// opened before serving, so a concurrent delete can never unlink bytes this
// download still needs.
func (s *Store) OpenDownload(ctx context.Context, id string) (File, *os.File, func() error, error) {
	release, err := s.acquireReader(id)
	if err != nil {
		return File{}, nil, nil, err
	}

	f, err := s.queryOne(ctx, `WHERE id = ? AND state = ?`, id, string(Available))
	if err != nil {
		release()
		return File{}, nil, nil, err
	}
	file, err := os.Open(s.storePath(id))
	if err != nil {
		release()
		return File{}, nil, nil, err
	}
	return f, file, release, nil
}

// Remove deletes a finalized file: the row goes now — delisting the file and
// refusing new downloads — but its bytes only once no active reader holds them
// (DESIGN §1). ErrNotFound covers ids that are unknown, already gone, or still
// uploading (sessions are aborted via their own endpoint).
func (s *Store) Remove(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx,
		`DELETE FROM files WHERE id = ? AND state = ?`, id, string(Available))
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return ErrNotFound
	}

	s.readers.mu.Lock()
	if e := s.readers.entries[id]; e != nil {
		e.deleting = true
		s.readers.mu.Unlock()
		return nil
	}
	s.readers.mu.Unlock()
	return s.removeBytes(id)
}

func (s *Store) acquireReader(id string) (func() error, error) {
	s.readers.mu.Lock()
	defer s.readers.mu.Unlock()

	e := s.readers.entries[id]
	if e == nil {
		e = &readerEntry{}
		s.readers.entries[id] = e
	}
	if e.deleting {
		return nil, ErrGone
	}
	e.count++
	return func() error { return s.releaseReader(id) }, nil
}

func (s *Store) releaseReader(id string) error {
	s.readers.mu.Lock()
	e := s.readers.entries[id]
	e.count--
	if e.count > 0 {
		s.readers.mu.Unlock()
		return nil
	}
	delete(s.readers.entries, id)
	deleting := e.deleting
	s.readers.mu.Unlock()

	if !deleting {
		return nil
	}
	return s.removeBytes(id)
}

func (s *Store) removeBytes(id string) error {
	if err := os.Remove(s.storePath(id)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}
