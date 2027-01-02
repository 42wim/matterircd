# Agent Instructions — matterircd

## Scope of Changes

Aim for small, focused commits by default so changes are easy to review. Prioritize engineering quality over diff size, and never force a band-aid patch when a broader fix is clearly better. Do not hunt for unrelated refactors; only expand scope or push back when you directly hit an obvious structural problem during the task.

- **Go small:** Use a localized fix or addition when it solves the problem cleanly without adding technical debt.
- **Go big:** Propose a rewrite, new architecture, reusable module, or meaningful cleanup when a localized fix would clearly degrade maintainability. Get user approval before starting unapproved broad work. Subagents should treat delegated work as already authorized, proceed within scope, and report out-of-scope refactors to the orchestrator instead of starting them so it can decide or get user approval.
- **Precedence:** This section overrides any rule, skill, or default that forces small changes at the expense of engineering quality. It never overrides safety rules, approval or git guardrails, or hard prohibitions on what may be modified. If the user or orchestrator knows the trade-off and still confirms a narrow fix, implement it.

## Environment & Formatting

- Target: Go 1.26+.
- Use hard tabs for indentation and adhere strictly to standard `gofmt` / `goimports`.
- Enforce `golangci-lint` compliance:
  - `noinlineerr`: Never inline error assignment with checking (do not use `if err := ...; err != nil`, including `if e, ok := errors.AsType[T](err); ...` where `T` implements `error`). Always assign on its own line first.
  - `wsl_v5`: Maintain proper statement separation, particularly ensuring empty lines/whitespace precede variable assignments (avoid "invalid statement above assign") and control blocks.

## Diff Hygiene

- Within the chosen scope (see **Scope of Changes** above), keep diffs clean and focused on the task.
- Do not add, remove, or modify blank lines or whitespace in untouched lines to keep diffs clean and easy to review.
- Preserve existing comments and structural flow unless invalidated by the change or superseded by an approved refactor.
- Avoid speculative flexibility and unrelated drive-by cleanups; propose meaningful broader refactors upfront rather than sneaking them into an unrelated patch.
- Avoid excessive defensive over-engineering where standard repository flow suffices.
- Keep public APIs backward compatible unless breaking changes are explicitly requested.

### PR Sizing & Staged Decomposition

- Avoid monolithic, multi-thousand-line changesets or PRs. Before implementing a large or cross-cutting change (roughly >800–1,000 lines of non-test code, or spanning core infrastructure plus multiple bridges/upstream clients), propose a staged multi-PR breakdown upfront and confirm the order with the user before writing code.
- Split along clean, independently reviewable and mergeable boundaries:
  1. **Upstream client PRs first:** Isolate required `matterbridge/*client` changes (developed and tested under `vendor/github.com/matterbridge/<client>/`) so they can be reviewed, merged, and re-vendored cleanly.
  2. **Core foundation PR:** Land shared interfaces, helpers, config, `mm-go-irckit` commands, or new core packages with full unit tests as a self-contained, default-safe PR before wiring individual bridges.
  3. **Per-bridge / per-subsystem follow-up PRs:** Wire one bridge (e.g., `bridge/matrix`, `bridge/whatsapp`, `bridge/signal`) or one cohesive feature slice per PR so each diff stays focused, easy to audit, and safe to revert independently.
- Implement and verify one PR at a time in the working tree; do not bundle later PRs into the same working tree until the current PR is committed/merged (unless the user explicitly asks to stage vendor changes alongside).
- **Track stage progress with a status table:** For any multi-stage, multi-PR effort (such as rolling out a feature or parity fix across multiple bridges/subsystems with separate PRs per stage), include a concise Markdown status table whenever completing a stage or transitioning to the next stage. List every stage with its status (`Done (Merged)`, `In Review`, `In Progress`, `Left`, or `Reference`/`Excluded`), bare GitHub PR links (e.g., `#1390`, `matterbridge/matrixclient#101` without backticks), and a brief summary of what landed or remains.

## Git & Version Control Rules (Strict)

- **NEVER** run `git commit`, `git push`, `git tag`, or any command that modifies Git history or remote repositories (including `git commit --amend`, `git rebase`, or `git push --force`).
- **Read-only Git & GitHub CLI commands are allowed:** `git status`, `git diff`, `git log`, `git show`, and `gh pr view` (or read-only `gh api` queries) for PRs against `42wim/matterircd` and `matterbridge/*` repositories (e.g., `googlechatclient`, `matrixclient`, `matterclient`, `msteamsclient`, `rocketchatclient`, `signalclient`, `slackclient`, `whatsappclient`, and any other supported chat protocol clients). Always use `gh pr view` or `gh api` for fetching GitHub PR details and review comments rather than `curl` or Python scripts.
- **When a task is complete:** Leave all edits in the working tree (unstaged), run `git status` to verify the changed files, and provide a concise summary of the changes, a suggested commit message for the human to review and commit, and suitable git branch names (if not already suggested for the current PR) for `matterircd` and any modified upstream `matterbridge/*client` repository (e.g., `matterclient`, `googlechatclient`). Include a suggested GitHub PR title & description on the first change for each new PR (including each new stage of a multi-PR series) or when explicitly requested (do not repeat it on follow-up edits/review fixes to the same PR) — except for performance or profiling-driven improvements, where you should wait until both before and after profiling data are available (or when explicitly asked) and then automatically provide the GitHub PR title & description with the before-and-after results.
- **Branch naming format:** Always suggest flat, hyphen-separated branch names (e.g., `slack-debug-log-unmapped-rtm-raw-event`, `fix-matrix-reconnect`) rather than slash-separated prefixes (e.g., `slack/...`, `fix/...`), to avoid Git ref path collisions with existing single-component local or remote branches (such as `refs/heads/slack` or `refs/remotes/<remote>/slack`).
- **Commit message format:** Provide a detailed commit message with a concise `<scope>: <imperative summary>` subject line (≤72 chars) followed by a blank line and a wrapped body (~72 chars) explaining the motivation/problem, key changes (using bullet points when multiple distinct changes are included), important design trade-offs or edge cases, and tests added. Keep the PR title a concise, simplified one-line summary.
- **PR description format:** Provide GitHub PR descriptions in Markdown with the following sections:
  - `## Summary`: concise overview (referencing real GitHub PR/issue numbers individually and without backticks, e.g. #1234, #1235, #1236 for this repo and matterbridge/matterclient#180 for cross-repo PRs — never wrapped in backticks like `#1234, #1235`, never shorthand like `matterclient#180`, and never as a range like `#1234-#1236` — so GitHub auto-links every real PR; conversely, ALWAYS wrap non-PR `#N` references such as audit/checklist item numbers in backticks, e.g. `` `#4` `` and `` `#6` ``, so GitHub does not accidentally auto-link them to unrelated issues/PRs) followed by a `### Changes` subsection with a numbered list of changes using bolded titles and affected file names in backticks (e.g., ``1. **Short title (`file.go`):** what changed and why.``).
  - `## Performance / Profiling Results` *(when making performance or profiling-driven improvements)*: before-and-after comparison (e.g., Markdown table or summary of `go tool pprof` / `go tool trace` metrics, `go test -bench -benchmem` numbers, CPU/allocation deltas, or wakeup/contention counts) showing the measured impact of the change.
  - `## Risks & Potential Regressions`: risk level (e.g., Very Low / Low / Medium / High) and concrete potential fallout, edge cases, or behavioral changes reviewers should watch for.
  - `## Verification`: bulleted list of tests, linters (`golangci-lint`, `go test -race`), and checks run. Omit boilerplate lines stating that locally patched vendor files (`chroma`/`sorcix`) remain untouched unless they were actually modified or restored.
  - `## Notes for Reviewers`: related PRs ("Builds on" and upstream client PRs, referenced bare as `#num` or `owner/repo#num`, e.g. #1478, matterbridge/matterclient#180, matterbridge/matrixclient#89, without backticks so GitHub auto-links them — list multiple related/upstream PRs as clean nested bullet items rather than a long inline comma-separated list), config/compatibility notes, follow-up work, or anything else reviewers should know. Omit routine workflow boilerplate about upstreaming, re-vendoring via `make updatedeps`, or upstream unit tests having been run prior to vendoring.
- **Naming:** Always refer to the `mm-go-irckit` package/directory as `mm-go-irckit`, not `irckit` (including in commit messages, PR titles/descriptions, summaries, and review comments).

## Workspace & File Access Rules (Strict)

- **Restrict file access to this repository:** Only read, inspect, or modify artifacts, files, and data within the checked-out source code directory. Do **not** access files outside the repository unless explicitly approved by the user, except for temporary storage of artifacts, files, and data fetched from remote sources (e.g., scratch/artifact directories).
- **Use vendored dependencies, not `~/go/pkg`:** Do **not** inspect or read from `~/go/pkg` (such as `~/go/pkg/mod/github.com/matterbridge/matterclient` or other cached Go modules). Always inspect and use the vendored sources under `vendor/*` instead.
- **Apply `matterbridge/*client` changes and tests in `vendor/`:** When a task requires edits to a `matterbridge/*client` dependency (e.g., `googlechatclient`, `matrixclient`, `matterclient`, `msteamsclient`, `rocketchatclient`, `signalclient`, `slackclient`, `whatsappclient`), apply both the implementation changes and matching unit tests directly under `vendor/github.com/matterbridge/<client>/` and verify them with `go test -race ./vendor/github.com/matterbridge/<client>` so the human can cleanly upstream them and re-vendor via `make updatedeps`.
- **Preserve locally patched vendor files:** `vendor/github.com/alecthomas/chroma/v2/formatters/mirc.go` and `vendor/github.com/sorcix/irc/message.go` carry required local changes because their upstream repositories are archived/read-only and cannot accept PRs. After running `go mod vendor`, always restore both files (e.g., `git checkout -- vendor/github.com/alecthomas/chroma/v2/formatters/mirc.go vendor/github.com/sorcix/irc/message.go`) so those local changes are not lost.
- **Avoid doomed sandbox commands:** If you already know a command will fail due to sandbox restrictions (e.g., network access, external paths, or restricted binaries), do not run it just to confirm the failure—request permission upfront (or ask the user to run it) to avoid wasted tool loops and token usage.
- **Use built-in file tools instead of `sed`/`awk`/`perl`:** Do **not** use `sed`, `awk`, or `perl` via the terminal to read or edit files. Always use the built-in file reading and editing tools instead.

## Idioms, Networking & Performance

- Zero-Allocation Mindset: Aim for zero (or single) allocations in hot networking paths, line parsers, slice slicing, and protocol message transformations.
- Concurrency & Deadlocks:
  - Check lock ordering and mutex scopes rigorously to prevent deadlocks.
  - Ensure goroutines terminate cleanly on connection drops or context cancellation; never leak goroutines or leave channels unbuffered if blocking is fatal.
  - Prevent time-of-check to time-of-use (TOCTOU) race conditions on shared state, session maps, and channel metadata.
  - Verify that changes do not introduce regressions into daemon connection loops.
- Serialization: Prefer `json.Unmarshal([]byte)` over `json.NewDecoder(strings.NewReader())`.
- Comments: Document only intent, invariants, protocol quirks, and non-obvious constraints. Do not restate obvious code.
- Consistency: Match the existing package conventions for naming, options, error handling, and method signatures.

## Performance & Profiling Workflow

For performance or profiling-driven changes, ground every claim in measured before-and-after numbers and verify there are no behavioral or resource regressions:

1. **Capture a baseline before editing:**
   - Run `matterircd` with `profiling = true` in `matterircd.toml` (bound via `--profilingbind`, default `127.0.0.1:6060`) under a representative workload, wait until startup and history replay settle into steady state, and run `make profiling-capture MATTERIRCD_PROFILING_DIR=~/tmp/pprof-<baseline>` (this saves `version.txt`, `cpu.pb.gz`, `heap1.pb.gz`, `heap2.pb.gz`, `trace.out`, `mutex.pb.gz`, `block.pb.gz`, and `goroutines.txt`). When iterating sequentially on the same base commit and workload, the previous merged fix's post-change capture may be reused as the next baseline.
   - For hot-path micro-optimizations (parsers, formatters, event decoders), also capture baseline benchmarks with `go test -run='^$' -bench=<Pattern> -benchmem -count=5 ./<pkg>`.
2. **Capture post-change profiles and compare facts & numbers:**
   - Rebuild and restart `matterircd` under the same workload and steady-state point, then run `make profiling-capture MATTERIRCD_PROFILING_DIR=~/tmp/pprof-<change>`.
   - Compare before vs after using `go tool pprof` (`-top`, `-diff_base`, `-alloc_space`, `-inuse_space`, `-sample_index=contentions`/`delay`), `go tool trace`, `goroutines.txt`, `version.txt`, and `-benchmem` output. Report concrete measured deltas in the PR's `## Performance / Profiling Results` section and distinguish deterministic metrics (allocations, lock contentions, timer wakeups) from noisy metrics (e.g., network RTT).
3. **Verify minimal to zero regression before finalizing:**
   - **Behavior & fallback tests:** Add unit tests covering both the new fast path and every fallback or edge case (nil/empty inputs, config toggles, special post/event types, and protocol invariants such as `mm-go-irckit` side effects on hidden events).
   - **Concurrency & static checks:** Run `go test -race ./...` and `golangci-lint run` on all affected packages, confirming zero race warnings and zero lint issues.
   - **Profile sanity check:** Confirm the post-change capture shows no unexpected growth in `goroutines.txt`, steady-state `inuse_space`, or new lock/block contention hotspots.
   - **Compatibility:** Preserve public APIs, IRC/chat protocol fidelity, and cross-bridge consistency (`bridge/mattermost` for workspace chat, `bridge/signal` for personal / instant messaging).

## Bridge Consistency (Mattermost & Signal as References)

- **Workspace chat services / platforms:** `bridge/mattermost` (and [matterclient](https://github.com/matterbridge/matterclient)) is the reference bridge for workspace chat platforms such as `bridge/slack`, `bridge/msteams`, `bridge/rocketchat`, and `bridge/matrix`.
- **Personal / instant messaging services / platforms:** `bridge/signal` (and [signalclient](https://github.com/matterbridge/signalclient)) is the reference bridge for personal / instant messaging platforms such as `bridge/whatsapp`, `bridge/googlechat`, and future instant messaging bridges (e.g., Telegram, Facebook Messenger).
- `bridge/mastodon` is inherently different, but should still aim for consistency with the other bridges and chat protocols wherever the protocol allows.
- Maintain consistency and feature parity across both workspace and personal / instant messaging bridges wherever protocol semantics allow; when adding or changing a feature, check the other bridges and keep them aligned, documenting any intentional divergence.
- Keep bridge config options and client logging conventions consistent with `bridge/mattermost` / `matterclient` (e.g., `<Client>LogLevel` such as `MatrixclientLogLevel` vs `MatterclientLogLevel`, and `SetLogLevel` / `SetLogAPICalls` usage). When an upstream `matterbridge/*client` package behaves differently, prefer fixing the client package upstream rather than working around it in `matterircd`.

## When Reviewing Pull Requests

- **Use adversarial code review practices:** Whenever a code or PR review is requested, treat the change as guilty until proven safe — do not take PR descriptions, author intent, or happy-path tests at face value. Actively try to break the change by reading callers and surrounding context (not just the diff hunk) and constructing concrete failure scenarios: hostile or malformed inputs, nil/zero/boundary values, out-of-order events, partial failures, disconnect/reconnect races, and lock-order inversions.
- **Challenge test quality:** Verify that tests actually fail without the fix and exercise real edge cases, error paths, and concurrency (`-race`), rather than only asserting tautological mocks or happy paths.
- **Keep findings concrete and high-signal:** Be tough on the code while staying objective and respectful; report verified defects and real risks, and do not manufacture speculative nits if the code holds up under scrutiny.
- Lead with the most critical issue first. Do not bury blockers under minor nits or formatting notes.
- Distinguish blockers (must fix before merge) from suggestions (nice-to-have / non-blocking).
- Explain *why* a change is needed, not just *what* to change (e.g., protocol desync, race conditions, goroutine leaks, or memory growth).
- Reference project conventions from this document and the existing repository rather than invoking personal preferences.

## Review Tone & Feedback Style

- Direct and respectful. Avoid "you should" — prefer objective framing like "this function could", "consider", or "handling this here avoids a race condition".
- Provide concrete Go code examples in review comments whenever suggesting non-trivial logic, error-handling flows, or synchronization adjustments.

## What to Always Check

- Concurrency & Goroutine Lifecycles: Are mutexes unlocked in all exit paths? Could a channel send or receive block indefinitely on network teardown?
- Error Handling Completeness: Are network read/write errors, WebSocket/stream/sync disconnects, and API error payloads surfaced and handled without silently dropping state?
- Memory & Unbounded Growth: Do message caches, backlog queues, user maps, or channel buffers grow unbounded without eviction or size limits?
- Protocol Fidelity: Do changes adhere to IRC RFCs and upstream chat protocol/API expectations without breaking existing IRC client parsers?
- TOCTOU & State Consistency: Is shared state re-checked or held under lock across multi-step API and networking operations?
