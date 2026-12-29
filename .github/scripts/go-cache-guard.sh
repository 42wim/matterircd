#!/usr/bin/env bash
# Shared 1.5x self-healing Go cache guard for GitHub Actions workflows.
#
# Usage (executable or sourced):
#   .github/scripts/go-cache-guard.sh prune <label> <dir>...
#   .github/scripts/go-cache-guard.sh update <label> <dir>... -- <rebuild-cmd> [args...]
#
# When sourced, callers may invoke go_cache_prune / go_cache_update directly
# (allowing bash functions such as run_builds to be passed as <rebuild-cmd>).

_go_cache_size() {
	local total=0 d s
	for d in "$@"; do
		if [ -d "$d" ]; then
			s=$(du -sb "$d" | cut -f1)
			total=$((total + s))
		fi
	done
	echo "$total"
}

go_cache_prune() {
	local label="$1"
	shift

	local baseline="${GO_CACHE_BASELINE:-$HOME/.cache/go-build-baseline}"
	if [ ! -f "$baseline" ]; then
		return 0
	fi

	local base cur
	base=$(cat "$baseline")
	cur=$(_go_cache_size "$@")
	if [[ "$base" =~ ^[0-9]+$ ]] && [ "$base" -gt 0 ] && [ "$cur" -gt $((base * 3 / 2)) ]; then
		echo "$label ($cur B) exceeded 1.5x baseline ($base B); clearing for fresh rebuild."
		rm -rf "$@" "$baseline"
	fi
}

go_cache_update() {
	local label="$1"
	shift

	local dirs=()
	while [ "$#" -gt 0 ] && [ "$1" != "--" ]; do
		dirs+=("$1")
		shift
	done
	if [ "$#" -eq 0 ] || [ "$1" != "--" ]; then
		echo "go-cache-guard: missing '-- <rebuild-cmd>' separator" >&2
		return 2
	fi
	shift
	if [ "$#" -eq 0 ]; then
		echo "go-cache-guard: missing rebuild command after '--'" >&2
		return 2
	fi

	local baseline="${GO_CACHE_BASELINE:-$HOME/.cache/go-build-baseline}"
	local cur base
	mkdir -p "$(dirname "$baseline")"
	cur=$(_go_cache_size "${dirs[@]}")
	if [ "$cur" -eq 0 ]; then
		return 0
	fi

	if [ -f "$baseline" ]; then
		base=$(cat "$baseline")
		if [[ "$base" =~ ^[0-9]+$ ]] && [ "$base" -gt 0 ] && [ "$cur" -gt $((base * 3 / 2)) ] && command -v "$1" >/dev/null 2>&1; then
			echo "$label ($cur B) exceeded 1.5x baseline ($base B) after step; rebuilding fresh cache."
			rm -rf "${dirs[@]}" "$baseline"
			"$@"
			cur=$(_go_cache_size "${dirs[@]}")
			echo "$cur" > "$baseline"
		fi
	else
		echo "$cur" > "$baseline"
	fi
}

if [[ "${BASH_SOURCE[0]}" == "$0" ]]; then
	set -euo pipefail
	cmd="${1:-}"
	if [ -z "$cmd" ]; then
		echo "Usage: $0 {prune|update} ..." >&2
		exit 2
	fi
	shift
	case "$cmd" in
		prune) go_cache_prune "$@" ;;
		update) go_cache_update "$@" ;;
		*)
			echo "go-cache-guard: unknown subcommand '$cmd'" >&2
			exit 2
			;;
	esac
fi
