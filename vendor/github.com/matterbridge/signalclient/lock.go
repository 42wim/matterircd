//go:build signal

package signalclient

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"syscall"
)

// activeStateLocks prevents two goroutines in the same process from opening the
// same Signal SQLite device store simultaneously and corrupting Double Ratchet state.
var (
	activeStateMu    sync.Mutex
	activeStateLocks = make(map[string]struct{})
)

type sessionLock struct {
	cleanPath string
	lockFile  *os.File
}

func acquireSessionLock(statePath string) (*sessionLock, error) {
	absPath, err := filepath.Abs(statePath)
	if err != nil {
		return nil, fmt.Errorf("signalclient: resolve state path: %w", err)
	}

	activeStateMu.Lock()
	if _, exists := activeStateLocks[absPath]; exists {
		activeStateMu.Unlock()

		return nil, ErrSessionLocked
	}

	activeStateLocks[absPath] = struct{}{}
	activeStateMu.Unlock()

	lockPath := absPath + ".lock"

	dir := filepath.Dir(lockPath)
	if dir != "" {
		mkdirErr := os.MkdirAll(dir, 0o700)
		if mkdirErr != nil {
			releaseInProcessLock(absPath)

			return nil, fmt.Errorf("signalclient: create state directory: %w", mkdirErr)
		}
	}

	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		releaseInProcessLock(absPath)

		return nil, fmt.Errorf("signalclient: open lock file: %w", err)
	}

	err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if err != nil {
		_ = f.Close()
		releaseInProcessLock(absPath)

		return nil, ErrSessionLocked
	}

	return &sessionLock{
		cleanPath: absPath,
		lockFile:  f,
	}, nil
}

func (l *sessionLock) Release() {
	if l == nil {
		return
	}

	if l.lockFile != nil {
		_ = syscall.Flock(int(l.lockFile.Fd()), syscall.LOCK_UN)
		_ = l.lockFile.Close()
		l.lockFile = nil
	}

	releaseInProcessLock(l.cleanPath)
}

func releaseInProcessLock(absPath string) {
	activeStateMu.Lock()
	delete(activeStateLocks, absPath)
	activeStateMu.Unlock()
}
