package runner

import (
	"golang.org/x/sys/unix"
	"os"
	"sync"
)

const LockPath = "/run/lock/container-runner.lock"

// The inode must remain in place while any instance holds the lock.
func AcquireLock(path string) (*os.File, error) {
	f, e := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if e != nil {
		return nil, e
	}
	if e = unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); e != nil {
		f.Close()
		return nil, e
	}
	return f, nil
}

type lockEntry struct {
	mu   sync.Mutex
	refs int
}
type keyedLocks struct {
	mu      sync.Mutex
	entries map[string]*lockEntry
}

func (k *keyedLocks) lock(key string) func() {
	k.mu.Lock()
	if k.entries == nil {
		k.entries = make(map[string]*lockEntry)
	}
	v := k.entries[key]
	if v == nil {
		v = &lockEntry{}
		k.entries[key] = v
	}
	v.refs++
	k.mu.Unlock()
	v.mu.Lock()
	return func() {
		v.mu.Unlock()
		k.mu.Lock()
		v.refs--
		if v.refs == 0 {
			delete(k.entries, key)
		}
		k.mu.Unlock()
	}
}
