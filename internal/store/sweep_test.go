package store

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func expire(t *testing.T, s *Store, id string) {
	t.Helper()
	_, err := s.db.Exec(`UPDATE files SET expires_at = ? WHERE id = ?`,
		time.Now().UTC().Add(-time.Second).UnixNano(), id)
	if err != nil {
		t.Fatalf("backdate expiry: %v", err)
	}
}

func TestSweepExpiredRemovesOnlyExpiredFiles(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	data, sum := payload(t, 1024)

	doomed := uploadFile(t, s, data, sum)
	fresh := uploadFile(t, s, data, sum)
	expire(t, s, doomed.ID)

	n, err := s.SweepExpired(ctx)
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if n != 1 {
		t.Errorf("swept %d files, want 1", n)
	}
	if _, err := s.Get(ctx, doomed.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("expired row = %v, want ErrNotFound", err)
	}
	if _, err := os.Stat(s.storePath(doomed.ID)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("expired bytes = %v, want removed", err)
	}
	if _, err := s.Get(ctx, fresh.ID); err != nil {
		t.Errorf("fresh row after sweep: %v", err)
	}
	if _, err := os.Stat(s.storePath(fresh.ID)); err != nil {
		t.Errorf("fresh bytes after sweep: %v", err)
	}
}

// DESIGN §1/§5: a download that started before expiry always finishes — the
// sweeper delists the file, refuses new readers, and the bytes drain with the
// last release.
func TestSweepExpiredWithActiveReaderDrains(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	data, sum := payload(t, 16<<10)
	f := uploadFile(t, s, data, sum)
	expire(t, s, f.ID)

	d, err := s.OpenDownload(ctx, f.ID)
	if err != nil {
		t.Fatalf("open download: %v", err)
	}

	if n, err := s.SweepExpired(ctx); err != nil || n != 1 {
		t.Fatalf("sweep = %d, %v; want 1, nil", n, err)
	}
	if _, err := s.Get(ctx, f.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("expired row while draining = %v, want ErrNotFound", err)
	}
	if _, err := s.OpenDownload(ctx, f.ID); !errors.Is(err, ErrGone) {
		t.Errorf("new download after expiry = %v, want ErrGone", err)
	}

	streamed, err := io.ReadAll(d.Reader(ctx, 0))
	if err != nil {
		t.Fatalf("read while draining: %v", err)
	}
	if !bytes.Equal(streamed, data) {
		t.Error("draining stream differs from uploaded bytes")
	}

	if _, err := os.Stat(s.storePath(f.ID)); err != nil {
		t.Fatalf("bytes must survive until release: %v", err)
	}
	if err := d.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if _, err := os.Stat(s.storePath(f.ID)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("bytes after release = %v, want removed", err)
	}
}

// idle backdates a session's last activity so the idle sweeper sees it as
// abandoned (DESIGN §2: no data for the idle timeout).
func idle(t *testing.T, s *Store, id string, ago time.Duration) {
	t.Helper()
	_, err := s.db.Exec(`UPDATE files SET last_activity_at = ? WHERE id = ?`,
		time.Now().UTC().Add(-ago).UnixNano(), id)
	if err != nil {
		t.Fatalf("backdate activity: %v", err)
	}
}

func TestSweepIdleSessionsDiscardsAbandonedOnly(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	data, sum := payload(t, 1024)

	abandoned := createSession(t, s, data, sum)
	active := createSession(t, s, data, sum)
	finalized := uploadFile(t, s, data, sum)
	idle(t, s, abandoned.ID, testUploadIdle+time.Minute)
	idle(t, s, finalized.ID, testUploadIdle+time.Minute)

	n, err := s.SweepIdleSessions(ctx)
	if err != nil {
		t.Fatalf("sweep idle: %v", err)
	}
	if n != 1 {
		t.Errorf("swept %d sessions, want 1", n)
	}
	if _, err := s.Session(ctx, abandoned.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("abandoned session = %v, want ErrNotFound", err)
	}
	if _, err := os.Stat(s.tmpPath(abandoned.ID)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("abandoned session bytes = %v, want removed", err)
	}
	if _, err := s.Session(ctx, active.ID); err != nil {
		t.Errorf("active session after sweep: %v", err)
	}
	// A finalized file's TTL is the only clock that may remove it, however
	// long its upload had been quiet.
	if _, err := s.Get(ctx, finalized.ID); err != nil {
		t.Errorf("finalized file after idle sweep: %v", err)
	}
}

// Bytes that land between the scan and the discard keep the session alive.
func TestSweepIdleSessionsSparesRevivedSession(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	data, sum := payload(t, 1024)

	f := createSession(t, s, data, sum)
	idle(t, s, f.ID, testUploadIdle+time.Minute)
	cutoff := time.Now().UTC().Add(-testUploadIdle).UnixNano()
	if _, err := s.Append(ctx, f.ID, 0, bytes.NewReader(data[:512])); err != nil {
		t.Fatalf("append: %v", err)
	}

	discarded, err := s.discardIfIdle(ctx, f.ID, cutoff)
	if err != nil {
		t.Fatalf("discard: %v", err)
	}
	if discarded {
		t.Error("session receiving bytes was discarded as idle")
	}
	if _, err := s.Session(ctx, f.ID); err != nil {
		t.Errorf("revived session: %v", err)
	}
}

// DESIGN §2: readers following a GC'd session are terminated immediately,
// exactly as on an abort.
func TestSweepIdleSessionsTerminatesFollowers(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	data, sum := payload(t, 8<<10)
	f := createSession(t, s, data, sum)
	if _, err := s.Append(ctx, f.ID, 0, bytes.NewReader(data[:len(data)/2])); err != nil {
		t.Fatal(err)
	}
	idle(t, s, f.ID, testUploadIdle+time.Minute)

	d, err := s.OpenDownload(ctx, f.ID)
	if err != nil {
		t.Fatalf("open live download: %v", err)
	}
	defer d.Close()

	done := make(chan error, 1)
	go func() {
		_, err := io.ReadAll(d.Reader(ctx, 0))
		done <- err
	}()

	if n, err := s.SweepIdleSessions(ctx); err != nil || n != 1 {
		t.Fatalf("sweep idle = %d, %v; want 1, nil", n, err)
	}
	select {
	case err := <-done:
		if !errors.Is(err, ErrGone) {
			t.Errorf("read across idle GC = %v, want ErrGone", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("follower still waiting long after the session was GC'd")
	}
}

func TestBootSweepRemovesExpiredAndOrphans(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	data, sum := payload(t, 1024)

	doomed := uploadFile(t, s, data, sum)
	expire(t, s, doomed.ID)
	fresh := uploadFile(t, s, data, sum)
	session, err := s.CreateUpload(ctx, "open.bin", int64(len(data)), sum)
	if err != nil {
		t.Fatal(err)
	}

	orphanTmp := filepath.Join(s.dir, "tmp", "dead-session")
	orphanStore := filepath.Join(s.dir, "store", "dead-file")
	for _, p := range []string{orphanTmp, orphanStore} {
		if err := os.WriteFile(p, []byte("junk"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	res, err := s.BootSweep(ctx)
	if err != nil {
		t.Fatalf("boot sweep: %v", err)
	}
	if res.Expired != 1 || res.Orphans != 2 || res.IdleSessions != 0 {
		t.Errorf("boot sweep = %+v; want 1 expired, 2 orphans, 0 idle sessions", res)
	}

	for _, p := range []string{orphanTmp, orphanStore, s.storePath(doomed.ID)} {
		if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s = %v, want removed", p, err)
		}
	}
	if _, err := os.Stat(s.storePath(fresh.ID)); err != nil {
		t.Errorf("fresh bytes after boot sweep: %v", err)
	}
	if _, err := os.Stat(s.tmpPath(session.ID)); err != nil {
		t.Errorf("live session bytes after boot sweep: %v", err)
	}
	if _, err := s.Session(ctx, session.ID); err != nil {
		t.Errorf("live session row after boot sweep: %v", err)
	}
}
