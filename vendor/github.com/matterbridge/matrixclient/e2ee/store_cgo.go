//go:build cgo

package e2ee

import (
	"net/url"

	"go.mau.fi/util/dbutil"
	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/crypto/cryptohelper"
)

func newCryptoHelper(mc *mautrix.Client, cfg Config) (*cryptohelper.CryptoHelper, error) {
	dsn := sqliteDSN(cfg.DBPath, url.Values{
		"_txlock":       {"immediate"},
		"_busy_timeout": {"5000"},
	})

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
