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

	_, r, release, err := s.OpenDownload(ctx, f.ID)
	if err != nil {
		t.Fatalf("open download: %v", err)
	}

	if n, err := s.SweepExpired(ctx); err != nil || n != 1 {
		t.Fatalf("sweep = %d, %v; want 1, nil", n, err)
	}
	if _, err := s.Get(ctx, f.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("expired row while draining = %v, want ErrNotFound", err)
	}
	if _, _, _, err := s.OpenDownload(ctx, f.ID); !errors.Is(err, ErrGone) {
		t.Errorf("new download after expiry = %v, want ErrGone", err)
	}

	streamed, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("read while draining: %v", err)
	}
	if !bytes.Equal(streamed, data) {
		t.Error("draining stream differs from uploaded bytes")
	}
	r.Close()

	if _, err := os.Stat(s.storePath(f.ID)); err != nil {
		t.Fatalf("bytes must survive until release: %v", err)
	}
	if err := release(); err != nil {
		t.Fatalf("release: %v", err)
	}
	if _, err := os.Stat(s.storePath(f.ID)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("bytes after release = %v, want removed", err)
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

	expired, orphans, err := s.BootSweep(ctx)
	if err != nil {
		t.Fatalf("boot sweep: %v", err)
	}
	if expired != 1 || orphans != 2 {
		t.Errorf("boot sweep = %d expired, %d orphans; want 1 and 2", expired, orphans)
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
