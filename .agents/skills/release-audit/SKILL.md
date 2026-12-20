---
name: release-audit
description: >-
  Audit all matterircd changes since the last release tag (excluding third-party
  vendor/ except vendor/github.com/matterbridge/*) in preparation for the next
  release. Use this skill when the user invokes /release-audit (for example,
  "/release-audit" or "/release-audit v0.36.0") or asks for a pre-release audit
  to find blockers, major bugs, regressions, and release-readiness gaps before
  tagging a new version.
---

# Pre-Release Audit

Structured, read-only release-readiness audit of everything changed since the
previous release tag across `42wim/matterircd` and its vendored
`vendor/github.com/matterbridge/*` chat protocol clients. Follow all review
tone, check, naming (`mm-go-irckit`), and access rules in `AGENTS.md`.

## Guardrails

- **Strictly read-only:** Never edit repository files, commit, push, or tag
  during the audit. Keep the working tree clean and begin implementing fixes
  only after the user approves.
- **Respect workspace boundaries:** Never inspect `~/go/pkg`; always audit the
  vendored client sources under `vendor/github.com/matterbridge/*`. Store
  temporary diff slices only in the conversation scratch directory.
- **Verify before reporting:** Never report a Blocker or Major from a diff
  snippet alone—read the live surrounding code on disk first to confirm line
  numbers, callers, lock ordering, nil invariants, and vendor contracts.

## Supported Inputs

- Default (no arguments): latest release tag (`git describe --tags --abbrev=0`)
  through `HEAD`
- Explicit baseline tag or range: `v0.36.0` or `v0.36.0...master`
- Optional target release version (e.g., `v0.37.0`) for pre-tag version checks

## Workflow

1. **Establish baseline and enumerate changed files:**
   - Resolve the baseline tag (`git describe --tags --abbrev=0` if omitted) and
     verify the branch state (`git status -sb`, `git log --oneline <tag>...HEAD`).
   - Collect the exact changed-file list excluding third-party `vendor/` while
     **keeping** `vendor/github.com/matterbridge/*`:
     ```bash
     git diff --name-only <tag>...HEAD \
       | awk '!/^vendor\// || /^vendor\/github\.com\/matterbridge\//'
     ```
     *(Do not combine `':!vendor/'` with `'vendor/github.com/matterbridge/'` in
     a single `git diff` pathspec—the negative pathspec overrides the positive
     one.)*
   - Verify the two locally patched vendor files are intact
     (`vendor/github.com/alecthomas/chroma/v2/formatters/mirc.go` and
     `vendor/github.com/sorcix/irc/message.go`).

2. **Slice diffs by subsystem and review in parallel:**
   - Write per-subsystem diff patches into `<scratch_dir>/` covering 100% of
     the enumerated files, typically grouped as:
     1. `mm-go-irckit` core commands, parsers, short IDs, formatting, and AI
     2. `mm-go-irckit` server, user, login/logout/session lifecycle, and services
     3. Existing bridges (`bridge/mattermost`, `bridge/matrix`, `bridge/slack`,
        `bridge/msteams`, `bridge/googlechat`, `bridge/rocketchat`,
        `bridge/mastodon`) + their `vendor/github.com/matterbridge/*` clients
     4. Newly added or heavily refactored bridges + clients (e.g.,
        `bridge/signal` + `signalclient`, `bridge/whatsapp` + `whatsappclient`)
     5. `main.go`, `config/`, `matterircd.toml.example`, `ai/`, `utils/`,
        `Makefile`, `.goreleaser.yml`, and scripts/tooling
   - Fan out read-only `research` subagents across the slices in parallel so
     every changed line is audited without context truncation.
   - Instruct each subagent to check `AGENTS.md` (`## What to Always Check`,
     `## Bridge Consistency`, `## Matrix / Mattermost Consistency`) plus:
     - Login/logout/bridge-switch/disconnect lifecycle races, lock ordering,
       and goroutine leaks
     - `ErrAuthExpired` handling, reconnect storms, and session teardown
     - Config parity between `config/config.go` (`applyIncludeConfigs`, global
       vs per-bridge overrides, live reload) and `matterircd.toml.example`
     - Cross-platform edge cases (Windows ACLs/paths, POSIX SQLite `fcntl` WAL
       locks, CGO vs pure-Go store flags, build-tag guards like `noai` and
       `signal`)
     - Protocol fidelity and unintended interactions with existing defaults
       (e.g., `ShortenThreadID = 0`, `s/old/new/` messages, `SUMMARIZE` targets)

3. **Verify candidate findings against live source:**
   - Read the live files on disk around every candidate Blocker and Major to
     confirm it is a genuine bug, eliminate false positives, and verify exact
     line ranges.
   - Confirm originating PR numbers with `git log -n 2 -L <start>,<end>:<file>`
     when citing PRs (referenced bare without backticks, e.g., #1251 or
     matterbridge/matterclient#180).

4. **Run release-readiness verification checks:**
   - **Tests & static analysis:**
     ```bash
     go test -race -count=1 ./...
     go test -tags noai -count=1 ./mm-go-irckit
     golangci-lint run
     go vet -tags signal ./bridge/signal
     ```
     *(If native `-lsignal_ffi` is not installed locally, `go test -tags signal`
     cannot link; use `go vet -tags signal ./bridge/signal` and note the link
     limitation in the report.)*
   - **`.goreleaser.yml` build check (Linux `amd64` + `arm64`):**
     Inspect `.goreleaser.yml` and compile only the primary Linux release
     targets (`-trimpath -tags=goolm -o /dev/null .`):
     ```bash
     GOOS=linux GOARCH=amd64 CGO_ENABLED=1 go build -trimpath -tags=goolm -o /dev/null .
     GOOS=linux GOARCH=arm64 CGO_ENABLED=1 CC=aarch64-linux-gnu-gcc go build -trimpath -tags=goolm -o /dev/null .
     ```
     *(If `aarch64-linux-gnu-gcc` is not installed locally, fall back to
     `GOOS=linux GOARCH=arm64 CGO_ENABLED=0` and note the skipped cross-CGO
     target. Skip `linux/arm`, `linux/386`, `darwin/*`, `windows/*`, and
     `*bsd`/`dragonfly` targets to avoid unnecessary CPU time.)*
   - **Pre-tag version metadata:**
     Check `version` in `main.go` against `.goreleaser.yml` `ldflags` (which
     only injects `main.githash`, so `main.go`'s `version` string must be
     bumped from `X.Y.Z-dev` to `X.Y.Z` before tagging).

5. **Present the audit report:**
   - Lead with a clear release-readiness verdict (**Ready** or **Not Ready**
     with Blocker/Major counts) and a **Pre-Tag Checklist** (`main.go` version
     bump, vendor patch check, build/test matrix summary).
   - List findings strictly by severity:
     - **Blockers (B1, B2, ...)** — must fix before tagging
     - **Majors (#1, #2, ...)** — split cleanly into **`matterircd` core /
       config / bridges** vs **vendored `vendor/github.com/matterbridge/*`
       clients** (so upstream PRs + `make updatedeps` can be planned separately)
     - **Minors / Notes** (optional, brief)
   - For every finding, provide:
     - Clickable `file://` link with exact line range
     - Concrete failure scenario (why it panics, deadlocks, corrupts data,
       races, or regresses users)
     - Concise fix direction
   - Close with a **Recommended Fix Order** (grouping closely related items
     into clean PRs: `mm-go-irckit` fixes -> bridge & config fixes -> upstream
     `matterbridge/*` client PRs + `make updatedeps` -> version bump) and ask
     which item or group to start on.
