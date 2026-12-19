#!/usr/bin/env python3
"""Extract privacy-safe per-bridge login/sync timings and API counts from a matterircd --debug log.

Strictly skips all PRIVMSG lines so chat message content is never printed.
"""

import collections
import re
import sys

MILESTONE_PATTERNS = [
    r"Running version ",
    r"Listening on ",
    r"New connection:",
    r"NOTICE \* :\*\*\* login OK",
    r"NOTICE \* :\*\*\* initial .* sync completed",
    r"NOTICE \* :\*\*\* starting channel synchronization",
    r"NOTICE \* :\*\*\* channel synchronization completed",
    r"NOTICE \* :\*\*\* loaded \d+(?: of \d+)? users",
    r"NOTICE \* :\*\*\* Remote status:",
    r"bridge not ready yet",
    r"initial sync processed in ",
    r"Synced \d+ conversations",
    r"users\.list stopped after",
]

API_LINE_RE = re.compile(
    r'level=\w+ msg="([^"]+)" prefix="([^"]+: API)"'
)
MILESTONE_RE = re.compile("|".join(MILESTONE_PATTERNS))
TS_RE = re.compile(r'time="([^"]+)"')
NOTICE_RE = re.compile(r'-> ":([^ ]+) NOTICE \* :\*\*\* ([^"]+)"')


def normalize_api_call(msg: str) -> str:
    # Normalize IDs/query tokens while preserving dotted RPC names like users.conversations.
    msg = re.sub(r"\?[^: ]+", "?...", msg)
    msg = re.sub(r"/@[^/ ]+(?=/|: | |$)", "/<mxid>", msg)
    msg = re.sub(r"/![^/ ]+(?=/|: | |$)", "/<room-id>", msg)
    msg = re.sub(r"/19:[^/ :]+(?=/|:| |$)", "/<thread-id>", msg)
    msg = re.sub(r"/(?=[0-9a-zA-Z_-]*\d)[0-9a-zA-Z_-]{16,}(?=/|:| |$)", "/<id>", msg)
    # Strip trailing timing "(123ms)" or "(1.23s)" and sequence "#0"
    msg = re.sub(r"\s+\([0-9.]+m?s\)$", "", msg)
    msg = re.sub(r"\s+#\d+$", "", msg)
    return msg


def main() -> int:
    if len(sys.argv) != 2:
        print(f"usage: {sys.argv[0]} <matterircd-debug.log>", file=sys.stderr)
        return 2

    log_path = sys.argv[1]
    api_counts: dict[str, collections.Counter[str]] = collections.defaultdict(
        collections.Counter
    )
    connections = 0
    last_ts = ""

    try:
        log_file = open(log_path, encoding="utf-8", errors="replace")
    except OSError as exc:
        print(f"error: cannot open {log_path}: {exc}", file=sys.stderr)
        return 1

    print("=== LOGIN & SYNC MILESTONES ===")
    with log_file as f:
        for line_no, raw in enumerate(f, 1):
            # Never inspect or print PRIVMSG lines.
            if "PRIVMSG" in raw:
                continue

            ts_match = TS_RE.search(raw)
            if ts_match:
                last_ts = ts_match.group(1)

            if "New connection:" in raw:
                connections += 1

            api_match = API_LINE_RE.search(raw)
            if api_match:
                endpoint = normalize_api_call(api_match.group(1))
                prefix = api_match.group(2)
                api_counts[prefix][endpoint] += 1

            if MILESTONE_RE.search(raw):
                ts = ts_match.group(1) if ts_match else ""
                notice = NOTICE_RE.search(raw)
                if notice:
                    print(f"{line_no:5d} [{ts}] {notice.group(1)}: {notice.group(2)}")
                else:
                    msg_match = re.search(r'msg="([^"]+)"', raw)
                    msg = msg_match.group(1) if msg_match else raw.strip()
                    print(f"{line_no:5d} [{ts}] {msg[:200]}")

    print("\n=== SUMMARY ===")
    print(f"Connections seen: {connections}")
    print(f"Last log timestamp: {last_ts}")

    if api_counts:
        print("\n=== API CALL COUNTS BY CLIENT ===")
        for prefix in sorted(api_counts):
            total = sum(api_counts[prefix].values())
            print(f"\n[{prefix}] (total: {total})")
            for endpoint, count in api_counts[prefix].most_common(15):
                print(f"  {count:4d}x  {endpoint}")

    return 0


if __name__ == "__main__":
    raise SystemExit(main())
