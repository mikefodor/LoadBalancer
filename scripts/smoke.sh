#!/usr/bin/env bash
# Smoke-test environment for the load balancer: two demo backends and lb.
# See docs/smoke-test.md.
#
#   scripts/smoke.sh up      start everything and keep it running until Ctrl-C
#   scripts/smoke.sh check   start everything, run the checks, stop, exit 0 or 1
#
# Needs only go and curl. Ports: LB_PORT (8080), B1_PORT (9001), B2_PORT (9002).
# Needs bash 5.3 or newer: older bash does not run a second INT trap during
# cleanup, so a second Ctrl-C could not trigger the SIGKILL backstop for lb.

# Checked before anything starts, with syntax that older bash also parses.
if [ "${BASH_VERSINFO[0]}" -lt 5 ] || { [ "${BASH_VERSINFO[0]}" -eq 5 ] && [ "${BASH_VERSINFO[1]}" -lt 3 ]; }; then
	echo "smoke.sh needs bash 5.3 or newer; this is bash $BASH_VERSION (e.g. run it with /usr/local/bin/bash)" >&2
	exit 1
fi
set -euo pipefail

LB_PORT=${LB_PORT:-8080}
B1_PORT=${B1_PORT:-9001}
B2_PORT=${B2_PORT:-9002}
# Upper bound for every wait, in seconds. Failover needs fall (2) x interval
# (1s) plus one probe timeout, so 15s leaves a wide margin.
WAIT_SECS=${WAIT_SECS:-15}

ROOT=$(cd "$(dirname "$0")/.." && pwd)
TMP_ROOT=${TMPDIR:-/tmp}
WORK=$(mktemp -d "${TMP_ROOT%/}/lb-smoke.XXXXXX")
PID_A="" PID_B="" PID_LB="" PID_TAIL=""
FAILED=0
STATUS=0

MODE=""

# cleanup runs on every exit. lb goes first: Ctrl-C already sent it SIGINT, and
# killing it now would cut its drain short, so we wait for the drain (up to
# WAIT_SECS). A second Ctrl-C during that wait also reaches lb, which then
# exits 130 on its own: lb keeps catching SIGINT even though background
# children of this script start with SIGINT ignored. As a backstop, a second
# Ctrl-C or SIGTERM to this script sends lb SIGKILL if it is still running.
# Then the other processes are stopped, each wait bounded by WAIT_SECS so a
# process that ignores TERM cannot hang the exit.
FORCE=0
forced_or_dead() { [ "$FORCE" = 1 ] || ! alive "$1"; }
cleanup() {
	local p rest=""
	# Record a second signal instead of exiting, so cleanup always finishes.
	trap 'FORCE=1' INT TERM
	if [ -n "$PID_LB" ] && alive "$PID_LB"; then
		# Give a signal that already reached lb a moment to show in its log. Only
		# if lb is not shutting down (SIGTERM to this script, a failed check) do
		# we start the shutdown ourselves.
		wait_for 1 logged_or_dead lb "shutdown started" "$PID_LB" || true
		if [ "$FORCE" = 0 ] && alive "$PID_LB" && ! logged lb "shutdown started"; then
			kill -INT "$PID_LB" 2>/dev/null || true
		fi
		wait_for "$WAIT_SECS" forced_or_dead "$PID_LB" || true
		if alive "$PID_LB"; then
			kill -KILL "$PID_LB" 2>/dev/null || true
		fi
		STATUS=0
		wait "$PID_LB" 2>/dev/null || STATUS=$?
		if [ "$MODE" = up ]; then
			# lb's shutdown lines already came through the live tail.
			log "lb exited with $STATUS"
		fi
	fi
	for p in $PID_TAIL $PID_A $PID_B; do
		if alive "$p"; then
			kill -TERM "$p" 2>/dev/null || true
			rest="$rest $p"
		fi
	done
	# shellcheck disable=SC2086 # rest is a space-separated list of PIDs
	wait_for "$WAIT_SECS" all_dead $rest || true
	for p in $rest; do
		kill -KILL "$p" 2>/dev/null || true
	done
	for p in $PID_TAIL $PID_A $PID_B; do
		wait "$p" 2>/dev/null || true
	done
	rm -rf "$WORK"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

log() { printf '%s\n' "$*"; }
pass() { log "PASS: $*"; }
fail() {
	log "FAIL: $*"
	FAILED=1
}

show_logs() {
	local f
	for f in "$WORK"/*.log; do
		[ -e "$f" ] || continue
		log "--- last lines of $(basename "$f")"
		tail -n 20 "$f"
	done
}

# die reports a failed step that later steps depend on, shows the logs, exits.
die() {
	fail "$*"
	show_logs
	exit 1
}

# wait_for SECS CMD...: run CMD every 100ms until it succeeds; return 1 after
# SECS. Polls a condition, so it waits only as long as the state needs.
wait_for() {
	local secs=$1
	shift
	local deadline=$((SECONDS + secs))
	until "$@"; do
		if [ "$SECONDS" -ge "$deadline" ]; then
			return 1
		fi
		sleep 0.1
	done
}

alive() { kill -0 "$1" 2>/dev/null; }
dead() { ! alive "$1"; }
# all_dead PID...: none of the PIDs is running (true for an empty list).
all_dead() {
	local p
	for p in "$@"; do
		if alive "$p"; then return 1; fi
	done
	return 0
}
# logged NAME PATTERN: the process log NAME.log has a line matching PATTERN.
logged() { grep -q -- "$2" "$WORK/$1.log"; }
# logged_or_dead NAME PATTERN PID: also stop waiting if the process died.
logged_or_dead() { logged "$1" "$2" || ! alive "$3"; }

# stop_wait PID SIG: send SIG and wait for PID to exit, killing it after
# WAIT_SECS. Sets STATUS to its exit status. Not for use in $(...): a subshell
# cannot wait for this shell's children. It polls against a deadline instead of
# running a background sleep, so there is nothing to orphan.
stop_wait() {
	local pid=$1 sig=$2
	STATUS=0
	kill -"$sig" "$pid"
	wait_for "$WAIT_SECS" dead "$pid" || kill -KILL "$pid" 2>/dev/null || true
	wait "$pid" || STATUS=$?
}

build() {
	log "building lb and demo-backend into $WORK"
	(cd "$ROOT" && go build -o "$WORK/lb" ./cmd/lb && go build -o "$WORK/demo-backend" ./cmd/demo-backend) ||
		die "build"
}

# write_config: examples/lb.json with the ports replaced by the env overrides.
write_config() {
	sed -e "s/127\.0\.0\.1:8080/127.0.0.1:$LB_PORT/" \
		-e "s/127\.0\.0\.1:9001/127.0.0.1:$B1_PORT/" \
		-e "s/127\.0\.0\.1:9002/127.0.0.1:$B2_PORT/" \
		"$ROOT/examples/lb.json" >"$WORK/lb.json"
}

# start_backend NAME PORT: start a demo backend, wait until it listens.
# Sets PID_A or PID_B.
start_backend() {
	local name=$1 port=$2 pid
	# Ctrl-C signals the terminal's whole foreground process group. With job
	# control on, the backend gets its own group, so only lb gets SIGINT and the
	# backends keep serving while lb drains; cleanup stops them after lb exits.
	# Ignoring SIGINT would not help: Go's signal.NotifyContext re-enables it.
	# Keep the window this small: with -m on, every command gets its own group.
	set -m
	"$WORK/demo-backend" -addr "127.0.0.1:$port" -name "$name" 2>"$WORK/$name.log" &
	pid=$!
	set +m
	if [ "$name" = a ]; then PID_A=$pid; else PID_B=$pid; fi
	wait_for "$WAIT_SECS" logged_or_dead "$name" "listening on" "$pid" || true
	if ! { logged "$name" "listening on" && alive "$pid"; }; then
		die "backend $name did not start on port $port (port in use? set B1_PORT/B2_PORT)"
	fi
}

start_all() {
	build
	write_config
	start_backend a "$B1_PORT"
	start_backend b "$B2_PORT"
	"$WORK/lb" -config "$WORK/lb.json" 2>"$WORK/lb.log" &
	PID_LB=$!
	wait_for "$WAIT_SECS" logged_or_dead lb "msg=listening" "$PID_LB" || true
	if ! { logged lb "msg=listening" && alive "$PID_LB"; }; then
		die "lb did not start listening on port $LB_PORT (port in use? set LB_PORT)"
	fi
}

lb_url() { echo "http://127.0.0.1:$LB_PORT/"; }

# requests N: send N GETs to the lb; prints "status:body" for each, space
# separated (status 000 when there was no answer).
requests() {
	local _ code body out=""
	for _ in $(seq 1 "$1"); do
		code=$(curl -s -o "$WORK/body" -w '%{http_code}' --max-time 5 "$(lb_url)") || true
		body=""
		if [ -f "$WORK/body" ]; then
			body=$(tr -d '\n' <"$WORK/body")
			rm -f "$WORK/body"
		fi
		out="$out $code:$body"
	done
	echo "${out# }"
}

cmd_up() {
	MODE=up
	start_all
	log ""
	log "Running: backend a on $B1_PORT, backend b on $B2_PORT, lb on $LB_PORT."
	log "Try:     curl -si $(lb_url)"
	log "Config:  $WORK/lb.json"
	log "Stop with Ctrl-C. Logs follow."
	log ""
	tail -n +1 -f "$WORK/a.log" "$WORK/b.log" "$WORK/lb.log" &
	PID_TAIL=$!
	wait "$PID_LB" || true
}

cmd_check() {
	local got

	start_all
	pass "startup: backends a ($B1_PORT) and b ($B2_PORT) up; lb listening on $LB_PORT"

	got=$(requests 4)
	if [ "$got" = "200:a 200:b 200:a 200:b" ]; then
		pass "round robin: $got"
	else
		fail "round robin: got '$got', want '200:a 200:b 200:a 200:b'"
	fi

	stop_wait "$PID_A" TERM
	PID_A=""
	[ "$STATUS" = 0 ] || fail "backend a exited with $STATUS after SIGTERM, want 0"
	wait_for "$WAIT_SECS" logged lb "backend is unhealthy.*127.0.0.1:$B1_PORT" ||
		die "failover: lb did not mark backend a unhealthy within ${WAIT_SECS}s"
	got=$(requests 4)
	if [ "$got" = "200:b 200:b 200:b 200:b" ]; then
		pass "failover: a stopped and marked unhealthy; $got"
	else
		fail "failover: got '$got', want '200:b 200:b 200:b 200:b'"
	fi

	stop_wait "$PID_B" TERM
	PID_B=""
	[ "$STATUS" = 0 ] || fail "backend b exited with $STATUS after SIGTERM, want 0"
	wait_for "$WAIT_SECS" logged lb "backend is unhealthy.*127.0.0.1:$B2_PORT" ||
		die "all down: lb did not mark backend b unhealthy within ${WAIT_SECS}s"
	got=$(requests 1)
	if [ "${got%%:*}" = 503 ]; then
		pass "all down: $got"
	else
		fail "all down: got '$got', want status 503"
	fi

	stop_wait "$PID_LB" INT
	PID_LB=""
	if [ "$STATUS" = 0 ] && logged lb "msg=drained"; then
		pass "shutdown: SIGINT, lb drained and exited 0"
	else
		fail "shutdown: lb exited with $STATUS after SIGINT, want 0 after \"drained\""
	fi

	if [ "$FAILED" -ne 0 ]; then
		show_logs
		log "smoke check FAILED"
		exit 1
	fi
	log "smoke check passed"
}

case "${1:-}" in
up) cmd_up ;;
check) cmd_check ;;
*)
	echo "usage: $0 up|check" >&2
	exit 2
	;;
esac
