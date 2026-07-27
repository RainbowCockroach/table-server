package store

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"testing"
)

func uploadFile(t *testing.T, s *Store, data []byte, sum string) File {
	t.Helper()
	ctx := context.Background()
	f, err := s.CreateUpload(ctx, "file.bin", int64(len(data)), sum)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	f, err = s.Append(ctx, f.ID, 0, bytes.NewReader(data))
	if err != nil {
		t.Fatalf("append: %v", err)
	}
	return f
}

func TestOpenDownloadServesFinalizedBytes(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	data, sum := payload(t, 8<<10)
	f := uploadFile(t, s, data, sum)

	got, r, release, err := s.OpenDownload(ctx, f.ID)
	if err != nil {
		t.Fatalf("open download: %v", err)
	}
	defer func() { r.Close(); release() }()

	if got.SHA256 != sum || got.Size != int64(len(data)) {
		t.Errorf("metadata = %+v, want size %d and hash %s", got, len(data), sum)
	}
	streamed, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("read stream: %v", err)
	}
	if !bytes.Equal(streamed, data) {
		t.Error("streamed bytes differ from uploaded bytes")
	}
}

func TestOpenDownloadRequiresFinalizedFile(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	data, sum := payload(t, 1024)

	if _, _, _, err := s.OpenDownload(ctx, "11111111-2222-4333-8444-555555555555"); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown id = %v, want ErrNotFound", err)
	}

	open, err := s.CreateUpload(ctx, "open.bin", int64(len(data)), sum)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := s.OpenDownload(ctx, open.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("uploading id = %v, want ErrNotFound until live relay (C6)", err)
	}
}

func TestRemoveDeletesRowAndBytes(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	data, sum := payload(t, 2048)
	f := uploadFile(t, s, data, sum)

	if err := s.Remove(ctx, f.ID); err != nil {
		t.Fatalf("remove: %v", err)
	}
	if _, err := s.Get(ctx, f.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("row after remove = %v, want ErrNotFound", err)
	}
	if _, err := os.Stat(s.storePath(f.ID)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("bytes survived remove with no readers: %v", err)
	}
	if err := s.Remove(ctx, f.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("second remove = %v, want ErrNotFound", err)
	}
}

func TestRemoveOnUploadingIDIsNotFound(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	data, sum := payload(t, 512)

	open, err := s.CreateUpload(ctx, "open.bin", int64(len(data)), sum)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Remove(ctx, open.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("remove uploading id = %v, want ErrNotFound", err)
	}
	if _, err := s.Session(ctx, open.ID); err != nil {
		t.Errorf("session after refused remove: %v, want intact", err)
	}
}

// DESIGN §1: deletion during active downloads defers byte removal to the last
// reader, refuses new readers with ErrGone, and never corrupts the streams.
func TestRemoveWithActiveReadersDefersBytes(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	data, sum := payload(t, 16<<10)
	f := uploadFile(t, s, data, sum)

	_, rA, releaseA, err := s.OpenDownload(ctx, f.ID)
	if err != nil {
		t.Fatalf("reader A: %v", err)
	}
	_, rB, releaseB, err := s.OpenDownload(ctx, f.ID)
	if err != nil {
		t.Fatalf("reader B: %v", err)
	}

	if err := s.Remove(ctx, f.ID); err != nil {
		t.Fatalf("remove with active readers: %v", err)
	}
	if _, err := s.Get(ctx, f.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("row while draining = %v, want ErrNotFound (delisted immediately)", err)
	}
	if _, err := os.Stat(s.storePath(f.ID)); err != nil {
		t.Fatalf("bytes must survive until readers finish: %v", err)
	}
	if _, _, _, err := s.OpenDownload(ctx, f.ID); !errors.Is(err, ErrGone) {
		t.Errorf("new download while draining = %v, want ErrGone", err)
	}

	for _, r := range []io.ReadCloser{rA, rB} {
		streamed, err := io.ReadAll(r)
		if err != nil {
			t.Fatalf("read while draining: %v", err)
		}
		if !bytes.Equal(streamed, data) {
			t.Error("draining stream differs from uploaded bytes")
		}
		r.Close()
	}

	if err := releaseA(); err != nil {
		t.Fatalf("release A: %v", err)
	}
	if _, err := os.Stat(s.storePath(f.ID)); err != nil {
		t.Fatal("bytes removed while a reader was still registered")
	}
	if err := releaseB(); err != nil {
		t.Fatalf("release B: %v", err)
	}
	if _, err := os.Stat(s.storePath(f.ID)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("bytes after last release: %v, want removed", err)
	}
	if _, _, _, err := s.OpenDownload(ctx, f.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("download after drain = %v, want ErrNotFound", err)
	}
}
