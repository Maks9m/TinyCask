#!/usr/bin/env bash
# Smoke test of the tinycask binary with the stock redis-cli and
# redis-benchmark (ROADMAP G7 part D; DD 2.1, ARCHITECTURE §9, §12).
#
#   ./scripts/smoke.sh              # or: make smoke
#   SMOKE_PORT=6400 ./scripts/smoke.sh
#
# It builds bin/tinycask, runs it on a fresh temporary directory and checks:
# PING, SET/GET, DEL, a binary value, INFO, COMPACT; kill -9, restart, and
# the data is still there; SIGTERM exits 0; a second instance on the same
# directory fails with "locked"; redis-benchmark completes.
set -euo pipefail

cd "$(dirname "$0")/.."

PORT="${SMOKE_PORT:-6390}"
BIN=bin/tinycask
WORK="$(mktemp -d "${TMPDIR:-/tmp}/tinycask-smoke.XXXXXX")"
DIR="$WORK/data"
LOG="$WORK/server.log"
PID=""

cleanup() {
	if [ -n "$PID" ] && kill -0 "$PID" 2>/dev/null; then
		kill -9 "$PID" 2>/dev/null || true
	fi
	rm -r -- "$WORK"
}
trap cleanup EXIT

fail() {
	echo "smoke: FAIL: $*" >&2
	if [ -s "$LOG" ]; then
		sed 's/^/  server| /' "$LOG" >&2
	fi
	exit 1
}

cli() { redis-cli -p "$PORT" "$@"; }

# expect WANT ARGS...: redis-cli ARGS must print exactly WANT.
expect() {
	local want="$1" got
	shift
	got="$(cli "$@" | tr -d '\r')" || fail "redis-cli $* failed"
	[ "$got" = "$want" ] || fail "redis-cli $*: got '$got', want '$want'"
	echo "ok    $*"
}

# start runs the server in the background and waits until it answers PING.
start() {
	"$BIN" -addr "127.0.0.1:$PORT" -dir "$DIR" >>"$LOG" 2>&1 &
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

# stop_with SIGNAL WANT_CODE: signal the server and check its exit code.
stop_with() {
	local code=0
	kill -"$1" "$PID"
	wait "$PID" || code=$?
	PID=""
	[ "$code" -eq "$2" ] || fail "after SIG$1 the exit code is $code, want $2"
	echo "ok    SIG$1 -> exit $code"
}

for tool in redis-cli redis-benchmark go; do
	command -v "$tool" >/dev/null || fail "$tool is not installed"
done
if [ "$(cli PING 2>/dev/null || true)" = "PONG" ]; then
	fail "port $PORT is already in use; set SMOKE_PORT"
fi

go build -o "$BIN" ./cmd/tinycask
start

expect PONG PING
expect hello PING hello
expect OK SET greeting hello
expect hello GET greeting
expect OK PUT tmp x
expect 1 DEL tmp
expect 0 DELETE tmp
expect "" GET tmp

# A binary value: NUL, CR and LF inside, sent and read back exactly.
printf 'a\000b\r\nc\377' >"$WORK/bin.in"
cli -x SET bin <"$WORK/bin.in" | grep -qx OK || fail "SET of a binary value"
cli --raw GET bin >"$WORK/bin.out"
size="$(wc -c <"$WORK/bin.in" | tr -d ' ')"
head -c "$size" "$WORK/bin.out" | cmp -s - "$WORK/bin.in" || fail "binary value changed"
echo "ok    binary value round trip ($size bytes)"

expect OK COMPACT
info="$(cli INFO | tr -d '\r')"
for line in keys:2 read_only:0 compactions:1; do
	grep -qx "$line" <<<"$info" || fail "INFO lacks '$line': $info"
done
echo "ok    INFO ($(tr '\n' ' ' <<<"$info"))"
cli CONFIG GET save | grep -q unknown_command || fail "CONFIG must be an unknown command"
echo "ok    CONFIG -> unknown_command"

# A process crash: the next start recovers what was acknowledged.
kill -9 "$PID"
wait "$PID" 2>/dev/null || true
PID=""
echo "ok    kill -9"
start
expect hello GET greeting
cli --raw GET bin | head -c "$size" | cmp -s - "$WORK/bin.in" || fail "binary value lost after kill -9"
echo "ok    binary value survived kill -9"

# A second instance on the same directory must refuse to start.
code=0
second="$("$BIN" -addr "127.0.0.1:$((PORT + 1))" -dir "$DIR" 2>&1)" || code=$?
[ "$code" -ne 0 ] || fail "a second instance on $DIR started"
grep -q locked <<<"$second" || fail "second instance did not say 'locked': $second"
echo "ok    second instance refused (exit $code, locked)"

# redis-benchmark sends CONFIG GET first and only warns about the error.
redis-benchmark -p "$PORT" -t set,get,ping -n 10000 -q || fail "redis-benchmark failed"
echo "ok    redis-benchmark"

stop_with TERM 0
start
expect hello GET greeting
stop_with INT 0

echo "smoke: PASS"
