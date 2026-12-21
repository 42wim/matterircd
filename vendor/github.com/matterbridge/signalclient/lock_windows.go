//go:build signal && windows

package signalclient

import (
	"os"

	"golang.org/x/sys/windows"
)

func flockExclusiveNonBlocking(f *os.File) error {
	var ol windows.Overlapped

	return windows.LockFileEx(
		windows.Handle(f.Fd()),
		windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY,
		0,
		1,
		0,
		&ol,
	)
}

func flockUnlock(f *os.File) error {
	var ol windows.Overlapped

	return windows.UnlockFileEx(windows.Handle(f.Fd()), 0, 1, 0, &ol)
}
