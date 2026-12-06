package whatsappclient

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// activeStateLocks prevents two goroutines in the same process from opening the
// same WhatsApp SQLite device store simultaneously and corrupting Signal-protocol state.
var (
	activeStateMu    sync.Mutex
	activeStateLocks = make(map[string]struct{})
)

type sessionLock struct {
	cleanPath   string
	lockFile    *os.File
	releaseOnce sync.Once
}

func resolveCanonicalStatePath(statePath string) (string, error) {
	absPath, err := filepath.Abs(statePath)
	if err != nil {
		return "", fmt.Errorf("whatsappclient: resolve state path: %w", err)
	}

	resolved, err := filepath.EvalSymlinks(absPath)
	if err == nil {
		return resolved, nil
	}

	dirResolved, dirErr := filepath.EvalSymlinks(filepath.Dir(absPath))
	if dirErr == nil {
		return filepath.Join(dirResolved, filepath.Base(absPath)), nil
	}

	return absPath, nil
}

func acquireSessionLock(statePath, accountKey string) (*sessionLock, error) {
	absPath, err := resolveCanonicalStatePath(statePath)
	if err != nil {
		return nil, err
	}

	lockKey := absPath + ":" + accountKey

	activeStateMu.Lock()
	if _, exists := activeStateLocks[lockKey]; exists {
		activeStateMu.Unlock()

		return nil, ErrSessionLocked
	}

	activeStateLocks[lockKey] = struct{}{}
	activeStateMu.Unlock()

	lockPath := absPath + "." + sanitizeLockKey(accountKey) + ".lock"

	dir := filepath.Dir(lockPath)
	if dir != "" {
		mkdirErr := os.MkdirAll(dir, 0o700)
		if mkdirErr != nil {
			releaseInProcessLock(lockKey)

			return nil, fmt.Errorf("whatsappclient: create state directory: %w", mkdirErr)
		}
	}

	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		releaseInProcessLock(lockKey)

		return nil, fmt.Errorf("whatsappclient: open lock file: %w", err)
	}

	err = flockExclusiveNonBlocking(f)
	if err != nil {
		_ = f.Close()

		releaseInProcessLock(lockKey)

		return nil, ErrSessionLocked
	}

	return &sessionLock{
		cleanPath: lockKey,
		lockFile:  f,
	}, nil
}

func sanitizeLockKey(key string) string {
	var b strings.Builder

	for i := range len(key) {
		c := key[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' {
			b.WriteByte(c)
		}
	}

	if b.Len() == 0 {
		return "default"
	}

	return b.String()
}

func (l *sessionLock) Release() {
	if l == nil {
		return
	}

	l.releaseOnce.Do(func() {
		if l.lockFile != nil {
			_ = flockUnlock(l.lockFile)
			_ = l.lockFile.Close()
			l.lockFile = nil
		}

		releaseInProcessLock(l.cleanPath)
	})
}

func releaseInProcessLock(lockKey string) {
	activeStateMu.Lock()
	delete(activeStateLocks, lockKey)
	activeStateMu.Unlock()
}
