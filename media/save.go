package media

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const maxCollisionAttempts = 1000

// SaveFile safely writes data inside dir with mode 0600 (creating dir with
// mode 0700 if needed), sanitizing filename and avoiding overwrites or symlink
// races via O_CREATE|O_EXCL.
func SaveFile(dir, filename, contentType string, data []byte) (string, error) {
	trimmedDir := strings.TrimSpace(dir)
	if trimmedDir == "" {
		return "", errors.New("media directory is not configured")
	}

	cleanDir := filepath.Clean(trimmedDir)

	err := os.MkdirAll(cleanDir, 0o700)
	if err != nil {
		return "", fmt.Errorf("create media directory %q: %w", cleanDir, err)
	}

	safeName := SanitizeFilename(filename, contentType)
	ext := filepath.Ext(safeName)
	stem := strings.TrimSuffix(safeName, ext)

	f, fullPath, err := createUniqueFile(cleanDir, stem, ext)
	if err != nil {
		return "", err
	}

	_, writeErr := f.Write(data)
	closeErr := f.Close()

	if writeErr != nil {
		_ = os.Remove(fullPath)

		return "", fmt.Errorf("write attachment %q: %w", fullPath, writeErr)
	}

	if closeErr != nil {
		_ = os.Remove(fullPath)

		return "", fmt.Errorf("close attachment %q: %w", fullPath, closeErr)
	}

	return fullPath, nil
}

func createUniqueFile(cleanDir, stem, ext string) (*os.File, string, error) {
	for i := range maxCollisionAttempts {
		name := stem + ext
		if i > 0 {
			name = fmt.Sprintf("%s-%d%s", stem, i, ext)
		}

		candidate := filepath.Join(cleanDir, name)
		if filepath.Dir(candidate) != cleanDir {
			return nil, "", fmt.Errorf("refusing path outside media directory: %q", name)
		}

		f, err := os.OpenFile(candidate, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err == nil {
			return f, candidate, nil
		}

		if !errors.Is(err, os.ErrExist) {
			return nil, "", fmt.Errorf("create attachment %q: %w", candidate, err)
		}
	}

	var randBuf [6]byte

	_, err := rand.Read(randBuf[:])
	if err != nil {
		return nil, "", fmt.Errorf("generate unique filename suffix: %w", err)
	}

	name := fmt.Sprintf("%s-%s%s", stem, hex.EncodeToString(randBuf[:]), ext)
	candidate := filepath.Join(cleanDir, name)

	if filepath.Dir(candidate) != cleanDir {
		return nil, "", fmt.Errorf("refusing path outside media directory: %q", name)
	}

	f, err := os.OpenFile(candidate, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, "", fmt.Errorf("create attachment %q: %w", candidate, err)
	}

	return f, candidate, nil
}
