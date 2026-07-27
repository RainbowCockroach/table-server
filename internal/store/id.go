package store

import (
	"crypto/rand"
	"fmt"
	"sync"
)

// newUUID returns a random UUIDv4. Ids must be unguessable: they are the only
// thing naming a file, and they appear in URLs (DESIGN §2 Security).
func newUUID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]), nil
}

// keyedMutex serializes work per file id, so two concurrent PATCHes on one
// session can never interleave their offset check and their write.
type keyedMutex struct {
	mu   sync.Mutex
	held map[string]*keyedEntry
}

type keyedEntry struct {
	mu      sync.Mutex
	waiters int
}

func newKeyedMutex() keyedMutex { return keyedMutex{held: make(map[string]*keyedEntry)} }

// lock blocks until key is free and returns its unlock function. Entries are
// dropped once nobody holds or wants them, so ids cost nothing after upload.
func (k *keyedMutex) lock(key string) func() {
	k.mu.Lock()
	e := k.held[key]
	if e == nil {
		e = &keyedEntry{}
		k.held[key] = e
	}
	e.waiters++
	k.mu.Unlock()

	e.mu.Lock()
	return func() {
		e.mu.Unlock()
		k.mu.Lock()
		e.waiters--
		if e.waiters == 0 {
			delete(k.held, key)
		}
		k.mu.Unlock()
	}
}
