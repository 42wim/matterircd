//go:build !cgo

package whatsappclient

import (
	"net/url"
	"path/filepath"

	_ "github.com/ncruces/go-sqlite3/driver" // Register pure-Go/Wasm sqlite3 driver for whatsmeow store.
)

func sqliteDSN(statePath string) string {
	return (&url.URL{
		Scheme: "file",
		Path:   filepath.ToSlash(statePath),
		RawQuery: url.Values{
			"_txlock": {"immediate"},
			"_pragma": {
				"busy_timeout(5000)",
				"foreign_keys(ON)",
				"journal_mode(WAL)",
				"synchronous(NORMAL)",
			},
		}.Encode(),
	}).String()
}
