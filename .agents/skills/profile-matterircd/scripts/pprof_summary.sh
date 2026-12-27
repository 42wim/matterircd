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
