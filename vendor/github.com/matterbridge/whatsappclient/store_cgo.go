//go:build cgo

package whatsappclient

import (
	"net/url"
	"path/filepath"

	_ "github.com/mattn/go-sqlite3" // Register cgo sqlite3 driver for whatsmeow store.
)

func sqliteDSN(statePath string) string {
	absPath, err := filepath.Abs(statePath)
	if err == nil {
		statePath = absPath
	}

	return (&url.URL{
		Scheme:   "file",
		OmitHost: true,
		Path:     filepath.ToSlash(statePath),
		RawQuery: url.Values{
			"_foreign_keys": {"on"},
			"_busy_timeout": {"5000"},
			"_journal_mode": {"WAL"},
			"_synchronous":  {"normal"},
			"_txlock":       {"immediate"},
		}.Encode(),
	}).String()
}
