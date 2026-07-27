package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"time"
)

// OffsetMismatchError reports a PATCH whose Upload-Offset is not the server's
// committed offset. Committed is where the client must resume from.
type OffsetMismatchError struct {
	Committed int64
}

func (e *OffsetMismatchError) Error() string {
	return fmt.Sprintf("upload offset mismatch: committed offset is %d", e.Committed)
}

// VerifyError reports a finalize rejected because the received bytes do not
// match what the session declared. The session and its bytes are gone; the
// client must retry with a new one (conformance rule 3).
type VerifyError struct {
	Reason string
}

func (e *VerifyError) Error() string { return e.Reason }

// Append commits body bytes at offset, and finalizes the file once the declared
// size is reached. The returned File is `available` exactly when it finalized.
func (s *Store) Append(ctx context.Context, id string, offset int64, body io.Reader) (File, error) {
	unlock := s.locks.lock(id)
	defer unlock()

	f, err := s.Session(ctx, id)
	if err != nil {
		return File{}, err
	}
	if offset != f.BytesReceived {
		return File{}, &OffsetMismatchError{Committed: f.BytesReceived}
	}

	written, excess, copyErr := s.commitBytes(f, body)
	if written > 0 {
		f.BytesReceived += written
		if err := s.commitOffset(ctx, f.ID, f.BytesReceived); err != nil {
			return File{}, err
		}
	}
	if copyErr != nil {
		return File{}, copyErr
	}
	if excess {
		if err := s.destroySession(ctx, f.ID); err != nil {
			return File{}, err
		}
		return File{}, &VerifyError{Reason: fmt.Sprintf("received more bytes than the declared size of %d", f.Size)}
	}
	if f.BytesReceived < f.Size {
		return f, nil
	}
	return s.finalize(ctx, f)
}

// commitBytes appends at most the session's remaining bytes to its tmp file and
// fsyncs them, so the offset the client is told to resume from is always on disk.
// excess reports a body longer than the declared size — a finalize failure that
// must not be written.
func (s *Store) commitBytes(f File, body io.Reader) (written int64, excess bool, err error) {
	file, openErr := os.OpenFile(s.tmpPath(f.ID), os.O_WRONLY, 0)
	if openErr != nil {
		return 0, false, fmt.Errorf("open session file: %w", openErr)
	}
	defer file.Close()

	// An interrupted PATCH can leave bytes past the committed offset; drop them
	// so the append starts exactly where the client was told to resume.
	if err := file.Truncate(f.BytesReceived); err != nil {
		return 0, false, fmt.Errorf("truncate session file: %w", err)
	}
	if _, err := file.Seek(f.BytesReceived, io.SeekStart); err != nil {
		return 0, false, fmt.Errorf("seek session file: %w", err)
	}

	remaining := f.Size - f.BytesReceived
	relayed := &relayedWriter{file: file, relays: &s.relays, id: f.ID, off: f.BytesReceived}
	written, copyErr := io.Copy(relayed, io.LimitReader(body, remaining))
	if syncErr := file.Sync(); syncErr != nil && copyErr == nil {
		copyErr = fmt.Errorf("sync session file: %w", syncErr)
	}
	if copyErr != nil {
		return written, false, copyErr
	}
	return written, written == remaining && hasMoreBytes(body), nil
}

// hasMoreBytes probes for a body longer than declared. A read error is not
// excess: every declared byte is already committed, so the session stays alive
// and the hash check remains the only gate on finalize.
func hasMoreBytes(r io.Reader) bool {
	var b [1]byte
	n, _ := r.Read(b[:])
	return n > 0
}

// relayedWriter publishes every chunk to live-relay followers the moment it is
// in the file, so a mid-upload download streams at the writer's pace instead
// of waiting out a whole PATCH (DESIGN §2 live relay).
type relayedWriter struct {
	file   *os.File
	relays *relayTable
	id     string
	off    int64
}

func (w *relayedWriter) Write(p []byte) (int, error) {
	n, err := w.file.Write(p)
	w.off += int64(n)
	if n > 0 {
		w.relays.advance(w.id, w.off)
	}
	return n, err
}

func (s *Store) commitOffset(ctx context.Context, id string, offset int64) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE files SET bytes_received = ?, last_activity_at = ? WHERE id = ?`,
		offset, time.Now().UnixNano(), id)
	if err == nil {
		// Covers chunks written before a follower appeared: the follower's
		// row-read and the per-chunk advances both merge monotonically.
		s.relays.advance(id, offset)
	}
	return err
}

// finalize rehashes the received bytes, and on a match atomically moves them
// into store/ and starts the TTL. A mismatch destroys the session: a corrupt
// file must never become visible (DESIGN §5).
func (s *Store) finalize(ctx context.Context, f File) (File, error) {
	sum, size, err := hashFile(s.tmpPath(f.ID))
	if err != nil {
		return File{}, fmt.Errorf("verify session file: %w", err)
	}
	if size != f.Size || sum != f.SHA256 {
		if err := s.destroySession(ctx, f.ID); err != nil {
			return File{}, err
		}
		return File{}, &VerifyError{Reason: verifyReason(f, sum, size)}
	}

	if err := os.Rename(s.tmpPath(f.ID), s.storePath(f.ID)); err != nil {
		return File{}, fmt.Errorf("finalize session file: %w", err)
	}

	now := time.Now().UTC()
	f.State = Available
	f.UploadedAt = now
	f.ExpiresAt = now.Add(s.cfg.TTL)
	_, err = s.db.ExecContext(ctx,
		`UPDATE files SET state = ?, uploaded_at = ?, expires_at = ?, last_activity_at = ? WHERE id = ?`,
		string(Available), f.UploadedAt.UnixNano(), f.ExpiresAt.UnixNano(), now.UnixNano(), f.ID)
	if err != nil {
		return File{}, fmt.Errorf("record finalize: %w", err)
	}
	s.relays.finish(f.ID)
	return f, nil
}

func verifyReason(f File, sum string, size int64) string {
	if size != f.Size {
		return fmt.Sprintf("received %d bytes, declared %d", size, f.Size)
	}
	return fmt.Sprintf("sha256 of received bytes is %s, declared %s", sum, f.SHA256)
}

func hashFile(path string) (sum string, size int64, err error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()

	h := sha256.New()
	size, err = io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), size, nil
}
