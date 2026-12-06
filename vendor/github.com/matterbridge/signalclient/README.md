# signalclient

A Signal client library for Go used by `matterircd` (and usable by `matterbridge`), modeled on `matterclient` and `matrixclient`.

`signalclient` wraps `go.mau.fi/mautrix-signal/pkg/signalmeow` behind an opt-in `//go:build signal` build tag so consumers can keep default builds pure-Go and CGO-free.

> **License Notice (AGPL-3.0):** Because `signalmeow` and `signalapp/libsignal` are licensed under AGPL-3.0, this library and any binary compiled with `-tags signal` are governed by AGPL-3.0.

## Building `libsignal_ffi.a`

`build-libsignal.sh` reads the exact `libsignal` version pinned by `mautrix-signal` and caches the compiled static archive locally (never committed to git):

```sh
# Build libsignal_ffi.a for the host OS/arch/libc (requires Rust/cargo, clang, cmake, protoc, g++, zlib-dev)
sh build-libsignal.sh build

# Print the directory containing the cached libsignal_ffi.a for LIBRARY_PATH
LIBRARY_PATH="$(sh build-libsignal.sh path)" CGO_ENABLED=1 go build -tags signal ./...
```
