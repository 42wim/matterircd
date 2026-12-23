---
name: bridge-parity-audit
description: >-
  Audit one or more matterircd chat bridges (bridge/*) and their vendored
  vendor/github.com/matterbridge/* clients against the reference bridge
  (bridge/mattermost + matterclient) for feature, lifecycle, reliability,
  replay, and protocol parity. Use this skill when the user invokes
  /bridge-parity-audit (for example, "/bridge-parity-audit" or
  "/bridge-parity-audit whatsapp slack") or asks to audit bridges for parity,
  consistency, lifecycle hardening, or readiness to promote from EXPERIMENTAL.
---

# Bridge Parity Audit

Structured, read-only parity and reliability audit of `42wim/matterircd` chat
bridges under `bridge/*` and their vendored `vendor/github.com/matterbridge/*`
clients against `bridge/mattermost` (reference bridge) and `mm-go-irckit`
contracts. Follow all review tone, check, naming (`mm-go-irckit`), and access
rules in `AGENTS.md`.

## Guardrails

- **Strictly read-only:** Never edit repository files, commit, push, or tag
  during the audit. Keep the working tree clean and begin implementing fixes
  only after the user approves.
- **Respect workspace boundaries:** Never inspect `~/go/pkg`; always audit the
  vendored client sources under `vendor/github.com/matterbridge/*`.
- **Verify before reporting:** Never report a finding from memory or a grep hit
  alone—read the live surrounding code on disk first to confirm line numbers,
  callers, lock ordering, nil invariants, and vendor library contracts.
- **Check build tags:** Remember `bridge/signal` uses `//go:build signal` (so
  `go test ./...` reports `[no test files]` unless built with `-tags signal`
  and native `libsignal_ffi`).

## Supported Inputs

- Default (no arguments): audit all non-reference chat bridges (`matrix`,
  `slack`, `googlechat`, `msteams`, `rocketchat`, `signal`, `whatsapp`;
  include `mastodon` only when requested, noting its inherent protocol
  differences).
- Specific bridge(s): e.g., `whatsapp`, `matrix slack`, or a newly added
  `bridge/<name>`.

## Reference Baselines

Compare audited bridges against these canonical implementations:

- **Primary reference:** `bridge/mattermost` +
  `vendor/github.com/matterbridge/matterclient` (lifecycle, `ctx` propagation,
  `ClientTimeout`/`UserAgent`, logging levels, reconnect sync, error handling,
  event/replay semantics).
- **E2EE / local-history reference:** `bridge/signal` +
  `vendor/github.com/matterbridge/signalclient` (`ReplayHidesHistory`,
  chronologically sorted `historyStore`, disappearing-message TTL, bounded
  fallback nick promotion, `workerMu`/`wg` teardown).
- **Core IRC contracts:** `bridge/bridge.go` (interfaces and optional hooks
  such as `ReplayHistoryHider`, `ConnectPresenceSetter`, `ChannelRolePrefixer`,
  `UserDetailer`), `mm-go-irckit/replay_gate.go`, `mm-go-irckit/shortid.go`,
  and `mm-go-irckit/userbridge.go`.

## Audit Checklist (Per Bridge)

Evaluate each target bridge and its vendored `matterbridge/*client` across all
seven dimensions below:

### 1. Lifecycle, Startup, Reconnect & Teardown
- **`New(ctx, ...)`:** Accepts caller `ctx`, applies `rc.ClientTimeout` and
  `config.UserAgent`, registers config reload hooks cleanly, and unregisters
  hooks + drains any spawned goroutines on login failure (`abortStartup`).
- **Pre-login & fatal-auth gating:** `OnConnect`, `OnDisconnect`, and
  `handleAuthExpired` are gated on `initialLoginDone` and `loggedOut`. If
  `authExpired` fires during `Login` before `initialLoginDone`, `New()` aborts
  or surfaces the stored fatal error after publishing `initialLoginDone`,
  never overwrites `connected` with an unconditional `true`, and deduplicates
  `bridge.WrapAuthExpired` notifications.
- **`Logout(ctx)`:** Idempotent (`logoutOnce`), sets `loggedOut` before
  teardown, unregisters reload hooks, emits `&bridge.Event{Type: "logout",
  Data: &bridge.LogoutEvent{}}` with a bounded select (1s timer + `ctx.Done()`)
  *before* closing `done`/canceling `ctx`, tracks and awaits all bridge
  goroutines (`workerMu` + `wg.Wait()` — including event loops, reload-hook
  goroutines, async refreshers, and connect/disconnect callbacks that do not
  re-enter `Logout`), tears down the client safely (awaiting workers before
  closing local SQLite/crypto stores, or bounding network logout calls), and
  purges all in-memory caches/maps.
- **`Connected()` & reconnects:** `Connected()` checks `!loggedOut && connected
  && !authExpired && client.Connected()`. Reconnect paths read
  `ForceSyncOnReconnect` dynamically from `cfg.Current()`, guard `onConnect !=
  nil`, serialize concurrent reconnects, and handle transient disconnect
  callbacks cleanly.

### 2. Live Event Stream, Deduplication & Ordering
- **Upstream live `EventPosted` dedup:** Verify whether the vendored
  `matterbridge/*client` can emit duplicate live `EventPosted` frames on
  redelivery/retry/multi-device sync and whether it deduplicates them with a
  bounded LRU (without suppressing `EventPostEdited`, `EventPostDeleted`, or
  reactions) alongside `mm-go-irckit`'s `shortid.go` dedup.
- **Immutability & filtering:** Event handlers never mutate `*client.Message` /
  `*client.ChatMessage` structs in place, drop empty live events (`text == ""
  && len(files) == 0`), and handle deleted-message attribution without losing
  sender/author info.
- **Timestamps & `MessageID`s:** Live and replayed messages, edits, deletes,
  pins, topics, and membership events (`ChannelAddEvent`, `ChannelRemoveEvent`)
  populate non-zero `CreateAt` (guarding `IsZero()` to prevent negative
  timestamps such as `-62135596800000`) and consistent `MessageID`s so
  `mm-go-irckit`'s `replayGate` (`eventFailureSince`, `updateLastEventTime`)
  and live dedup work reliably.
- **Event-loop responsiveness:** Hot callbacks avoid unbounded synchronous
  network calls on single-goroutine consumers (cache-only `OnTyping`, batched
  `ResolveUsers`, bounded per-conversation sync timeouts/cooldowns).

### 3. Context Propagation, Timeouts & Error Handling
- **Caller `ctx`:** Every `Bridger` method forwards caller `ctx` to client RPCs
  and history/search helpers rather than silently substituting
  `context.Background()` or bridge-lifetime `ctx`.
- **Cache-only IRC predicates:** Methods called on the IRC hot path
  (`HasCustomStatus`, `GetDMUserIDs`, `GetDMOtherUserID`, `IsChannelMember`,
  `ChannelUserPrefix`) never perform blocking network RPCs.
- **Cache poisoning & error surfacing:** Transient API lookup failures never
  persist empty user/channel stubs into caches; invalid IDs are rejected before
  remote lookups; pagination and API errors are returned rather than swallowed.

### 4. Replay, Read Cursors & History Fidelity
- **Cursor protection (`GetReplayEvents` / `GetPostsSince`):** Returns `nil` on
  fetch or mid-pagination error (never a partial non-nil slice that advances
  `lastViewedAt`/BoltDB past missed messages) and a non-nil empty slice when
  history is genuinely empty.
- **Chronological ordering & dedup:** Returned history, replay, thread, and
  search events are sorted chronologically with deterministic tie-breaking
  (`(createAt, msgID)`). No premature pre-delivery suppression caches (e.g.,
  `replayedMsgCache`) drop messages if replay aborts mid-batch.
- **E2EE / no-server-history bridges:** Implement `ReplayHidesHistory(_ string)
  bool { return true }`, keep `historyStore` chronologically sorted (O(1)
  append fast path + binary search insert), and enforce disappearing-message
  TTL across `historyStore`, `msgMetaCache`, `msgLastSentCache`, and client
  caches.
- **`UpdateLastViewed`:** Never fabricates `time.Now()` when fetching the
  latest message fails.

### 5. User, Channel, DM & Message Feature Parity
- **User updates:** Nick, display-name, or realname mutations and fallback stub
  promotions emit `bridge.UserUpdateEvent` (`Type: "user_updated"`), gated on
  `initialLoginDone && !loggedOut`, with bounded fallback tracking.
- **DM vs `#channel` disambiguation:** `GetChannelID` and `IsDMChannelName`
  never fall through from an explicit `#channel` to a user DM, resolve exact
  group/user/Note-to-Self IDs unambiguously, and preserve `mm-go-irckit`
  stripped-`#` channel lookups.
- **Channel lifecycle & snapshots:** `Part` removes local snapshots/metadata
  before remote leave (restoring on error) so concurrent server leave events
  neither emit duplicate `channel_remove` nor spurious `channel_add`;
  `UpdateChannels` and remote removal events prune stale snapshots/metadata and
  emit `ChannelDeleteEvent` / `ChannelUpdateEvent` cleanly without clobbering
  in-flight diffs.
- **Edits, deletes, reactions, quotes & emotes:** Preserve `ParentID` and
  `ParentUser` on live and historical edits/deletes/reactions, honor
  `DisableShowOwnModified` and `ShowOwnReactions`, evict deleted IDs from
  metadata and `LASTSENT` caches instead of re-caching them, keep
  `GetLastSentMsgs` accurate (and non-expired), fall back to local/client
  history in `GetPost` / quote builders on cache eviction, enforce
  cross-conversation quote guards, and support bidirectional `\x01ACTION ...\x01`
  emotes where the protocol supports them.

### 6. Config, Logging & Memory Bounds
- **Config & logging parity:** Mirror `bridge/mattermost` (`<Client>LogLevel`,
  `SetLogLevel`, `SetLogAPICalls`, dynamic reload hook, `config/config.go`
  defaults/overrides, and `matterircd.toml.example` documentation).
- **Bounded state:** Every map and cache (`lastTyping`, fallback nicks,
  room/group metadata, progress maps, dedup caches) has an explicit eviction
  bound or lifecycle cleanup (on part/delete/logout).
- **`EXPERIMENTAL` promotion check:** When the user asks whether a bridge is
  ready to graduate from `EXPERIMENTAL`, verify `README.md`,
  `matterircd.toml.example`, and startup/help text for remaining `EXPERIMENTAL`
  labels alongside zero open Blocker/Major parity gaps.

### 7. Upstream vs Bridge Boundary
- Prefer fixing protocol/client semantics (`Client.Timeout`, `*Context` APIs,
  live `EventPosted` dedup, cache-only helpers, timestamp exposure, pagination
  errors) in `vendor/github.com/matterbridge/<client>/` rather than working
  around them in `bridge/*`.
- Note which fixes require paired upstream `matterbridge/*client` PRs +
  `make updatedeps` (always preserving locally patched
  `vendor/github.com/alecthomas/chroma/v2/formatters/mirc.go` and
  `vendor/github.com/sorcix/irc/message.go`).

## Workflow

1. **Confirm baseline:** Run `git status -sb && git log -n 2 --oneline` and
   identify the target bridges and their corresponding vendored clients under
   `vendor/github.com/matterbridge/`.
2. **Audit in parallel:** For 2+ bridges, fan out read-only `research`
   subagents in parallel (one per bridge, or small pairs) using the 7-part
   checklist above so every bridge and vendored client is inspected without
   truncation. For a single bridge, inspect the bridge and client files
   directly.
3. **Verify every candidate finding on disk:** Read the surrounding live source
   for every reported issue to eliminate false positives, confirm exact line
   ranges, and verify `mm-go-irckit` caller expectations.
4. **Present the prioritized report:**
   - Start with a compact **Cross-Bridge Summary Table** (bridge, status,
     open findings count by severity, upstream client PR needed).
   - For each bridge, list findings in **highest-impact order**, numbered
     (wrap non-PR item numbers in backticks, e.g., `` `#1` ``), with:
     - Clickable `file://` links with exact line ranges
     - Concrete failure mode (bug, race, deadlock, leak, cursor advance, or
       protocol desync)
     - Risk level (`Very Low` / `Low` / `Low–Medium` / `Medium` / `High`) and
       estimated production LOC (splitting client vs bridge when paired)
   - Close with a **Recommended Incremental PR Plan** table grouping changes
     into small, reviewable PRs (pairing each upstream `matterbridge/*client`
     PR with its corresponding `bridge/*` PR, keeping optional/high-complexity
     refactors separate) and ask which bridge or PR to start on.
