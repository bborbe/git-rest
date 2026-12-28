#!/usr/bin/env bash
# sc3-load-harness.sh — SC3 load harness for the lock-path mutex fix
# (spec 029-bug-lock-attempt-mutex-hold, task SC3).
#
# Runs a real git-rest binary against a temporary bare origin whose
# pre-receive hook slows every lock and release push to SLOW_PUSH_SECONDS
# (default 115 s — just under the 120 s lockPushTimeout), then drives
# sustained POST /api/v1/locks traffic for DURATION (default 60m):
#
#   - a held lock on tasks/held.md, probed every PROBE_INTERVAL seconds with a
#     foreign lock_id (a 409 lock-held, no push) — the mutex pressure that
#     starved the background flush before the fix;
#   - a take/release cycle on tasks/cycle.md whose slowed pushes are parked
#     while an ordinary write is staged: the background flush must complete
#     during the parked lock push (the parked push is then rejected
#     non-fast-forward and retried on the fresh head).
#
# The generator is the only writer. At the end it counts the run's log lines
# and prints a PASS/FAIL summary:
#   - POST /api/v1/locks per 10 min (must be >= 31)
#   - `git-rest: push succeeded` (>= 1) and the slowest push duration
#     (must confirm the ~120 s slowdown)
#   - `git-rest: flushed pending writes` with push=ok (>= 1)
#   - `pull skipped: flush still running at pull deadline` (must be 0)
#   - `fetch first` (must be 0)
#
# Env:
#   DURATION=60m          run length (Ns / Nm / Nh)
#   SLOW_PUSH_SECONDS=115 hook sleep for lock/release pushes (keep < 120)
#   PROBE_INTERVAL=10     seconds between held-lock POST probes
#   GIT_REST_BIN=         prebuilt binary (default: go build this checkout)
#   KEEP_WORKDIR=1        keep the temp workdir and print its path
#
# Requires bash, git, curl, go (unless GIT_REST_BIN is set) and python3 for
# the free-port pick (RANDOM fallback without it).
set -euo pipefail

die() {
	echo "ERROR: $*" >&2
	exit 1
}

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"

DURATION="${DURATION:-60m}"
SLOW_PUSH_SECONDS="${SLOW_PUSH_SECONDS:-115}"
PROBE_INTERVAL="${PROBE_INTERVAL:-10}"
KEEP_WORKDIR="${KEEP_WORKDIR:-0}"

# parse_duration converts Ns / Nm / Nh (plain seconds also accepted) to seconds.
parse_duration() {
	local value="$1" digits unit
	case "${value}" in
	*h) unit=3600; digits="${value%h}" ;;
	*m) unit=60; digits="${value%m}" ;;
	*s) unit=1; digits="${value%s}" ;;
	*) unit=1; digits="${value}" ;;
	esac
	printf '%s' "${digits}" | grep -Eq '^[0-9]+$' ||
		die "DURATION must be Ns, Nm or Nh (got '${value}')"
	echo $(( digits * unit ))
}
DURATION_SECONDS="$(parse_duration "${DURATION}")"
[ "${DURATION_SECONDS}" -ge 60 ] || die "DURATION must be at least 60s (got '${DURATION}')"
printf '%s' "${SLOW_PUSH_SECONDS}" | grep -Eq '^[1-9][0-9]*$' ||
	die "SLOW_PUSH_SECONDS must be a positive integer (got '${SLOW_PUSH_SECONDS}')"
[ "${SLOW_PUSH_SECONDS}" -lt 120 ] ||
	die "SLOW_PUSH_SECONDS must stay under the 120 s lockPushTimeout (got '${SLOW_PUSH_SECONDS}')"
printf '%s' "${PROBE_INTERVAL}" | grep -Eq '^[1-9][0-9]*$' ||
	die "PROBE_INTERVAL must be a positive integer (got '${PROBE_INTERVAL}')"

# Allocate a free localhost port unless PORT was supplied.
if [ -n "${PORT:-}" ]; then
	port="${PORT}"
elif command -v python3 >/dev/null 2>&1; then
	port="$(python3 -c 'import socket; s=socket.socket(); s.bind(("127.0.0.1",0)); print(s.getsockname()[1]); s.close()')"
else
	port=$(( (RANDOM % 10000) + 40000 ))
fi
printf '%s' "${port}" | grep -Eq '^[0-9]+$' || die "PORT must be a number (got '${port}')"

tmp="$(mktemp -d "${TMPDIR:-/tmp}/sc3-load-harness.XXXXXX")"
origin="${tmp}/origin.git"
seed="${tmp}/seed"
work="${tmp}/work"
server_log="${tmp}/server.log"
posts_log="${tmp}/posts.log"
probes_log="${tmp}/probes.log"
base_url="http://127.0.0.1:${port}"
: >"${posts_log}"
: >"${probes_log}"

server_pid=""
probe_pid=""
# shellcheck disable=SC2317  # invoked indirectly by the EXIT trap
cleanup() {
	if [ -n "${probe_pid}" ]; then
		kill "${probe_pid}" 2>/dev/null || true
		wait "${probe_pid}" 2>/dev/null || true
	fi
	if [ -n "${server_pid}" ]; then
		kill "${server_pid}" 2>/dev/null || true
		wait "${server_pid}" 2>/dev/null || true
	fi
	if [ "${KEEP_WORKDIR}" = "1" ]; then
		echo "workdir kept: ${tmp}"
	else
		rm -rf "${tmp}"
	fi
}
trap cleanup EXIT

# --- binary under test -------------------------------------------------------
if [ -n "${GIT_REST_BIN:-}" ]; then
	bin="${GIT_REST_BIN}"
	[ -x "${bin}" ] || die "GIT_REST_BIN '${bin}' is not executable"
else
	bin="${tmp}/git-rest"
	(cd "${REPO_ROOT}" && go build -o "${bin}" .) || die "go build failed"
fi

# --- seed a temporary bare origin -------------------------------------------
git init --bare -q "${origin}" || die "git init --bare failed"
git init -q "${seed}" || die "git init seed failed"
git -C "${seed}" config user.email harness@example.com
git -C "${seed}" config user.name sc3-load-harness
git -C "${seed}" checkout -q -b main
mkdir -p "${seed}/tasks"
printf -- '---\ntitle: Held Task\nstatus: in_progress\nphase: execution\n---\n\n# Held\n\nheld\n' >"${seed}/tasks/held.md"
printf -- '---\ntitle: Cycle Task\nstatus: in_progress\nphase: execution\n---\n\n# Cycle\n\ncycle\n' >"${seed}/tasks/cycle.md"
printf -- '---\ntitle: Ordinary Task\nstatus: todo\nphase: execution\n---\n\n# Ordinary\n\ninitial\n' >"${seed}/tasks/ordinary.md"
git -C "${seed}" add tasks
git -C "${seed}" commit -q -m 'seed'
git -C "${seed}" push -q "${origin}" HEAD:main || die "push seed failed"
git -C "${origin}" symbolic-ref HEAD refs/heads/main
git -C "${origin}" config user.email harness@example.com
git -C "${origin}" config user.name sc3-load-harness

# Pre-receive hook: sleep SLOW_PUSH_SECONDS on lock and release commits only;
# every other commit passes through immediately.
cat >"${origin}/hooks/pre-receive" <<HOOK
#!/bin/sh
block=0
while read old new ref; do
	msg=\$(git log -1 --format=%s "\$new" 2>/dev/null)
	case "\$msg" in
	'git-rest: lock '*|'git-rest: release '*) block=1 ;;
	esac
done
if [ "\$block" = "1" ]; then
	sleep ${SLOW_PUSH_SECONDS}
fi
exit 0
HOOK
chmod 0755 "${origin}/hooks/pre-receive"
# A global core.hooksPath would bypass the repo's hooks directory; pin it.
git -C "${origin}" config core.hooksPath hooks

git clone -q "${origin}" "${work}" || die "git clone failed"
git -C "${work}" config user.email harness@example.com
git -C "${work}" config user.name sc3-load-harness

# --- boot the server ---------------------------------------------------------
"${bin}" \
	-v=1 \
	--repo="${work}" \
	--listen="127.0.0.1:${port}" \
	--git-user-name=sc3-load-harness \
	--git-user-email=harness@example.com \
	--lock-enabled=true \
	--pull-interval=30s \
	--pull-timeout=60s \
	--flush-timeout=10m \
	--write-coalesce=true \
	--write-coalesce-delay=30s \
	--write-coalesce-max-delay=120s \
	--gc-interval=0 \
	--mem-report-interval=0 \
	>"${server_log}" 2>&1 &
server_pid=$!

wait_for_healthz() {
	local attempt=0
	while [ "${attempt}" -lt 150 ]; do
		if curl -fsS -o /dev/null "${base_url}/healthz" 2>/dev/null; then
			return 0
		fi
		if ! kill -0 "${server_pid}" 2>/dev/null; then
			echo "--- server log ---" >&2
			cat "${server_log}" >&2 || true
			die "server exited before /healthz became ready"
		fi
		attempt=$((attempt + 1))
		sleep 0.2
	done
	echo "--- server log ---" >&2
	cat "${server_log}" >&2 || true
	die "/healthz did not become ready"
}
wait_for_healthz

# lock_body builds a LockRequest JSON body for path with lock_id and keys.
lock_body() {
	printf '{"lock_cluster":"harness","lock_job":"sc3-load","lock_id":"%s","lock_valid_until":"2099-01-01T00:00:00Z","lock_keys":[%s]}' "$1" "$2"
}

# post_lock takes a lock on path. The slow lock push outlasts the server's
# 60 s WriteTimeout, so the response may be an empty reply: the outcome is
# verified by wait_lock_state instead. Every call is recorded in posts_log.
post_lock() {
	local path="$1" lock_id="$2" keys="$3" code
	code="$(curl -sS -m 400 -o /dev/null -w '%{http_code}' \
		-X POST "${base_url}/api/v1/locks/${path}" \
		-H 'Content-Type: application/json' \
		-d "$(lock_body "${lock_id}" "${keys}")" 2>/dev/null)" || code='000'
	[ -n "${code}" ] || code='000'
	echo "$(date +%s) ${path} ${lock_id} ${code}" >>"${posts_log}"
}

# delete_lock releases path with lock_id. Same WriteTimeout caveat as post_lock.
delete_lock() {
	local path="$1" lock_id="$2" code
	code="$(curl -sS -m 400 -o /dev/null -w '%{http_code}' \
		-X DELETE "${base_url}/api/v1/locks/${path}?lock_id=${lock_id}" 2>/dev/null)" ||
		code='000'
	[ -n "${code}" ] || code='000'
	echo "$(date +%s) ${path} ${lock_id} release ${code}" >>"${posts_log}"
}

# read_lock prints the GET /api/v1/locks/{path} response body.
read_lock() {
	curl -sS -m 15 "${base_url}/api/v1/locks/$1" 2>/dev/null || true
}

# wait_lock_state polls GET until the path's lock_id equals want.
wait_lock_state() {
	local path="$1" want="$2" timeout="$3" deadline
	deadline=$(( $(date +%s) + timeout ))
	while [ "$(date +%s)" -lt "${deadline}" ]; do
		case "$(read_lock "${path}")" in
		*"\"lock_id\":\"${want}\""*) return 0 ;;
		esac
		sleep 2
	done
	return 1
}

# wait_unlocked polls GET until the path carries no lock_id.
wait_unlocked() {
	local path="$1" timeout="$2" deadline body
	deadline=$(( $(date +%s) + timeout ))
	while [ "$(date +%s)" -lt "${deadline}" ]; do
		body="$(read_lock "${path}")"
		case "${body}" in
		*'"lock_id":""'*) return 0 ;;
		esac
		sleep 2
	done
	return 1
}

# write_ordinary writes tasks/ordinary.md with the given marker text.
write_ordinary() {
	local marker="$1"
	printf -- '---\ntitle: Ordinary Task\nstatus: todo\nphase: execution\n---\n\n# Ordinary\n\n%s\n' "${marker}" |
		curl -sS -m 30 -o /dev/null -X POST "${base_url}/api/v1/files/tasks/ordinary.md" \
			-H 'Content-Type: text/markdown' --data-binary @- 2>/dev/null || true
}

flushed_ok_count() {
	grep 'git-rest: flushed pending writes' "${server_log}" 2>/dev/null | grep -c 'push=ok' || true
}

# wait_flushed polls until the flushed-with-push=ok count reaches want.
wait_flushed() {
	local want="$1" timeout="$2" deadline
	deadline=$(( $(date +%s) + timeout ))
	while [ "$(date +%s)" -lt "${deadline}" ]; do
		[ "$(flushed_ok_count)" -ge "${want}" ] && return 0
		sleep 2
	done
	return 1
}

start_ts="$(date +%s)"
deadline=$(( start_ts + DURATION_SECONDS ))

echo "sc3-load-harness: starting (duration=${DURATION}, slow_push=${SLOW_PUSH_SECONDS}s, probe_interval=${PROBE_INTERVAL}s, port=${port})"

# --- 1. held lock (the probe target) ----------------------------------------
post_lock tasks/held.md held-1 '"held"'
wait_lock_state tasks/held.md held-1 240 || die "held lock did not land; server log: ${server_log}"

# --- 2. probe loop: one POST /api/v1/locks every PROBE_INTERVAL seconds -----
(
	n=0
	while [ "$(date +%s)" -lt "${deadline}" ]; do
		n=$((n + 1))
		code="$(curl -sS -m 30 -o /dev/null -w '%{http_code}' \
			-X POST "${base_url}/api/v1/locks/tasks/held.md" \
			-H 'Content-Type: application/json' \
			-d "$(lock_body "probe-${n}-$(date +%s)" '"held"')" 2>/dev/null)" || code='000'
		[ -n "${code}" ] || code='000'
		echo "$(date +%s) ${code}" >>"${probes_log}"
		sleep "${PROBE_INTERVAL}"
	done
) &
probe_pid=$!

# --- 3. take/release cycle with a flush landing during the parked push ------
cycles=0
take_ok=0
release_ok=0
flush_misses=0
while [ "$(date +%s)" -lt "${deadline}" ]; do
	cycles=$((cycles + 1))
	lock_id="cycle-${cycles}-$(date +%s)"
	before_flushed="$(flushed_ok_count)"
	post_lock tasks/cycle.md "${lock_id}" '"cycle"' &
	take_pid=$!
	sleep 10
	write_ordinary "updated ${cycles}"
	wait "${take_pid}" || true
	if wait_lock_state tasks/cycle.md "${lock_id}" 240; then
		take_ok=$((take_ok + 1))
	else
		echo "cycle ${cycles}: take lock ${lock_id} did not land" >&2
	fi
	delete_lock tasks/cycle.md "${lock_id}"
	if wait_unlocked tasks/cycle.md 240; then
		release_ok=$((release_ok + 1))
	else
		echo "cycle ${cycles}: release of ${lock_id} did not land" >&2
	fi
	if ! wait_flushed $((before_flushed + 1)) 180; then
		flush_misses=$((flush_misses + 1))
		echo "cycle ${cycles}: no flushed pending writes (push=ok) yet" >&2
	fi
done
end_ts="$(date +%s)"
elapsed=$((end_ts - start_ts))

kill "${probe_pid}" 2>/dev/null || true
wait "${probe_pid}" 2>/dev/null || true
probe_pid=""
sleep 2

# --- 4. summary --------------------------------------------------------------
posts_total=$(( $(wc -l <"${posts_log}" | tr -d ' ') + $(wc -l <"${probes_log}" | tr -d ' ') ))
probes_total="$(wc -l <"${probes_log}" | tr -d ' ')"
probes_409="$(grep -c ' 409$' "${probes_log}" || true)"
rate_per_10min="$(awk -v n="${posts_total}" -v s="${elapsed}" 'BEGIN { if (s > 0) printf "%.1f", n * 600 / s; else print "0" }')"
push_succeeded="$(grep -c 'git-rest: push succeeded operation=' "${server_log}" || true)"
push_retried="$(grep -c 'git-rest: push succeeded after retry' "${server_log}" || true)"
flushed_ok="$(flushed_ok_count)"
pull_skipped="$(grep -c 'pull skipped: flush still running at pull deadline' "${server_log}" || true)"
fetch_first="$(grep -c 'fetch first' "${server_log}" || true)"
lock_rejected="$(grep -c 'lock push rejected' "${server_log}" || true)"
release_rejected="$(grep -c 'release push rejected' "${server_log}" || true)"
max_push_seconds="$(awk '
function gosec(d,   t, v) {
	t = 0
	while (match(d, /[0-9.]+(ms|s|m|h)/)) {
		v = substr(d, RSTART, RLENGTH)
		d = substr(d, RSTART + RLENGTH)
		if (v ~ /ms$/) t += substr(v, 1, length(v) - 2) / 1000
		else if (v ~ /s$/) t += substr(v, 1, length(v) - 1)
		else if (v ~ /m$/) t += substr(v, 1, length(v) - 1) * 60
		else if (v ~ /h$/) t += substr(v, 1, length(v) - 1) * 3600
	}
	return t
}
/git-rest: push succeeded operation=/ {
	if (match($0, /duration=[^ ]+/)) {
		s = gosec(substr($0, RSTART + 9, RLENGTH - 9))
		if (s > max) max = s
	}
}
END { printf "%.1f", max }
' "${server_log}")"

failures=()
[ "${elapsed}" -ge "${DURATION_SECONDS}" ] || failures+=("run lasted ${elapsed}s < ${DURATION_SECONDS}s")
awk -v r="${rate_per_10min}" 'BEGIN { exit !(r >= 31) }' || failures+=("lock POST rate ${rate_per_10min}/10min < 31")
[ "${push_succeeded}" -ge 1 ] || failures+=("no git-rest: push succeeded")
[ "${flushed_ok}" -ge 1 ] || failures+=("no git-rest: flushed pending writes with push=ok")
[ "${pull_skipped}" -eq 0 ] || failures+=("${pull_skipped} pull skipped: flush still running at pull deadline")
[ "${fetch_first}" -eq 0 ] || failures+=("${fetch_first} fetch first rejections")
awk -v m="${max_push_seconds}" -v want="${SLOW_PUSH_SECONDS}" 'BEGIN { exit !(m >= want - 5) }' ||
	failures+=("slowest push ${max_push_seconds}s does not confirm the ${SLOW_PUSH_SECONDS}s slowdown")
[ "${take_ok}" -ge 1 ] || failures+=("no take lock landed")
[ "${release_ok}" -ge 1 ] || failures+=("no release landed")

echo "=== SC3 load harness summary ==="
echo "duration: ${elapsed}s (requested ${DURATION_SECONDS}s)"
echo "POST /api/v1/locks: ${posts_total} (${rate_per_10min} per 10 min)"
echo "held-lock probes: ${probes_total} (${probes_409} x 409 lock held)"
echo "cycles: ${cycles} (takes landed ${take_ok}, releases landed ${release_ok}, flush misses ${flush_misses})"
echo "push succeeded: ${push_succeeded} (retried: ${push_retried}; slowest push ${max_push_seconds}s)"
echo "flushed pending writes (push=ok): ${flushed_ok}"
echo "lock push rejected: ${lock_rejected} (release push rejected: ${release_rejected})"
echo "pull skipped: flush still running at pull deadline: ${pull_skipped}"
echo "fetch first: ${fetch_first}"
if [ "${#failures[@]}" -eq 0 ]; then
	echo "RESULT: PASS"
else
	echo "RESULT: FAIL"
	for f in "${failures[@]}"; do
		echo "  - ${f}"
	done
	echo "server log: ${server_log} (set KEEP_WORKDIR=1 to keep it)"
	exit 1
fi
