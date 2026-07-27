package store

import (
	"context"
	"errors"
	"io"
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

// Download is one download stream: a metadata snapshot, an open handle on the
// bytes, and — while the upload is still running — the relay entry the stream
// tail-follows.
type Download struct {
	File File

	store   *Store
	file    *os.File
	entry   *relayEntry // non-nil while tail-following an open upload session
	release func() error
}

// OpenDownload registers a reader on a file in either state and returns its
// stream handle. The reader is registered before the row lookup and the file
// handle is opened before serving, so a concurrent delete can never unlink
// bytes this download still needs. A still-uploading file is served as a live
// relay (DESIGN §2).
func (s *Store) OpenDownload(ctx context.Context, id string) (*Download, error) {
	release, err := s.acquireReader(id)
	if err != nil {
		return nil, err
	}
	d, err := s.openDownload(ctx, id)
	if err != nil {
		release()
		return nil, err
	}
	d.release = release
	return d, nil
}

func (s *Store) openDownload(ctx context.Context, id string) (*Download, error) {
	for {
		f, err := s.queryOne(ctx, `WHERE id = ?`, id)
		if err != nil {
			if errors.Is(err, ErrNotFound) && s.abortedRelay(id) {
				return nil, ErrGone
			}
			return nil, err
		}
		if f.State == Available {
			file, err := os.Open(s.storePath(id))
			if err != nil {
				return nil, err
			}
			return &Download{File: f, store: s, file: file}, nil
		}

		// Follow before opening, so a destroy or finalize that lands between
		// the two is guaranteed to signal this entry.
		entry := s.relays.follow(id)
		file, err := os.Open(s.tmpPath(id))
		if err == nil {
			entry.advance(f.BytesReceived)
			return &Download{File: f, store: s, file: file, entry: entry}, nil
		}
		s.relays.unfollow(id)
		if !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		// The session ended between the row lookup and the open — a finalize
		// moved the bytes into store/, an abort destroyed them. Look again.
	}
}

// abortedRelay reports whether id is an aborted session still draining
// followers — the window where a new download is 410, not 404.
func (s *Store) abortedRelay(id string) bool {
	e := s.relays.get(id)
	if e == nil {
		return false
	}
	_, _, aborted, _ := e.status()
	return aborted
}

// Live reports whether the stream tail-follows a still-running upload.
func (d *Download) Live() bool { return d.entry != nil }

// Committed is the byte frontier a range may start within: the full size once
// finalized, the relayed frontier while uploading. Ranges starting at or past
// it are 416 (contract; DESIGN §2 failure semantics).
func (d *Download) Committed() int64 {
	if d.entry == nil {
		return d.File.Size
	}
	committed, finalized, _, _ := d.entry.status()
	if finalized {
		return d.File.Size
	}
	return committed
}

// Reader returns the byte stream from offset start to the declared size. A
// live stream waits at the committed frontier instead of returning EOF, and
// ends early only on abort, stall timeout, or ctx cancellation.
func (d *Download) Reader(ctx context.Context, start int64) io.Reader {
	if d.entry == nil {
		return io.NewSectionReader(d.file, start, d.File.Size-start)
	}
	return &tailReader{ctx: ctx, file: d.file, entry: d.entry, pos: start, size: d.File.Size, stall: d.store.cfg.StallTimeout}
}

// Close releases everything the stream held: the file handle, the relay
// follow, and the reader registration that was deferring byte removal.
func (d *Download) Close() error {
	d.file.Close()
	if d.entry != nil {
		d.store.relays.unfollow(d.File.ID)
	}
	return d.release()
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
