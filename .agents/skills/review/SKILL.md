---
name: review
description: >-
  Review existing GitHub pull requests (single PRs, URLs, PR ranges, or upstream
  matterbridge/* client PRs) for bugs, races, deadlocks, regressions, protocol
  issues, memory allocations, and test gaps. Use this skill when the user
  invokes /review (for example, "/review #1234" or "/review #1259..#1277") or
  asks to review one or more GitHub PRs in matterircd or its vendored
  matterbridge/* dependencies.
---

# Reviewing GitHub Pull Requests

Structured, read-only review workflow for existing pull requests in
`42wim/matterircd` and `matterbridge/*` client repositories. Follow all review
tone, check, naming (`mm-go-irckit`), and access rules in `AGENTS.md`.

## Guardrails

- **Strictly read-only:** Never edit repository files, commit, push, rebase, or
  post/edit GitHub PR comments or reviews unless the user explicitly asks.
- **Use `gh`, not `curl` or Python:** Fetch PR metadata, diffs, and review
  comments with `gh pr view`, `gh pr diff`, or read-only `gh api` queries.
- **Respect workspace boundaries:** Never inspect `~/go/pkg`; check vendored
  sources under `vendor/*`. Store temporary diff slices only in the
  conversation scratch directory.

## Supported Inputs

- Single PR: `#1234`, `1234`, or full GitHub PR URL
- Upstream client PR: `matterbridge/<repo>#123` (or URL)
- PR range: `#1259` through `#1277` (or `#1259..#1277`)

## Workflow

1. **Resolve PR metadata and diff:**
   - For a single PR (use `--repo matterbridge/<repo>` for upstream clients):
     ```bash
     gh pr view <num> --repo <owner/repo> \
       --json number,title,body,state,author,baseRefName,headRefName,mergeCommit,files,reviews,comments,url
     gh pr diff <num> --repo <owner/repo>
     ```
     Fetch inline review comments via read-only
     `gh api repos/<owner/repo>/pulls/<num>/comments` when reviewing an open or
     previously reviewed PR.
   - For a merged PR range on `master`, resolve each PR's merge commit with
     `gh pr list` / `gh pr view` and diff `<commit-before-first>..<last-commit>`
     locally with `git diff`.

2. **Read every changed line:**
   - Do not skip tests or vendored files.
   - For large diffs (roughly 2,000+ lines) or multi-PR ranges, write subsystem
     diff slices into `<scratch_dir>/` (e.g., `mm-go-irckit` + `main.go`,
     `bridge/mattermost` + `matterclient`, other bridges + vendored clients,
     `utils/` + Chroma + tooling) and review them in parallel with read-only
     `research` subagents. Verify every changed file is covered.

3. **Verify against live source and vendor code:**
   - Read surrounding lines of each flagged location on disk (or via `git show`
     for unmerged/upstream PRs) so line numbers, lock ordering, callers, nil
     invariants, and vendor library contracts are verified before reporting.
   - For multi-PR ranges, confirm PR attribution with `git log -n 2 -L <start>,<end>:<file>`
     rather than guessing.
   - Watch for build-tagged packages (e.g., `bridge/signal` uses
     `//go:build signal`, so `go test ./...` reports `[no test files]`).
   - **Check zero-allocation / single-allocation discipline:** Audit hot paths
     (networking and HTTP transports, WebSocket/stream event handlers, line
     parsers, slice/string transformations, formatters, and disabled
     debug/trace/redaction paths) against `AGENTS.md`'s zero-allocation (or
     single-allocation) target. Specifically look for:
     - Eager argument evaluation, lock acquisition, or `...any` varargs boxing on
       unguarded `Debugf`/`Tracef`/`Warnf` calls before `IsLevelEnabled`
     - Unnecessary `string`/`[]byte` round-trip copies, `strings.SplitN` where
       `strings.Cut` suffices, or `url.Parse` / `fmt.Sprintf` / multi-step string
       concatenation where slicing, a stack `[N]byte` buffer, or a pre-sized
       `strings.Builder` achieves 0–1 allocations
     - Unnecessary full-struct JSON unmarshaling or repeated map/slice
       allocations inside loops or per-message/per-request paths

4. **Run read-only verification checks (when applicable):**
   - For checked-out `matterircd` PRs/ranges:
     ```bash
     go test -race ./...
     golangci-lint run
     go vet -tags signal ./bridge/signal
     ```
   - For hot-path or allocation-sensitive changes, also verify escape behavior
     or allocations read-only with `go build -gcflags="-m" ./<pkg>` (and
     `go test -run='^$' -bench=<Pattern> -benchmem ./<pkg>` when benchmarks
     exist).
   - Skip checks that are inapplicable (e.g., external `matterbridge/*` PRs not
     checked out locally) or known to fail due to missing native libraries/sandbox
     limits, and note why in the report.

5. **Report findings:**
   Follow `AGENTS.md` (`## When Reviewing Pull Requests`,
   `## Review Tone & Feedback Style`, and `## What to Always Check`):
   - Summarize checks run (and any skipped/build-tagged packages).
   - Include a concise **Memory Allocations & Usage** check verifying whether
     changed hot paths and disabled paths maintain zero (or single) allocation
     behavior, and noting missing `testing.AllocsPerRun` or `-benchmem` coverage
     under **Notable Test Coverage Gaps** when applicable.
   - Order findings strictly by severity: **Blocker**, **Major**, **Minor**,
     **Suggestions / Nits**.
   - For each finding, include:
     - Exact file path and line range as clickable `file://` links (or repo URL
       if not checked out locally)
     - Originating PR number without backticks (e.g., #1276)
     - Concrete failure scenario explaining *why* it is a bug, race, leak, or
       regression
     - Short, concrete Go fix snippet for non-trivial changes
   - Close with **Notable Test Coverage Gaps** and **What Looks Solid**.
   - Always refer to `mm-go-irckit` as `mm-go-irckit`, never `irckit`.
   - Keep the working tree clean and offer to prepare targeted fixes only after
     the user asks.
