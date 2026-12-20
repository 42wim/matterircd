package e2ee

import (
	"net/url"
	"path/filepath"
)

func sqliteDSN(dbPath string, query url.Values) string {
	absPath, err := filepath.Abs(dbPath)
	if err == nil {
		dbPath = absPath
	}

	return (&url.URL{
		Scheme:   "file",
		OmitHost: true,
		Path:     filepath.ToSlash(dbPath),
		RawQuery: query.Encode(),
	}).String()
}
