package store

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

const (
	testTTL        = time.Minute
	testStall      = time.Minute
	testUploadIdle = time.Hour
)

func newTestStore(t *testing.T) *Store {
	t.Helper()
	dir := t.TempDir()
	for _, sub := range []string{"store", "tmp"} {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	s, err := Open(dir, Config{TTL: testTTL, StallTimeout: testStall, UploadIdleTimeout: testUploadIdle})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func payload(t *testing.T, n int) ([]byte, string) {
	t.Helper()
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(b)
	return b, hex.EncodeToString(sum[:])
}

func TestFinalizeMovesBytesIntoStore(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	data, sum := payload(t, 8<<10)

	f, err := s.CreateUpload(ctx, "moved.bin", int64(len(data)), sum)
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	before := time.Now().UTC()
	f, err = s.Append(ctx, f.ID, 0, bytes.NewReader(data))
	if err != nil {
		t.Fatalf("append: %v", err)
	}
	if f.State != Available {
		t.Fatalf("state = %q, want available", f.State)
	}
	if want := before.Add(testTTL); f.ExpiresAt.Before(want) {
		t.Errorf("expires_at = %s, want at least %s (TTL starts at finalize)", f.ExpiresAt, want)
	}

	if _, err := os.Stat(s.tmpPath(f.ID)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("tmp file still present after finalize: %v", err)
	}
	stored, err := os.ReadFile(s.storePath(f.ID))
	if err != nil {
		t.Fatalf("read stored file: %v", err)
	}
	if !bytes.Equal(stored, data) {
		t.Error("stored bytes differ from uploaded bytes")
	}
}

// A PATCH that dies mid-body commits only what it wrote, and the bytes it left
// beyond that offset must not survive into the resumed upload.
func TestResumeDiscardsUncommittedBytes(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	data, sum := payload(t, 4<<10)
	half := len(data) / 2

	f, err := s.CreateUpload(ctx, "torn.bin", int64(len(data)), sum)
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	// Garbage lands in tmp/ past the committed offset, as a dead PATCH would leave it.
	if _, err := s.Append(ctx, f.ID, 0, bytes.NewReader(data[:half])); err != nil {
		t.Fatalf("first half: %v", err)
	}
	tmp, err := os.OpenFile(s.tmpPath(f.ID), os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tmp.Write(bytes.Repeat([]byte{0xff}, 512)); err != nil {
		t.Fatal(err)
	}
	tmp.Close()

	f, err = s.Append(ctx, f.ID, int64(half), bytes.NewReader(data[half:]))
	if err != nil {
		t.Fatalf("resume: %v", err)
	}
	if f.State != Available {
		t.Fatalf("state = %q, want available — the resumed upload must verify", f.State)
	}
}

func TestAppendOffsetMismatch(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	data, sum := payload(t, 1024)

	f, err := s.CreateUpload(ctx, "offset.bin", int64(len(data)), sum)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := s.Append(ctx, f.ID, 0, bytes.NewReader(data[:256])); err != nil {
		t.Fatalf("first chunk: %v", err)
	}

	var mismatch *OffsetMismatchError
	_, err = s.Append(ctx, f.ID, 0, bytes.NewReader(data))
	if !errors.As(err, &mismatch) {
		t.Fatalf("stale offset error = %v, want OffsetMismatchError", err)
	}
	if mismatch.Committed != 256 {
		t.Errorf("committed offset = %d, want 256", mismatch.Committed)
	}
}

func TestFinalizeHashMismatchDestroysSession(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	data, _ := payload(t, 2048)
	_, wrongSum := payload(t, 16)

	f, err := s.CreateUpload(ctx, "wrong.bin", int64(len(data)), wrongSum)
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	var verify *VerifyError
	if _, err := s.Append(ctx, f.ID, 0, bytes.NewReader(data)); !errors.As(err, &verify) {
		t.Fatalf("finalize error = %v, want VerifyError", err)
	}
	if _, err := s.Get(ctx, f.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("row after rejected finalize = %v, want ErrNotFound", err)
	}
	if _, err := os.Stat(s.tmpPath(f.ID)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("tmp bytes survived a rejected finalize: %v", err)
	}
	if _, err := os.Stat(s.storePath(f.ID)); !errors.Is(err, os.ErrNotExist) {
		t.Error("rejected upload reached store/")
	}
}

// A dead reader commits what it delivered; the client resumes from there.
func TestAppendCommitsPartialBody(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	data, sum := payload(t, 4096)

	f, err := s.CreateUpload(ctx, "dropped.bin", int64(len(data)), sum)
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	body := io.MultiReader(bytes.NewReader(data[:1000]), errReader{})
	if _, err := s.Append(ctx, f.ID, 0, body); err == nil {
		t.Fatal("append with a failing body returned no error")
	}

	session, err := s.Session(ctx, f.ID)
	if err != nil {
		t.Fatalf("session after interruption: %v", err)
	}
	if session.BytesReceived != 1000 {
		t.Fatalf("committed offset = %d, want 1000", session.BytesReceived)
	}
	if _, err := s.Append(ctx, f.ID, 1000, bytes.NewReader(data[1000:])); err != nil {
		t.Fatalf("resume after interruption: %v", err)
	}
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, errors.New("connection lost") }

// Concurrent PATCHes at the same offset must not interleave their writes:
// exactly one commits, the rest are told the offset moved past them.
func TestConcurrentAppendsSerialize(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	data, sum := payload(t, 64<<10)
	half := len(data) / 2

	f, err := s.CreateUpload(ctx, "racy.bin", int64(len(data)), sum)
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	const writers = 8
	var (
		wg         sync.WaitGroup
		mu         sync.Mutex
		accepted   int
		mismatches int
	)
	for range writers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := s.Append(ctx, f.ID, 0, bytes.NewReader(data[:half]))
			mu.Lock()
			defer mu.Unlock()
			var mismatch *OffsetMismatchError
			switch {
			case err == nil:
				accepted++
			case errors.As(err, &mismatch):
				mismatches++
				if mismatch.Committed != int64(half) {
					t.Errorf("committed offset = %d, want %d", mismatch.Committed, half)
				}
			default:
				t.Errorf("unexpected error: %v", err)
			}
		}()
	}
	wg.Wait()

	if accepted != 1 || mismatches != writers-1 {
		t.Fatalf("accepted = %d, mismatches = %d; want 1 and %d", accepted, mismatches, writers-1)
	}

	session, err := s.Session(ctx, f.ID)
	if err != nil {
		t.Fatalf("session: %v", err)
	}
	if session.BytesReceived != int64(half) {
		t.Errorf("bytes_received = %d, want %d", session.BytesReceived, half)
	}
	committed, err := os.ReadFile(s.tmpPath(f.ID))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(committed, data[:half]) {
		t.Errorf("tmp file holds %d bytes and differs from the single accepted write", len(committed))
	}
}

func TestListReturnsUploadingAndAvailable(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	data, sum := payload(t, 512)

	done, err := s.CreateUpload(ctx, "done.bin", int64(len(data)), sum)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Append(ctx, done.ID, 0, bytes.NewReader(data)); err != nil {
		t.Fatal(err)
	}
	open, err := s.CreateUpload(ctx, "open.bin", int64(len(data)), sum)
	if err != nil {
		t.Fatal(err)
	}

	files, err := s.List(ctx)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	states := map[string]State{}
	for _, f := range files {
		states[f.ID] = f.State
	}
	if states[done.ID] != Available || states[open.ID] != Uploading {
		t.Errorf("listing states = %v, want %s available and %s uploading", states, done.ID, open.ID)
	}
}
