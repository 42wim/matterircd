---
name: profile-matterircd
description: >-
  Run, capture, and analyze CPU, heap, goroutine, mutex, block, execution trace,
  and per-bridge login timing profiles for matterircd. Use this skill when the
  user asks to profile matterircd locally or remotely, benchmark or verify
  performance changes, inspect pprof captures, or measure per-bridge login and
  channel-sync timings.
---

# Profiling `matterircd`

Repeatable workflow for capturing and analyzing `matterircd` performance across
local live-connect login runs, remote steady-state soaks, and Go hot-path
benchmarks.

## Privacy & Safety Guardrails

- **Never read `matterircd.toml`** — it contains bridge tokens, credentials, and
  private server configuration. Pass `--conf matterircd.toml` directly to the
  binary without inspecting the file.
- **Never print or inspect `PRIVMSG` payloads** from `--debug` logs. Always
  extract timing metadata via
  [extract_login_timings.py](./scripts/extract_login_timings.py), which drops
  all `PRIVMSG` lines before matching.
- **Store temporary logs and scratch captures in the conversation scratch
  directory** (or the directory the user explicitly specifies). Never commit
  captured logs or `.pb.gz` files into the repository.
- **Always tear down any locally launched `matterircd` daemon** once profiling
  is complete.

## Workflow Modes

### Mode A: Local Interactive Login & Multi-Bridge Capture

Use this when measuring per-bridge login wall-clock times, startup API calls,
and live multi-bridge memory/goroutine/CPU footprint.

1. **Verify binary, config, and free ports:**
   ```bash
   ./matterircd --version
   ls -la matterircd matterircd.toml
   ss -tlnp 2>/dev/null | grep -E ':(6667|6669|6060)\b' || true
   ```
   If the binary predates the latest commit, ask the user to rebuild (e.g.,
   `make build-signal` or `make build`).

2. **Launch `matterircd` as a background daemon** with `--debug` logging
   redirected into the scratch directory (requires `profiling = true` in
   `matterircd.toml`, bound via `--profilingbind`, default `127.0.0.1:6060`):
   ```bash
   mkdir -p <scratch_dir>
   exec ./matterircd --conf matterircd.toml --debug > <scratch_dir>/matterircd.log 2>&1
   ```

3. **Verify startup before inviting the user to connect:**
   Check the first lines of `<scratch_dir>/matterircd.log` for the version,
   listening IRC address, and pprof bind address, and verify pprof responds:
   ```bash
   head -n 20 <scratch_dir>/matterircd.log
   curl -fs -o /dev/null -w "pprof HTTP %{http_code}\n" http://localhost:6060/debug/pprof/
   ```
   Report the version, IRC bind address, and pprof status to the user, then wait
   for them to connect their IRC client across the target bridge(s) and confirm
   when sync has finished.

4. **Capture process metrics and `pprof` snapshot:**
   ```bash
   ps -o pid,pcpu,%mem,vsize,rss,stat,bsdtime,cmd -C matterircd
   make profiling-capture MATTERIRCD_PROFILING_DIR=<capture_dir>
   ```
   *(For a quick login-timing-only check without a 60s CPU wait, skip
   `make profiling-capture` or set `MATTERIRCD_PROFILING_CPU_SECONDS=10` when
   the user only needs timings + heap.)*

5. **Stop the `matterircd` daemon cleanly** as soon as the capture finishes.

6. **Analyze both the `pprof` capture and login timings:**
   ```bash
   ./.agents/skills/profile-matterircd/scripts/pprof_summary.sh <capture_dir> [baseline_dir]
   python3 ./.agents/skills/profile-matterircd/scripts/extract_login_timings.py <scratch_dir>/matterircd.log
   ```

### Mode B: Analyzing Existing / Remote `pprof` Captures

Use this when the user provides an already-captured directory (e.g., `~/tmp/` or
`~/tmp/pprof-*` from a remote container soak):

1. Run [pprof_summary.sh](./scripts/pprof_summary.sh) against the capture
   directory (optionally passing a baseline directory for `-diff_base`
   comparisons).
2. For execution traces (`trace.out`), inspect scheduler wakeups, GC pauses, and
   goroutine blocking with `go tool trace` or `go tool pprof` on `block.pb.gz` /
   `mutex.pb.gz`.
3. Cross-check `goroutines.txt` against expected steady-state counts to rule out
   leaked goroutines (especially `writeLoop`, `eventLoop`, WebSocket readers, and
   sync workers).

### Mode C: Hot-Path Micro-Benchmarks

Before and after optimizing a hot path (parsers, formatters, event decoders,
struct layouts, lock scopes):

```bash
go test -run='^$' -bench=<Pattern> -benchmem -count=5 ./<pkg>
```

Report medians across 5 runs (`ns/op`, `B/op`, `allocs/op`) and exact struct
sizes (`reflect.TypeFor[T]().Size()`) where relevant.

## Profiling Pitfalls to Always Account For

- **Go's 512 KiB `MemProfileRate` sampling distortion:** Small or medium
  allocations (`< 512 KiB`, such as `192 KiB` write queues or `112 B` ghost
  `*User` structs) are Poisson-sampled and scaled up by `1 / P(sample)`. A
  single sampled allocation can appear as `512 kB+`, or 8 real `192 KiB` buffers
  (`1.50 MiB` actual) can appear as `3.00 MB` (15 estimated objects). Always
  cross-check suspicious `inuse_space` entries against:
  - `-inuse_objects` (`go tool pprof -list=<fn> -inuse_objects heap2.pb.gz`)
  - actual live goroutine counts in `goroutines.txt`
  - deterministic `reflect.TypeFor[T]().Size()` and `go test -bench -benchmem`
- **GC-cycle lag on `/debug/pprof/heap`:** Go publishes heap `alloc_space` and
  `inuse_space` records into `mprof` only when a GC cycle completes.
  `make profiling` and `make profiling-capture` pass `?gc=1` to flush `mprof`
  cleanly before `heap1` and `heap2`, but manual/remote captures taken without
  `?gc=1` can lag behind startup allocations — if Go's 2-minute `forcegc` fires
  during a 60s CPU capture, `heap1 -> heap2` can show deferred startup
  allocations even with zero live traffic. Cross-check timestamps in the debug
  log before calling a delta an idle leak.
- **Deterministic vs. noisy metrics:** Always separate deterministic deltas
  (struct size, `B/op`, `allocs/op`, HTTP API call counts, eliminated duplicate
  endpoints, mutex contentions, goroutine counts) from noisy network/workload
  metrics (WAN RTT, OAuth token refresh, public server timeouts, number of
  replayed unread messages). For apples-to-apples Mattermost login wall-clock
  comparisons, reconnect once local BoltDB `lastViewed` timestamps are current
  so replayed message counts match (~0 unread).

## Reporting Results

Present findings cleanly and feed before-and-after numbers into the
`## Performance / Profiling Results` section format defined in `AGENTS.md`:

- **Before vs. After table:** `version.txt` commits, CPU (`ms` & `%`), `inuse_space`,
  steady-state `alloc_space` delta, goroutine count, mutex contentions, `ps` RSS,
  per-bridge login/sync wall-clock timings, and `-benchmem` medians.
- **Sanity check:** Explicitly confirm no goroutine growth, flat `heap1 -> heap2`
  `inuse_space`, zero new mutex/block hotspots, and passing `go test -race ./...`
  + `golangci-lint run`.
