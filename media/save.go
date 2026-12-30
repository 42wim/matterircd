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
// mode 0700 if needed), pinning dir via os.OpenRoot, sanitizing filename,
// publishing atomically via a temporary file + hard link, and avoiding
// overwrites or symlink races.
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

	root, err := os.OpenRoot(cleanDir)
	if err != nil {
		return "", fmt.Errorf("open media directory %q: %w", cleanDir, err)
	}
	defer root.Close()

	safeName := SanitizeFilename(filename, contentType)
	stem, ext := splitSanitizedExt(safeName)

	tmpName, err := writeTempFile(root, data)
	if err != nil {
		return "", err
	}
	defer func() { _ = root.Remove(tmpName) }()

	name, linkUnsupported, err := linkUniqueFile(root, tmpName, stem, ext)
	if err == nil {
		return filepath.Join(cleanDir, name), nil
	}

	if !linkUnsupported {
		return "", err
	}

	// Fallback for filesystems that do not support hard links (e.g., FAT32/exFAT).
	_ = root.Remove(tmpName)

	name, err = writeUniqueFileDirect(root, stem, ext, data)
	if err != nil {
		return "", err
	}

	return filepath.Join(cleanDir, name), nil
}

func isSafeLeafName(name string) bool {
	return name != "" && name != "." && name != ".." && !strings.ContainsAny(name, "/\\")
}

func randomHexSuffix(nBytes int) (string, error) {
	buf := make([]byte, nBytes)

	_, err := rand.Read(buf)
	if err != nil {
		return "", fmt.Errorf("generate unique filename suffix: %w", err)
	}

	return hex.EncodeToString(buf), nil
}

func writeTempFile(root *os.Root, data []byte) (string, error) {
	suffix, err := randomHexSuffix(12)
	if err != nil {
		return "", err
	}

	tmpName := ".matterircd-tmp-" + suffix

	f, err := root.OpenFile(tmpName, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", fmt.Errorf("create temp attachment %q: %w", tmpName, err)
	}

	_, writeErr := f.Write(data)
	closeErr := f.Close()

	if writeErr != nil {
		_ = root.Remove(tmpName)

		return "", fmt.Errorf("write attachment %q: %w", tmpName, writeErr)
	}

	if closeErr != nil {
		_ = root.Remove(tmpName)

		return "", fmt.Errorf("close attachment %q: %w", tmpName, closeErr)
	}

	return tmpName, nil
}

func isHardLinkUnsupported(err error) bool {
	return errors.Is(err, errors.ErrUnsupported) || errors.Is(err, os.ErrPermission)
}

func linkUniqueFile(root *os.Root, tmpName, stem, ext string) (string, bool, error) {
	for i := range maxCollisionAttempts {
		name := stem + ext
		if i > 0 {
			name = fmt.Sprintf("%s-%d%s", stem, i, ext)
		}

		if !isSafeLeafName(name) {
			return "", false, fmt.Errorf("refusing path outside media directory: %q", name)
		}

		err := root.Link(tmpName, name)
		if err == nil {
			return name, false, nil
		}

		if errors.Is(err, os.ErrExist) {
			continue
		}

		if isHardLinkUnsupported(err) {
			return "", true, err
		}

		return "", false, fmt.Errorf("link attachment %q: %w", name, err)
	}

	suffix, err := randomHexSuffix(6)
	if err != nil {
		return "", false, err
	}

	name := fmt.Sprintf("%s-%s%s", stem, suffix, ext)
	if !isSafeLeafName(name) {
		return "", false, fmt.Errorf("refusing path outside media directory: %q", name)
	}

	err = root.Link(tmpName, name)
	if err != nil {
		if isHardLinkUnsupported(err) {
			return "", true, err
		}

		return "", false, fmt.Errorf("link attachment %q: %w", name, err)
	}

	return name, false, nil
}

func writeUniqueFileDirect(root *os.Root, stem, ext string, data []byte) (string, error) {
	f, name, err := createUniqueFileInRoot(root, stem, ext)
	if err != nil {
		return "", err
	}

	_, writeErr := f.Write(data)
	closeErr := f.Close()

	if writeErr != nil {
		_ = root.Remove(name)

		return "", fmt.Errorf("write attachment %q: %w", name, writeErr)
	}

	if closeErr != nil {
		_ = root.Remove(name)

		return "", fmt.Errorf("close attachment %q: %w", name, closeErr)
	}

	return name, nil
}

func createUniqueFileInRoot(root *os.Root, stem, ext string) (*os.File, string, error) {
	for i := range maxCollisionAttempts {
		name := stem + ext
		if i > 0 {
			name = fmt.Sprintf("%s-%d%s", stem, i, ext)
		}

		if !isSafeLeafName(name) {
			return nil, "", fmt.Errorf("refusing path outside media directory: %q", name)
		}

		f, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err == nil {
			return f, name, nil
		}

		if !errors.Is(err, os.ErrExist) {
			return nil, "", fmt.Errorf("create attachment %q: %w", name, err)
		}
	}

	suffix, err := randomHexSuffix(6)
	if err != nil {
		return nil, "", err
	}

	name := fmt.Sprintf("%s-%s%s", stem, suffix, ext)
	if !isSafeLeafName(name) {
		return nil, "", fmt.Errorf("refusing path outside media directory: %q", name)
	}

	f, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, "", fmt.Errorf("create attachment %q: %w", name, err)
	}

	return f, name, nil
}
