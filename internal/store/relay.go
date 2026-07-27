package store

import (
	"context"
	"errors"
	"io"
	"os"
	"sync"
	"time"
)

// ErrStalled reports a live-relay stream cut off because the uploader delivered
// no new bytes for the stall timeout (DESIGN §2); the client resumes with Range
// once bytes flow again.
var ErrStalled = errors.New("upload stalled")

// relayTable holds, per still-uploading file, the committed-byte frontier that
// live-relay readers follow. Entries exist only while readers are following;
// the upload path publishes into an entry when present and pays nothing
// otherwise.
type relayTable struct {
	mu      sync.Mutex
	entries map[string]*relayEntry
}

type relayEntry struct {
	refs int // followers; guarded by relayTable.mu

	mu        sync.Mutex
	committed int64
	finalized bool
	aborted   bool
	changed   chan struct{} // closed and remade on every state change
}

func (t *relayTable) follow(id string) *relayEntry {
	t.mu.Lock()
	defer t.mu.Unlock()
	e := t.entries[id]
	if e == nil {
		e = &relayEntry{changed: make(chan struct{})}
		t.entries[id] = e
	}
	e.refs++
	return e
}

func (t *relayTable) unfollow(id string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if e := t.entries[id]; e != nil {
		if e.refs--; e.refs == 0 {
			delete(t.entries, id)
		}
	}
}

func (t *relayTable) get(id string) *relayEntry {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.entries[id]
}

func (t *relayTable) advance(id string, committed int64) {
	if e := t.get(id); e != nil {
		e.advance(committed)
	}
}

// finish tells followers the upload finalized: the frontier is the declared
// size and nothing more is worth waiting for.
func (t *relayTable) finish(id string) {
	if e := t.get(id); e != nil {
		e.mu.Lock()
		e.finalized = true
		e.wake()
		e.mu.Unlock()
	}
}

// abortReaders terminates followers of a destroyed session now — an upload
// that can never finish must not hold readers until the stall timeout
// (DESIGN §2 failure semantics).
func (t *relayTable) abortReaders(id string) {
	if e := t.get(id); e != nil {
		e.mu.Lock()
		e.aborted = true
		e.wake()
		e.mu.Unlock()
	}
}

// advance publishes a larger committed frontier. Monotonic: stale or repeated
// offsets are ignored, so merging the database offset with in-flight appends
// needs no ordering between the two.
func (e *relayEntry) advance(committed int64) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if committed <= e.committed {
		return
	}
	e.committed = committed
	e.wake()
}

func (e *relayEntry) wake() {
	close(e.changed)
	e.changed = make(chan struct{})
}

func (e *relayEntry) status() (committed int64, finalized, aborted bool, changed <-chan struct{}) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.committed, e.finalized, e.aborted, e.changed
}

// tailReader streams a file that is still being uploaded: at the committed
// frontier it waits for the writer instead of returning EOF, and drains to the
// declared size once the upload finalizes (DESIGN §2 live relay). The open FD
// keeps working across finalize's rename and abort's unlink.
type tailReader struct {
	ctx   context.Context
	file  *os.File
	entry *relayEntry
	pos   int64
	size  int64
	stall time.Duration
}

func (r *tailReader) Read(p []byte) (int, error) {
	for {
		committed, finalized, aborted, changed := r.entry.status()
		if aborted {
			return 0, ErrGone
		}
		if finalized {
			committed = r.size
		}
		if r.pos >= r.size {
			return 0, io.EOF
		}
		if r.pos < committed {
			n, err := r.file.ReadAt(p[:min(int64(len(p)), committed-r.pos)], r.pos)
			r.pos += int64(n)
			if n > 0 {
				return n, nil
			}
			if err != nil && !errors.Is(err, io.EOF) {
				return 0, err
			}
			// EOF below the frontier: a resumed PATCH truncated ahead of
			// rewriting the same bytes. Wait for it to catch back up.
		}
		timer := time.NewTimer(r.stall)
		select {
		case <-changed:
			timer.Stop()
		case <-timer.C:
			return 0, ErrStalled
		case <-r.ctx.Done():
			timer.Stop()
			return 0, r.ctx.Err()
		}
	}
}
