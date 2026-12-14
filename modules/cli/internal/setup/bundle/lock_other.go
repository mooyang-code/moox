//go:build !windows && !darwin && !dragonfly && !freebsd && !illumos && !linux && !netbsd && !openbsd

package bundle

import (
	"os"
	"sync"
)

var (
	fallbackLocksMu sync.Mutex
	fallbackLocks   = map[string]*sync.RWMutex{}
	fallbackOwned   = map[*os.File]bool{}
)

func fallbackMutexFor(name string) *sync.RWMutex {
	fallbackLocksMu.Lock()
	defer fallbackLocksMu.Unlock()
	mu, ok := fallbackLocks[name]
	if !ok {
		mu = &sync.RWMutex{}
		fallbackLocks[name] = mu
	}
	return mu
}

func tryLockFile(file *os.File, exclusive bool) (bool, error) {
	mu := fallbackMutexFor(file.Name())
	var ok bool
	if exclusive {
		ok = mu.TryLock()
	} else {
		ok = mu.TryRLock()
	}
	if ok {
		fallbackLocksMu.Lock()
		fallbackOwned[file] = exclusive
		fallbackLocksMu.Unlock()
	}
	return ok, nil
}

func unlockFile(file *os.File) error {
	mu := fallbackMutexFor(file.Name())
	fallbackLocksMu.Lock()
	exclusive, ok := fallbackOwned[file]
	delete(fallbackOwned, file)
	fallbackLocksMu.Unlock()
	if !ok {
		return nil
	}
	if exclusive {
		mu.Unlock()
	} else {
		mu.RUnlock()
	}
	return nil
}
