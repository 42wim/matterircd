//go:build cgo

package e2ee

import (
	"net/url"
	"path/filepath"

	"go.mau.fi/util/dbutil"
	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/crypto/cryptohelper"
)

func newCryptoHelper(mc *mautrix.Client, cfg Config) (*cryptohelper.CryptoHelper, error) {
	dsn := (&url.URL{
		Scheme: "file",
		Path:   filepath.ToSlash(cfg.DBPath),
		RawQuery: url.Values{
			"_txlock":       {"immediate"},
			"_busy_timeout": {"5000"},
		}.Encode(),
	}).String()

	db, err := dbutil.NewWithDialect(dsn, "sqlite3-fk-wal")
	if err != nil {
		return nil, err
	}

	db.RawDB.SetMaxOpenConns(1)

	ch, err := cryptohelper.NewCryptoHelper(mc, cfg.PickleKey, db)
	if err != nil {
		_ = db.Close()

		return nil, err
	}

	return ch, nil
}
