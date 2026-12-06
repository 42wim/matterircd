# whatsappclient

A WhatsApp client library for Go used by `matterircd` (and usable by `matterbridge`), modeled on `matterclient`, `matrixclient`, and `signalclient`.

`whatsappclient` wraps [`go.mau.fi/whatsmeow`](https://go.mau.fi/whatsmeow) (pure Go, MPL-2.0) and compiles with both `CGO_ENABLED=1` (using `github.com/mattn/go-sqlite3`) and `CGO_ENABLED=0` (using `github.com/ncruces/go-sqlite3`).

## Features (Phase 1)

- **Secondary-device linking:** QR code provisioning (`Link`) and 8-digit phone-number pairing codes (`LinkWithPhone`).
- **Session & state safety:** SQLite device store (`0600` permissions, `PRAGMA foreign_keys=ON`, WAL), per-account salted PBKDF2-SHA256 login password verification (`whatsappclient_auth`), and cross-platform per-`(StatePath, JID)` exclusive session locks (`unix.Flock` on Unix, `windows.LockFileEx` on Windows).
- **Identity & caches:** LID (`@lid`) ↔ Phone Number (`@s.whatsapp.net`) canonicalization, `UsersCache` for contacts and groups, silent `HistorySync` pushname hydration, and bounded LRU caches for own-echo suppression and message lookups.
- **Messaging:** Plain-text DM and group messaging, Note-to-Self detection, metadata-only attachment extraction, and `matterclient`-compatible structured logging (`SetLogLevel` / `SetLogAPICalls`).
