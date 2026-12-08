#!/usr/bin/env bash
# End-to-end benchmark of the tinycask binary with the stock redis-benchmark
# (ROADMAP G9 part B; DD 4.1, ARCHITECTURE §13). Report-only: it fails only
# if a tool fails, never on a number. Results go in BENCHMARKS.md.
#
#   ./scripts/bench.sh              # or: make bench-e2e
#   BENCH_REQUESTS=50000 BENCH_MB=20 ./scripts/bench.sh   # a quick run
#
# Scenarios, all with 50 clients, 16-byte keys ("key:" + 12 digits) and
# 256-byte values, sync=interval, the automatic compaction trigger off:
#   1. SET only over BENCH_KEYSPACE keys (this also loads them);
#   2. GET only over the same keys;
#   3. mixed 80% GET / 15% SET / 5% DEL: three redis-benchmark processes
#      at once with 40, 8 and 2 clients and requests in the same shares;
#   4. about BENCH_MB MiB loaded (random keys, about half of it garbage),
#      then the mixed run again as the baseline on that data;
#   5. the same mixed run while COMPACT runs back to back.
# The mixed throughput is all requests over the wall time of the three
# processes; its P99 is the worst of their P99s.
set -euo pipefail

cd "$(dirname "$0")/.."

PORT="${BENCH_PORT:-6391}"
CLIENTS="${BENCH_CLIENTS:-50}"
REQUESTS="${BENCH_REQUESTS:-500000}"
KEYSPACE="${BENCH_KEYSPACE:-100000}"
DATA_MB="${BENCH_MB:-200}"
VALUE=256
RECORD=$((21 + 16 + VALUE)) # header + key + value (DD 2.2.1)
BIN=bin/tinycask
WORK="$(mktemp -d "${TMPDIR:-/tmp}/tinycask-bench.XXXXXX")"
DIR="$WORK/data"
LOG="$WORK/server.log"
PID=""
ROWS=()

cleanup() {
	rm -f -- "$WORK/compacting"
	# Every background job: the server, redis-benchmark runs a failed mixed
	# run left behind, and the COMPACT loop.
	local jobs
	jobs="$(jobs -p)"
	if [ -n "$jobs" ]; then
		kill -9 $jobs 2>/dev/null || true
		wait $jobs 2>/dev/null || true
	fi
	rm -r -- "$WORK"
}
trap cleanup EXIT

fail() {
	echo "bench: FAIL: $*" >&2
	if [ -s "$LOG" ]; then
		tail -20 "$LOG" | sed 's/^/  server| /' >&2
	fi
	exit 1
}

cli() { redis-cli -p "$PORT" "$@"; }
now() { perl -MTime::HiRes=time -e 'printf "%.3f\n", time'; }

start() {
	"$BIN" -addr "127.0.0.1:$PORT" -dir "$DIR" -sync interval -compact-interval 0 >>"$LOG" 2>&1 &
	PID=$!
	for _ in $(seq 1 100); do
		if [ "$(cli PING 2>/dev/null)" = "PONG" ]; then
			return
		fi
		kill -0 "$PID" 2>/dev/null || fail "server exited while starting"
		sleep 0.1
	done
	fail "server did not answer PING on port $PORT"
}

# rb OUT CLIENTS REQUESTS RANGE ARGS...: one redis-benchmark run, CSV to OUT.
rb() {
	local out="$1" clients="$2" n="$3" range="$4"
	shift 4
	redis-benchmark -p "$PORT" -c "$clients" -n "$n" -r "$range" -d "$VALUE" --csv "$@" \
		>"$out" 2>>"$WORK/redis-benchmark.err" || fail "redis-benchmark $* failed"
}

# field CSV COLUMN: one column of the data line of a redis-benchmark CSV
# ("test","rps","avg_latency_ms","min_latency_ms","p50_latency_ms",
# "p95_latency_ms","p99_latency_ms","max_latency_ms").
field() { tail -n 1 "$1" | tr -d '"' | cut -d, -f"$2"; }

# single NAME TEST RANGE: a one-command scenario (SET or GET only).
single() {
	local name="$1" test="$2" range="$3" csv="$WORK/$1.csv"
	rb "$csv" "$CLIENTS" "$REQUESTS" "$range" -t "$test"
	ROWS+=("| $name | $CLIENTS | $REQUESTS | $(field "$csv" 2) | $(field "$csv" 5) | $(field "$csv" 7) | |")
	echo "done  $name"
}

# mixed NAME RANGE NOTE: 80/15/5 GET/SET/DEL from three processes at once.
mixed() {
	local name="$1" range="$2" note="$3"
	local gets=$((REQUESTS * 80 / 100)) sets=$((REQUESTS * 15 / 100)) dels=$((REQUESTS * 5 / 100))
	local gc=$((CLIENTS * 80 / 100)) sc=$((CLIENTS * 16 / 100))
	local dc=$((CLIENTS - gc - sc))
	local t0 t1 p99 g s d
	t0="$(now)"
	rb "$WORK/$name-get.csv" "$gc" "$gets" "$range" -t get &
	g=$!
	rb "$WORK/$name-set.csv" "$sc" "$sets" "$range" -t set &
	s=$!
	rb "$WORK/$name-del.csv" "$dc" "$dels" "$range" DEL "key:__rand_int__" &
	d=$!
	wait "$g" && wait "$s" && wait "$d" || fail "mixed run $name"
	t1="$(now)"
	p99="$(for op in get set del; do field "$WORK/$name-$op.csv" 7; done | sort -g | tail -n 1)"
	local rps
	rps="$(perl -e "printf '%.0f', ($gets + $sets + $dels) / ($t1 - $t0)")"
	ROWS+=("| $name | $CLIENTS | $((gets + sets + dels)) | $rps | GET $(field "$WORK/$name-get.csv" 5) | $p99 (GET $(field "$WORK/$name-get.csv" 7)) | $note |")
	echo "done  $name"
}

info() { cli INFO | tr -d '\r' | grep "^$1:" | cut -d: -f2; }

for tool in redis-cli redis-benchmark go perl; do
	command -v "$tool" >/dev/null || fail "$tool is not installed"
done
if [ "$(cli PING 2>/dev/null || true)" = "PONG" ]; then
	fail "port $PORT is already in use; set BENCH_PORT"
fi

go build -o "$BIN" ./cmd/tinycask
start
echo "bench: server on 127.0.0.1:$PORT, data in $DIR"

single set-only set "$KEYSPACE"
single get-only get "$KEYSPACE"
mixed mixed "$KEYSPACE" ""

# A fresh directory, then about DATA_MB MiB: twice as many random SETs as
# keys, so about half of the records end up superseded.
kill -TERM "$PID"
wait "$PID" || fail "server did not exit cleanly on SIGTERM"
PID=""
DIR="$WORK/data-big"
start
big=$((DATA_MB * 1048576 / (2 * RECORD)))
rb "$WORK/load.csv" "$CLIENTS" $((2 * big)) "$big" -t set
echo "done  load ($(info disk_bytes) bytes on disk, garbage ratio $(info garbage_ratio))"
mixed mixed-big "$big" "baseline, $DATA_MB MiB"

before="$(info compactions)"
touch "$WORK/compacting"
(
	while [ -e "$WORK/compacting" ]; do
		cli COMPACT >/dev/null || exit 1
	done
) &
loop=$!
mixed mixed-compacting "$big" "COMPACT back to back"
rm -f -- "$WORK/compacting"
wait "$loop" || fail "COMPACT loop"
merges=$(($(info compactions) - before))
ROWS[${#ROWS[@]} - 1]="${ROWS[${#ROWS[@]} - 1]% |} ($merges merges) |"

kill -TERM "$PID"
wait "$PID" || fail "server did not exit cleanly on SIGTERM"
PID=""

echo
echo "## End to end ($(date -u +%Y-%m-%d), $(uname -sm), sync=interval, $(redis-benchmark --version | cut -d' ' -f1-2))"
echo
echo "| Scenario | Clients | Requests | ops/s | P50 ms | P99 ms | Note |"
echo "| --- | ---: | ---: | ---: | ---: | ---: | --- |"
printf '%s\n' "${ROWS[@]}"
echo
echo "bench: PASS"
