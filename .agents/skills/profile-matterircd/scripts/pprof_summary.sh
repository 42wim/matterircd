#!/usr/bin/env bash
set -euo pipefail

if [ "$#" -lt 1 ] || [ "$#" -gt 2 ]; then
	echo "usage: $0 <capture_dir> [baseline_dir]" >&2
	exit 2
fi

CAPTURE_DIR="$1"
BASELINE_DIR="${2:-}"

if [ -f "$CAPTURE_DIR/version.txt" ]; then
	echo "=== VERSION ==="
	cat "$CAPTURE_DIR/version.txt"
fi

if [ -f "$CAPTURE_DIR/goroutines.txt" ]; then
	echo "=== GOROUTINES ==="
	head -n 1 "$CAPTURE_DIR/goroutines.txt"
fi

if [ -f "$CAPTURE_DIR/stats2.json" ] && command -v python3 >/dev/null 2>&1; then
	python3 - "$CAPTURE_DIR/stats1.json" "$CAPTURE_DIR/stats2.json" "${BASELINE_DIR:+$BASELINE_DIR/stats2.json}" <<'PY'
import json, os, sys

def load(p):
    if p and os.path.isfile(p):
        try:
            with open(p) as f:
                return json.load(f)
        except (OSError, ValueError):
            return None
    return None

def fmt_bytes(b):
    for unit, div in (("GB", 1024**3), ("MB", 1024**2), ("KB", 1024)):
        if abs(b) >= div:
            return f"{b/div:.1f}{unit}"
    return f"{b}B"

def fmt_ms(ms):
    if ms < 0:
        ms = 0
    if ms < 1000:
        return f"{ms}ms"
    tenths = (ms + 50) // 100
    if tenths < 600:
        return f"{tenths // 10}s" if tenths % 10 == 0 else f"{tenths // 10}.{tenths % 10}s"
    secs = (ms + 500) // 1000
    if secs < 3600:
        m, s = divmod(secs, 60)
        return f"{m}m{s}s" if s else f"{m}m"
    mins = (secs + 30) // 60
    h, m = divmod(mins, 60)
    return f"{h}h{m}m" if m else f"{h}h"

def bolt_total(s):
    b = s.get("boltdb") or {}
    return sum(b.get(k, 0) for k in ("last_viewed_flushes", "last_event_flushes", "short_id_flushes", "replied_threads_flushes"))

def same_process(prev, cur):
    p_pid, c_pid = prev.get("pid"), cur.get("pid")
    p_start, c_start = prev.get("started_at"), cur.get("started_at")
    if p_pid and c_pid and p_start and c_start:
        return p_pid == c_pid and p_start == c_start
    return (
        cur.get("uptime_seconds", 0) >= prev.get("uptime_seconds", 0)
        and (cur.get("runtime") or {}).get("alloc_bytes_total", 0)
        >= (prev.get("runtime") or {}).get("alloc_bytes_total", 0)
    )

def print_cross_run(prev, cur):
    print("=== BASELINE vs CAPTURE STATS (different processes) ===")
    for label, s in (("baseline", prev), ("capture ", cur)):
        rt = s.get("runtime") or {}
        up = s.get("uptime_seconds", 0)
        alloc = rt.get("alloc_bytes_total", 0)
        rate = f" ({fmt_bytes(alloc / (up / 3600.0))}/hr)" if up >= 60 else ""
        rss = f" rss={fmt_bytes(rt['rss_bytes'])}" if rt.get("rss_bytes") else ""
        fds = f" fds={rt['open_fds']}" if rt.get("open_fds") else ""
        ev_total = sum((b.get("events") or {}).get("total", 0) for b in (s.get("bridges") or {}).values())
        rep_total = sum((b.get("events") or {}).get("replayed", 0) for b in (s.get("bridges") or {}).values())
        reconn = sum(b.get("reconnects", 0) for b in (s.get("bridges") or {}).values())
        print(f"  {label}: pid={s.get('pid', '?')} uptime={up:.0f}s goroutines={rt.get('goroutines', 0)} heap={fmt_bytes(rt.get('heap_live_bytes', 0))}{rss}{fds} alloc={fmt_bytes(alloc)}{rate} events={ev_total} replay={rep_total} reconn={reconn} boltdb={bolt_total(s)}")

def print_delta(title, prev, cur):
    print(f"=== {title} ===")
    dt = max(cur.get("uptime_seconds", 0) - prev.get("uptime_seconds", 0), 0.0)
    pr, cr = prev.get("runtime", {}), cur.get("runtime", {})
    pi, ci = prev.get("irc", {}), cur.get("irc", {})
    d_alloc = max(cr.get("alloc_bytes_total", 0) - pr.get("alloc_bytes_total", 0), 0)
    d_gc = max(cr.get("gc_cycles", 0) - pr.get("gc_cycles", 0), 0)
    d_g = cr.get("goroutines", 0) - pr.get("goroutines", 0)
    d_heap = cr.get("heap_live_bytes", 0) - pr.get("heap_live_bytes", 0)
    d_rss = cr.get("rss_bytes", 0) - pr.get("rss_bytes", 0)
    d_bolt = max(bolt_total(cur) - bolt_total(prev), 0)
    d_tx = max(ci.get("lines_sent", 0) - pi.get("lines_sent", 0), 0)
    d_rx = max(ci.get("commands_in", 0) - pi.get("commands_in", 0), 0)
    d_pprof = max(cur.get("pprof_scrapes", 0) - prev.get("pprof_scrapes", 0), 0)
    rate = f" ({fmt_bytes(d_alloc / (dt / 3600.0))}/hr)" if dt >= 60 else ""
    rss_part = f" rss={fmt_bytes(cr.get('rss_bytes', 0))} ({'+' if d_rss >= 0 else ''}{fmt_bytes(d_rss)})" if cr.get("rss_bytes") else ""
    pprof_part = f" pprof=+{d_pprof}" if d_pprof else ""
    print(f"window={dt:.1f}s goroutines={cr.get('goroutines', 0)} ({d_g:+d}) heap={fmt_bytes(cr.get('heap_live_bytes', 0))} ({'+' if d_heap >= 0 else ''}{fmt_bytes(d_heap)}){rss_part} alloc=+{fmt_bytes(d_alloc)}{rate} gc=+{d_gc} irc_tx=+{d_tx} irc_rx=+{d_rx} boltdb=+{d_bolt}{pprof_part}")
    pb_all, cb_all = prev.get("bridges") or {}, cur.get("bridges") or {}
    total_ev = 0
    total_replay = 0
    for name in sorted(cb_all):
        pb, cb = pb_all.get(name) or {}, cb_all[name]
        pe, ce = pb.get("events") or {}, cb.get("events") or {}
        d_ev = max(ce.get("total", 0) - pe.get("total", 0), 0)
        d_replay = max(ce.get("replayed", 0) - pe.get("replayed", 0), 0)
        total_ev += d_ev
        total_replay += d_replay
        parts = []
        for label, key in (("msg", "messages"), ("file", "files"), ("react", "reactions"), ("typing", "typing"), ("status", "status"), ("user", "user_updates"), ("ch_ev", "channel_events"), ("shed", "shed"), ("dedup", "deduped")):
            v = max(ce.get(key, 0) - pe.get(key, 0), 0)
            if v > 0:
                parts.append(f"{label}=+{v}")
        d_btx = max(cb.get("irc_lines_sent", 0) - pb.get("irc_lines_sent", 0), 0)
        d_brx = max(cb.get("irc_commands_in", 0) - pb.get("irc_commands_in", 0), 0)
        d_rec = max(cb.get("reconnects", 0) - pb.get("reconnects", 0), 0)
        pa, ca = pb.get("api") or {}, cb.get("api") or {}
        d_ac = max(ca.get("calls", 0) - pa.get("calls", 0), 0)
        d_ae = max(ca.get("errors", 0) - pa.get("errors", 0), 0)
        d_ar = max(ca.get("rate_limits", 0) - pa.get("rate_limits", 0), 0)
        d_ams = max(ca.get("total_ms", 0) - pa.get("total_ms", 0), 0)
        if d_ev or d_replay or parts or d_btx or d_brx or d_rec or d_ac or d_ae or d_ar:
            detail = f" ({', '.join(parts)})" if parts else ""
            rep = f" replay=+{d_replay}" if d_replay else ""
            rec = ""
            if d_rec:
                rparts = []
                d_down = max(cb.get("reconnect_down_ms", 0) - pb.get("reconnect_down_ms", 0), 0)
                if d_down:
                    rparts.append(f"down={fmt_ms(d_down)}")
                psync, csync = pb.get("last_sync") or {}, cb.get("last_sync") or {}
                if csync and csync.get("sync_count", 0) > psync.get("sync_count", 0):
                    rparts.append(f"sync={fmt_ms(csync.get('sync_ms', 0))}")
                rdetail = f" ({', '.join(rparts)})" if rparts else ""
                rec = f" reconn=+{d_rec}{rdetail}"
            api_part = ""
            if d_ac or d_ae or d_ar:
                api_part = f" api=+{d_ac} ({fmt_ms(d_ams)})"
                if d_ae:
                    api_part += f" err=+{d_ae}"
                if d_ar:
                    api_part += f" 429=+{d_ar}"
            print(f"  {name}: events=+{d_ev}{detail}{rep} irc_tx=+{d_btx} irc_rx=+{d_brx}{rec}{api_part}")
    denom = total_ev + total_replay
    if denom > 0 and d_alloc > 0:
        if total_replay > 0:
            print(f"  overall alloc/(event+replay): {fmt_bytes(d_alloc / denom)} across {total_ev} events + {total_replay} replayed")
        else:
            print(f"  overall alloc/event: {fmt_bytes(d_alloc / denom)} across {total_ev} events")

s1, s2, base = load(sys.argv[1]), load(sys.argv[2]), load(sys.argv[3])
if s2:
    print("=== PROFILING STATS (stats2.json) ===")
    rt, irc, bolt = s2.get("runtime", {}), s2.get("irc", {}), s2.get("boltdb", {})
    rss = f" rss={fmt_bytes(rt['rss_bytes'])}" if rt.get("rss_bytes") else ""
    fds = f" fds={rt['open_fds']}" if rt.get("open_fds") else ""
    pprof_s = f" pprof={s2['pprof_scrapes']}" if s2.get("pprof_scrapes") else ""
    print(f"pid={s2.get('pid', '?')} uptime={s2.get('uptime_seconds', 0):.0f}s clients={s2.get('clients', 0)} goroutines={rt.get('goroutines', 0)} heap={fmt_bytes(rt.get('heap_live_bytes', 0))}{rss}{fds} alloc_total={fmt_bytes(rt.get('alloc_bytes_total', 0))} gc={rt.get('gc_cycles', 0)}{pprof_s}")
    print(f"irc: tx={irc.get('lines_sent', 0)} rx={irc.get('commands_in', 0)} (privmsg={irc.get('privmsgs_in', 0)}) keepalives={irc.get('keepalives', 0)} write_q_peak={irc.get('write_queue_peak', 0)} write_q_drops={irc.get('write_queue_drops', 0)} cmd_q_peak={irc.get('cmd_queue_peak', 0)} cmd_q_drops={irc.get('cmd_queue_drops', 0)}")
    print(f"boltdb: last_viewed={bolt.get('last_viewed_flushes', 0)} last_event={bolt.get('last_event_flushes', 0)} short_ids={bolt.get('short_id_flushes', 0)} replied={bolt.get('replied_threads_flushes', 0)} errors={bolt.get('errors', 0)}")
    for name in sorted(s2.get("bridges") or {}):
        b = s2["bridges"][name]
        ev, live, sync, api = b.get("events", {}), b.get("live", {}), b.get("last_sync") or {}, b.get("api") or {}
        sync_str = f" sync(login={sync.get('login_ms', 0)}ms ch={sync.get('sync_ms', 0)}ms users={sync.get('users_load_ms', 0)}ms)" if sync else ""
        api_str = f" api(calls={api.get('calls', 0)} err={api.get('errors', 0)} 429={api.get('rate_limits', 0)} time={fmt_ms(api.get('total_ms', 0))})" if api else ""
        print(f"  {name}: sessions={b.get('sessions', 0)} events={ev.get('total', 0)} (msg={ev.get('messages', 0)} typing={ev.get('typing', 0)} status={ev.get('status', 0)} user={ev.get('user_updates', 0)} shed={ev.get('shed', 0)} dedup={ev.get('deduped', 0)}) replay={ev.get('replayed', 0)} reconn={b.get('reconnects', 0)} live(ch={live.get('channels', 0)} joined={live.get('joined_channels', 0)} ghosts={live.get('ghost_users', 0)} users={live.get('bridge_users', 0)} short_ids={live.get('short_ids', 0)}){sync_str}{api_str}")
    if s1 and same_process(s1, s2):
        print_delta("STATS1 -> STATS2 DELTA", s1, s2)
    if base:
        if same_process(base, s2):
            print_delta("BASELINE -> CAPTURE STATS DELTA", base, s2)
        else:
            print_cross_run(base, s2)
PY
fi

if [ -f "$CAPTURE_DIR/cpu.pb.gz" ]; then
	echo "=== CPU (flat, top 15) ==="
	go tool pprof -top -nodecount=15 "$CAPTURE_DIR/cpu.pb.gz"
	echo "=== CPU (cum, top 15) ==="
	go tool pprof -top -cum -nodecount=15 "$CAPTURE_DIR/cpu.pb.gz"
fi

if [ -f "$CAPTURE_DIR/heap1.pb.gz" ] && [ -f "$CAPTURE_DIR/heap2.pb.gz" ]; then
	echo "=== HEAP1 vs HEAP2 INUSE TOTALS ==="
	go tool pprof -top -inuse_space -nodecount=3 "$CAPTURE_DIR/heap1.pb.gz" | sed -n '1,8p'
	echo "---"
	go tool pprof -top -inuse_space -nodecount=3 "$CAPTURE_DIR/heap2.pb.gz" | sed -n '1,8p'

	echo "=== HEAP2 INUSE_SPACE (flat, top 20) ==="
	go tool pprof -top -inuse_space -nodecount=20 "$CAPTURE_DIR/heap2.pb.gz"

	echo "=== HEAP2 ALLOC_SPACE (cum, top 20, make profiling view) ==="
	go tool pprof -alloc_space -top -cum -unit mb "$CAPTURE_DIR/heap2.pb.gz" | awk '!/^[[:space:]]*0[[:space:]]*/ && n < 24 { print; n++ }'

	echo "=== HEAP2 INUSE_SPACE (cum, top 20, make profiling view) ==="
	go tool pprof -inuse_space -top -cum -unit kb "$CAPTURE_DIR/heap2.pb.gz" | awk '!/^[[:space:]]*0[[:space:]]*/ && !/^(File: |Build ID: |Time: )/ && !/%[[:space:]]+5[0-4][0-9](\.[0-9][0-9])?kB / && n < 24 { print; n++ }'

	echo "=== HEAP1 -> HEAP2 ALLOC_SPACE DELTA (top 15) ==="
	go tool pprof -top -alloc_space -diff_base "$CAPTURE_DIR/heap1.pb.gz" -nodecount=15 "$CAPTURE_DIR/heap2.pb.gz"
elif [ -f "$CAPTURE_DIR/heap2.pb.gz" ]; then
	echo "=== HEAP2 INUSE_SPACE (flat, top 20) ==="
	go tool pprof -top -inuse_space -nodecount=20 "$CAPTURE_DIR/heap2.pb.gz"

	echo "=== HEAP2 ALLOC_SPACE (cum, top 20, make profiling view) ==="
	go tool pprof -alloc_space -top -cum -unit mb "$CAPTURE_DIR/heap2.pb.gz" | awk '!/^[[:space:]]*0[[:space:]]*/ && n < 24 { print; n++ }'

	echo "=== HEAP2 INUSE_SPACE (cum, top 20, make profiling view) ==="
	go tool pprof -inuse_space -top -cum -unit kb "$CAPTURE_DIR/heap2.pb.gz" | awk '!/^[[:space:]]*0[[:space:]]*/ && !/^(File: |Build ID: |Time: )/ && !/%[[:space:]]+5[0-4][0-9](\.[0-9][0-9])?kB / && n < 24 { print; n++ }'
fi

if [ -f "$CAPTURE_DIR/mutex.pb.gz" ]; then
	echo "=== MUTEX CONTENTIONS (top 15) ==="
	go tool pprof -top -sample_index=contentions -nodecount=15 "$CAPTURE_DIR/mutex.pb.gz"
fi

if [ -f "$CAPTURE_DIR/block.pb.gz" ]; then
	echo "=== BLOCK DELAY (top 15) ==="
	go tool pprof -top -sample_index=delay -nodecount=15 "$CAPTURE_DIR/block.pb.gz"
fi

if [ -n "$BASELINE_DIR" ]; then
	if [ ! -d "$BASELINE_DIR" ]; then
		echo "warning: baseline directory not found: $BASELINE_DIR" >&2
	else
		if [ -f "$BASELINE_DIR/heap2.pb.gz" ] && [ -f "$CAPTURE_DIR/heap2.pb.gz" ]; then
			echo "=== BASELINE -> CAPTURE INUSE_SPACE DIFF (top 20) ==="
			go tool pprof -top -inuse_space -diff_base "$BASELINE_DIR/heap2.pb.gz" -nodecount=20 "$CAPTURE_DIR/heap2.pb.gz"
		fi
		if [ -f "$BASELINE_DIR/cpu.pb.gz" ] && [ -f "$CAPTURE_DIR/cpu.pb.gz" ]; then
			echo "=== BASELINE -> CAPTURE CPU DIFF (top 15) ==="
			go tool pprof -top -diff_base "$BASELINE_DIR/cpu.pb.gz" -nodecount=15 "$CAPTURE_DIR/cpu.pb.gz"
		fi
	fi
fi
