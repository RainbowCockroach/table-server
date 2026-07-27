package store

import (
	"bytes"
	"context"
	"errors"
	"io"
	"testing"
	"time"
)

func createSession(t *testing.T, s *Store, data []byte, sum string) File {
	t.Helper()
	f, err := s.CreateUpload(context.Background(), "live.bin", int64(len(data)), sum)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	return f
}

// DESIGN §2 live relay: a download opened mid-upload reports the declared
// size, serves the committed bytes, waits at the frontier, and drains to a
// clean EOF once the upload finalizes.
func TestLiveDownloadFollowsUpload(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	data, sum := payload(t, 256<<10)
	half := len(data) / 2
	f := createSession(t, s, data, sum)

	if _, err := s.Append(ctx, f.ID, 0, bytes.NewReader(data[:half])); err != nil {
		t.Fatalf("first half: %v", err)
	}

	d, err := s.OpenDownload(ctx, f.ID)
	if err != nil {
		t.Fatalf("open live download: %v", err)
	}
	defer d.Close()
	if !d.Live() {
		t.Fatal("download of an uploading file is not live")
	}
	if got := d.Committed(); got != int64(half) {
		t.Errorf("committed = %d, want %d", got, half)
	}

	type result struct {
		bytes []byte
		err   error
	}
	done := make(chan result, 1)
	go func() {
		b, err := io.ReadAll(d.Reader(ctx, 0))
		done <- result{b, err}
	}()

	if _, err := s.Append(ctx, f.ID, int64(half), bytes.NewReader(data[half:])); err != nil {
		t.Fatalf("second half: %v", err)
	}
	res := <-done
	if res.err != nil {
		t.Fatalf("live read: %v", res.err)
	}
	if !bytes.Equal(res.bytes, data) {
		t.Errorf("live download = %d bytes, want the %d uploaded bytes", len(res.bytes), len(data))
	}
	if got := d.Committed(); got != int64(len(data)) {
		t.Errorf("committed after finalize = %d, want %d", got, len(data))
	}
}

// Bytes must reach a follower while a single PATCH is still in flight — a
// client uploads whole files in one PATCH, so per-request signaling would
// make the relay useless (DESIGN §2).
func TestLiveDownloadStreamsWithinOnePatch(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	data, sum := payload(t, 128<<10)
	chunk := 64 << 10
	f := createSession(t, s, data, sum)

	d, err := s.OpenDownload(ctx, f.ID)
	if err != nil {
		t.Fatalf("open live download: %v", err)
	}
	defer d.Close()

	pr, pw := io.Pipe()
	appended := make(chan error, 1)
	go func() {
		_, err := s.Append(ctx, f.ID, 0, pr)
		appended <- err
	}()

	if _, err := pw.Write(data[:chunk]); err != nil {
		t.Fatal(err)
	}
	r := d.Reader(ctx, 0)
	got := make([]byte, chunk)
	if _, err := io.ReadFull(r, got); err != nil {
		t.Fatalf("read mid-PATCH: %v", err)
	}
	if !bytes.Equal(got, data[:chunk]) {
		t.Error("mid-PATCH bytes differ from what the uploader sent")
	}

	if _, err := pw.Write(data[chunk:]); err != nil {
		t.Fatal(err)
	}
	pw.Close()
	if err := <-appended; err != nil {
		t.Fatalf("append: %v", err)
	}
	rest, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("drain after finalize: %v", err)
	}
	if !bytes.Equal(append(got, rest...), data) {
		t.Error("full live download differs from uploaded bytes")
	}
}

// DESIGN §2 failure semantics: no new bytes for the stall timeout cuts the
// stream instead of holding the reader forever.
func TestLiveDownloadStallTimeout(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	s.cfg.StallTimeout = 50 * time.Millisecond
	data, sum := payload(t, 1024)
	f := createSession(t, s, data, sum)

	d, err := s.OpenDownload(ctx, f.ID)
	if err != nil {
		t.Fatalf("open live download: %v", err)
	}
	defer d.Close()

	if _, err := io.ReadAll(d.Reader(ctx, 0)); !errors.Is(err, ErrStalled) {
		t.Errorf("read from a silent uploader = %v, want ErrStalled", err)
	}
}

// DESIGN §2 failure semantics: aborting the session terminates waiting
// followers immediately, and the id answers ErrGone while they drain.
func TestLiveDownloadAbortTerminatesReaders(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	data, sum := payload(t, 8<<10)
	half := len(data) / 2
	f := createSession(t, s, data, sum)
	if _, err := s.Append(ctx, f.ID, 0, bytes.NewReader(data[:half])); err != nil {
		t.Fatal(err)
	}

	d, err := s.OpenDownload(ctx, f.ID)
	if err != nil {
		t.Fatalf("open live download: %v", err)
	}

	done := make(chan error, 1)
	go func() {
		_, err := io.ReadAll(d.Reader(ctx, 0))
		done <- err
	}()

	if err := s.AbortUpload(ctx, f.ID); err != nil {
		t.Fatalf("abort: %v", err)
	}
	// The reader must die from the abort signal, far inside the minute-long
	// test stall timeout.
	select {
	case err := <-done:
		if !errors.Is(err, ErrGone) {
			t.Errorf("read across abort = %v, want ErrGone", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("reader still waiting long after the abort")
	}

	if _, err := s.OpenDownload(ctx, f.ID); !errors.Is(err, ErrGone) {
		t.Errorf("new download while followers drain = %v, want ErrGone", err)
	}
	d.Close()
	if _, err := s.OpenDownload(ctx, f.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("download after the last follower left = %v, want ErrNotFound", err)
	}
}

// A finalize hash mismatch destroys the session (conformance rule 3); its
// followers are terminated like an abort — they can never ack anyway.
func TestLiveDownloadVerifyFailureTerminatesReaders(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	data, _ := payload(t, 4<<10)
	_, wrongSum := payload(t, 16)
	f := createSession(t, s, data, wrongSum)

	d, err := s.OpenDownload(ctx, f.ID)
	if err != nil {
		t.Fatalf("open live download: %v", err)
	}
	defer d.Close()

	var verify *VerifyError
	if _, err := s.Append(ctx, f.ID, 0, bytes.NewReader(data)); !errors.As(err, &verify) {
		t.Fatalf("append = %v, want VerifyError", err)
	}
	if _, err := io.ReadAll(d.Reader(ctx, 0)); !errors.Is(err, ErrGone) {
		t.Errorf("read across rejected finalize = %v, want ErrGone", err)
	}
}

// A canceled request context releases a waiting follower.
func TestLiveDownloadContextCancel(t *testing.T) {
	s := newTestStore(t)
	data, sum := payload(t, 1024)
	f := createSession(t, s, data, sum)

	d, err := s.OpenDownload(context.Background(), f.ID)
	if err != nil {
		t.Fatalf("open live download: %v", err)
	}
	defer d.Close()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := io.ReadAll(d.Reader(ctx, 0))
		done <- err
	}()
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("read across cancel = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("reader still waiting after its context was canceled")
	}
}
