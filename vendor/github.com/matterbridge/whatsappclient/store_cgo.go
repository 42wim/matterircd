//go:build cgo

package whatsappclient

import (
	"fmt"
	"path/filepath"

	_ "github.com/mattn/go-sqlite3" // Register cgo sqlite3 driver for whatsmeow store.
)

func sqliteDSN(statePath string) string {
	return fmt.Sprintf("file:%s?_foreign_keys=on&_busy_timeout=5000&_journal_mode=WAL", filepath.ToSlash(statePath))
}
