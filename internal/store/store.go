// Package store owns the server's durable state: file metadata in SQLite plus
// the bytes themselves under the data directory (tmp/ while uploading, store/
// once finalized). Transfers are streamed — nothing here holds a file in memory.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	_ "modernc.org/sqlite"
)

// State is a file's persisted lifecycle state. The `deleting` state from
// DESIGN §1 is in-memory only and never reaches the database.
type State string

const (
	// Uploading means an open session in tmp/: bytes may still be arriving.
	Uploading State = "uploading"
	// Available means finalized, verified, in store/, and inside its TTL.
	Available State = "available"
)

// File is one row of the files table: an upload session or a finalized file.
type File struct {
	ID            string
	Name          string
	Size          int64
	SHA256        string
	State         State
	BytesReceived int64
	CreatedAt     time.Time
	// UploadedAt and ExpiresAt are zero until finalize — the TTL starts there,
	// not at session creation (DESIGN §2).
	UploadedAt time.Time
	ExpiresAt  time.Time
}

// ErrNotFound reports an id that has no matching row in the state the caller
// needs it in (unknown, aborted, expired, or — for sessions — already finalized).
var ErrNotFound = errors.New("not found")

// Config is the set of lifecycle durations the store enforces.
type Config struct {
	// TTL is how long a file lives after finalize.
	TTL time.Duration
	// StallTimeout is how long a live-relay reader waits for new upload bytes
	// before its stream is cut (DESIGN §2).
	StallTimeout time.Duration
	// UploadIdleTimeout is how long an upload session survives without new
	// bytes before the sweeper discards it (DESIGN §2).
	UploadIdleTimeout time.Duration
}

// Store is the metadata database plus the file layout it describes.
type Store struct {
	db      *sql.DB
	dir     string
	cfg     Config
	locks   keyedMutex
	readers readerTable
	relays  relayTable
}

// Open opens (creating if needed) the database under dir and prepares the schema.
func Open(dir string, cfg Config) (*Store, error) {
	dsn := "file:" + filepath.Join(dir, "table.db") +
		"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open database: %w", err)
	}
	for _, stmt := range schema {
		if _, err := db.Exec(stmt); err != nil {
			db.Close()
			return nil, fmt.Errorf("migrate database: %w", err)
		}
	}
	return &Store{
		db:      db,
		dir:     dir,
		cfg:     cfg,
		locks:   newKeyedMutex(),
		readers: readerTable{entries: make(map[string]*readerEntry)},
		relays:  relayTable{entries: make(map[string]*relayEntry)},
	}, nil
}

var schema = []string{
	`CREATE TABLE IF NOT EXISTS files (
		id               TEXT    PRIMARY KEY,
		name             TEXT    NOT NULL,
		size             INTEGER NOT NULL,
		sha256           TEXT    NOT NULL,
		state            TEXT    NOT NULL,
		bytes_received   INTEGER NOT NULL,
		created_at       INTEGER NOT NULL,
		last_activity_at INTEGER NOT NULL,
		uploaded_at      INTEGER,
		expires_at       INTEGER
	) STRICT`,
	`CREATE INDEX IF NOT EXISTS files_by_expiry ON files(expires_at)`,
}

// Close releases the database handle.
func (s *Store) Close() error { return s.db.Close() }

func (s *Store) tmpPath(id string) string   { return filepath.Join(s.dir, "tmp", id) }
func (s *Store) storePath(id string) string { return filepath.Join(s.dir, "store", id) }

// CreateUpload opens a session: a row in `uploading` state and an empty file in
// tmp/. The returned id is the file id for the whole lifecycle (DESIGN §2).
func (s *Store) CreateUpload(ctx context.Context, name string, size int64, sha256 string) (File, error) {
	id, err := newUUID()
	if err != nil {
		return File{}, fmt.Errorf("generate id: %w", err)
	}

	f, err := os.OpenFile(s.tmpPath(id), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return File{}, fmt.Errorf("create session file: %w", err)
	}
	f.Close()

	now := time.Now().UTC()
	_, err = s.db.ExecContext(ctx,
		`INSERT INTO files (id, name, size, sha256, state, bytes_received, created_at, last_activity_at)
		 VALUES (?, ?, ?, ?, ?, 0, ?, ?)`,
		id, name, size, sha256, string(Uploading), now.UnixNano(), now.UnixNano())
	if err != nil {
		os.Remove(s.tmpPath(id))
		return File{}, fmt.Errorf("insert session: %w", err)
	}

	return File{
		ID:        id,
		Name:      name,
		Size:      size,
		SHA256:    sha256,
		State:     Uploading,
		CreatedAt: now,
	}, nil
}

// Session returns an open upload session. A finalized or aborted id is ErrNotFound.
func (s *Store) Session(ctx context.Context, id string) (File, error) {
	return s.queryOne(ctx, `WHERE id = ? AND state = ?`, id, string(Uploading))
}

// Get returns a file in any persisted state.
func (s *Store) Get(ctx context.Context, id string) (File, error) {
	return s.queryOne(ctx, `WHERE id = ?`, id)
}

// List returns uploading and available files, newest session first.
func (s *Store) List(ctx context.Context) ([]File, error) {
	rows, err := s.db.QueryContext(ctx, selectFiles+` ORDER BY created_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	files := []File{}
	for rows.Next() {
		f, err := scanFile(rows)
		if err != nil {
			return nil, err
		}
		files = append(files, f)
	}
	return files, rows.Err()
}

// AbortUpload discards an open session and its bytes.
func (s *Store) AbortUpload(ctx context.Context, id string) error {
	unlock := s.locks.lock(id)
	defer unlock()

	if _, err := s.Session(ctx, id); err != nil {
		return err
	}
	return s.destroySession(ctx, id)
}

// destroySession removes a session's row and its tmp bytes. Row first: an
// orphaned tmp file is swept on boot, but a row without bytes is unserveable.
func (s *Store) destroySession(ctx context.Context, id string) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM files WHERE id = ?`, id); err != nil {
		return err
	}
	s.relays.abortReaders(id)
	if err := os.Remove(s.tmpPath(id)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

const selectFiles = `SELECT id, name, size, sha256, state, bytes_received,
	created_at, uploaded_at, expires_at FROM files`

func (s *Store) queryOne(ctx context.Context, where string, args ...any) (File, error) {
	f, err := scanFile(s.db.QueryRowContext(ctx, selectFiles+" "+where, args...))
	if errors.Is(err, sql.ErrNoRows) {
		return File{}, ErrNotFound
	}
	return f, err
}

type scanner interface {
	Scan(dest ...any) error
}

func scanFile(row scanner) (File, error) {
	var (
		f                 File
		state             string
		created           int64
		uploaded, expires sql.NullInt64
	)
	if err := row.Scan(&f.ID, &f.Name, &f.Size, &f.SHA256, &state, &f.BytesReceived,
		&created, &uploaded, &expires); err != nil {
		return File{}, err
	}
	f.State = State(state)
	f.CreatedAt = time.Unix(0, created).UTC()
	if uploaded.Valid {
		f.UploadedAt = time.Unix(0, uploaded.Int64).UTC()
	}
	if expires.Valid {
		f.ExpiresAt = time.Unix(0, expires.Int64).UTC()
	}
	return f, nil
}
