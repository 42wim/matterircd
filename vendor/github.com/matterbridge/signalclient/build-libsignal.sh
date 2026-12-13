#!/bin/sh
# build-libsignal.sh — build, fetch, or locate libsignal_ffi.a matching the
# exact signalapp/libsignal tag pinned by go.mau.fi/mautrix-signal.
#
# Usage:
#   sh build-libsignal.sh build   # Compile libsignal_ffi.a from source into cache
#   sh build-libsignal.sh fetch   # Download prebuilt libsignal_ffi.a from GitHub Releases
#   sh build-libsignal.sh path    # Verify cache matches pinned version and print LIBRARY_PATH dir
#   sh build-libsignal.sh version # Print the pinned signalapp/libsignal version tag
set -eu

CMD="${1:-path}"

find_version_file() {
	for candidate in \
		"vendor/go.mau.fi/mautrix-signal/pkg/libsignalgo/signalversion/version.go" \
		"../../../go.mau.fi/mautrix-signal/pkg/libsignalgo/signalversion/version.go"
	do
		if [ -f "$candidate" ]; then
			printf '%s\n' "$candidate"
			return 0
		fi
	done

	if command -v go >/dev/null 2>&1; then
		mod_dir="$(go list -mod=readonly -m -f '{{.Dir}}' go.mau.fi/mautrix-signal 2>/dev/null || true)"
		if [ -n "$mod_dir" ] && [ -f "$mod_dir/pkg/libsignalgo/signalversion/version.go" ]; then
			printf '%s\n' "$mod_dir/pkg/libsignalgo/signalversion/version.go"
			return 0
		fi
	fi

	return 1
}

VERSION_FILE="$(find_version_file)" || {
	echo "build-libsignal.sh: unable to locate mautrix-signal signalversion/version.go" >&2
	exit 1
}

LIBSIGNAL_VERSION="$(sed -n 's/^const Version = "\([^"]*\)"/\1/p' "$VERSION_FILE")"
if [ -z "$LIBSIGNAL_VERSION" ]; then
	echo "build-libsignal.sh: failed to parse Version from $VERSION_FILE" >&2
	exit 1
fi

if [ "$CMD" = "version" ]; then
	printf '%s\n' "$LIBSIGNAL_VERSION"
	exit 0
fi

OS="$(uname -s | tr '[:upper:]' '[:lower:]')"
ARCH="$(uname -m)"
case "$ARCH" in
	x86_64|amd64) ARCH="amd64" ;;
	aarch64|arm64) ARCH="arm64" ;;
esac

LIBC="unknown"
if [ "$OS" = "linux" ]; then
	if ldd --version 2>&1 | grep -qi musl; then
		LIBC="musl"
	else
		LIBC="glibc"
	fi
elif [ "$OS" = "darwin" ]; then
	LIBC="darwin"
fi

CACHE_BASE="${SIGNALCLIENT_LIBSIGNAL_DIR:-${XDG_CACHE_HOME:-$HOME/.cache}/signalclient}"
CACHE_DIR="${CACHE_BASE}/libsignal-${LIBSIGNAL_VERSION}-${OS}-${ARCH}-${LIBC}"
ARCHIVE="${CACHE_DIR}/libsignal_ffi.a"
STAMP="${CACHE_DIR}/.version"

case "$CMD" in
	path)
		if [ ! -f "$ARCHIVE" ] || [ ! -f "$STAMP" ] || [ "$(cat "$STAMP")" != "$LIBSIGNAL_VERSION" ]; then
			echo "build-libsignal.sh: libsignal_ffi.a (${LIBSIGNAL_VERSION} for ${OS}-${ARCH}-${LIBC}) not found in ${CACHE_DIR}" >&2
			echo "Run: make libsignal   (or: sh $0 build)" >&2
			exit 1
		fi
		printf '%s\n' "$CACHE_DIR"
		;;

	build)
		for tool in git cargo; do
			if ! command -v "$tool" >/dev/null 2>&1; then
				echo "build-libsignal.sh: required tool '$tool' not found in PATH" >&2
				exit 1
			fi
		done

		if [ -f "$ARCHIVE" ] && [ -f "$STAMP" ] && [ "$(cat "$STAMP")" = "$LIBSIGNAL_VERSION" ]; then
			echo "build-libsignal.sh: libsignal_ffi.a ${LIBSIGNAL_VERSION} already cached at ${ARCHIVE}" >&2
			printf '%s\n' "$CACHE_DIR"
			exit 0
		fi

		WORK_DIR="$(mktemp -d "${TMPDIR:-/tmp}/libsignal-build.XXXXXX")"
		trap 'rm -rf "$WORK_DIR"' EXIT

		echo "build-libsignal.sh: cloning signalapp/libsignal@${LIBSIGNAL_VERSION}..." >&2
		git clone --depth 1 --branch "$LIBSIGNAL_VERSION" https://github.com/signalapp/libsignal.git "$WORK_DIR/libsignal" >&2

		echo "build-libsignal.sh: building libsignal-ffi (release) for ${OS}-${ARCH}-${LIBC}..." >&2
		(
			cd "$WORK_DIR/libsignal"
			export CARGO_PROFILE_RELEASE_OPT_LEVEL=3
			export CARGO_PROFILE_RELEASE_LTO=fat
			export CARGO_PROFILE_RELEASE_CODEGEN_UNITS=1
			export CARGO_PROFILE_RELEASE_DEBUG=0
			if [ "$LIBC" = "musl" ]; then
				RUSTFLAGS="-Ctarget-feature=-crt-static${RUSTFLAGS:+ $RUSTFLAGS}" RUSTC_WRAPPER="" cargo build -p libsignal-ffi --release >&2
			else
				RUSTC_WRAPPER="" cargo build -p libsignal-ffi --release >&2
			fi
		)

		mkdir -p "$CACHE_DIR"
		cp "$WORK_DIR/libsignal/target/release/libsignal_ffi.a" "$ARCHIVE"
		printf '%s\n' "$LIBSIGNAL_VERSION" > "$STAMP"

		echo "build-libsignal.sh: cached ${ARCHIVE}" >&2
		printf '%s\n' "$CACHE_DIR"
		;;

	fetch)
		REPO="${SIGNALCLIENT_RELEASE_REPO:-matterbridge/signalclient}"
		ASSET="libsignal_ffi-${LIBSIGNAL_VERSION}-${OS}-${ARCH}-${LIBC}.a"
		URL="https://github.com/${REPO}/releases/download/libsignal-${LIBSIGNAL_VERSION}/${ASSET}"

		mkdir -p "$CACHE_DIR"
		echo "build-libsignal.sh: fetching ${URL}..." >&2
		curl -fsSL -o "${ARCHIVE}.tmp" "$URL"
		mv "${ARCHIVE}.tmp" "$ARCHIVE"
		printf '%s\n' "$LIBSIGNAL_VERSION" > "$STAMP"

		echo "build-libsignal.sh: cached ${ARCHIVE}" >&2
		printf '%s\n' "$CACHE_DIR"
		;;

	*)
		echo "Usage: $0 {build|fetch|path|version}" >&2
		exit 2
		;;
esac
