//go:build !windows

package whatsappclient

import (
	"fmt"
	"os"
)

func restrictDirPerms(dir string) error {
	err := os.MkdirAll(dir, 0o700)
	if err != nil {
		return fmt.Errorf("whatsappclient: create state directory: %w", err)
	}

	return nil
}

func restrictFilePerms(path string) error {
	err := os.Chmod(path, 0o600)
	if err != nil {
		return fmt.Errorf("whatsappclient: chmod %s: %w", path, err)
	}

	return nil
}
