---
status: verifying
approved: "2026-12-27T23:03:18Z"
generating: "2026-12-27T23:33:26Z"
prompted: "2026-12-27T23:55:16Z"
verifying: "2026-12-28T00:29:48Z"
branch: dark-factory/bug-lock-attempt-mutex-hold
---

## Summary

- A lock take or release holds the repository mutex across its whole attempt — the network fetch, the snapshot check and commit, and the push (up to 120 s) — so sustained lock traffic starves every other repository operation.
- Under sustained lock traffic the background flush never acquires the mutex within its 10 m budget, `Pull` logs `pull skipped: flush still running at pull deadline`, the clone stays behind, every lock push is rejected as `fetch first`, and the dev writer livelocks; on prod the same hold makes ordinary vault writes time out (`write file lock: context canceled`).
- The fix bounds one lock attempt's mutex hold to its short local part: the mutex is acquired for the fetch and the commit, released, and the push runs without the mutex, so a waiting flush, pull or ordinary write acquires it and completes while a lock attempt pushes.
- Lock semantics and ordering stay unchanged: one commit on the fetched head, non-force push, a rejected push retries with a fresh fetch, and a lock attempt is still served before a queued ordinary flush.

## Problem

`takeLockAttemptLocked` (`pkg/git/locks.go:1176`) and `releaseLockAttemptLocked` (`pkg/git/locks.go:1502`) acquire the repository mutex as priority waiters and hold it across the whole attempt: `fetchServedBranch` (network, bounded by `--lock-fetch-timeout`, default 5 s), `showFileAt` and the blocker check, `commitOnHead` (local plumbing on a temp index), and `pushLockCommit` (network, bounded by `lockPushTimeout` = 120 s per push, up to 5 attempts with the backoff sleep outside the mutex). The lock path is the only priority waiter: on every release the mutex hands to a queued lock attempt before any ordinary waiter, so a stream of lock attempts keeps the ordinary flush waiter out.

`Pull` starts the background flush in a goroutine (`beginBackgroundFlush` → `lockWithContext(flushCtx)`, 10 m budget) and waits for it until the pull context expires (`--pull-timeout`, default 60 s); when the flush is still running it logs `pull skipped: flush still running at pull deadline` and returns without pulling. With ~31 `POST /api/v1/locks` per 10 min (about one every 19 s) and each attempt holding the mutex for a fetch plus a push of up to 120 s, the ordinary flush waiter never gets the mutex, the pull never runs, the clone falls behind the remote, and every lock push is rejected `fetch first` — a livelock that a restart cannot clear because the PVC clone stays behind. On prod the same hold makes vault-api writes wait past their deadline and fail `write file lock: context canceled`.

The lock read endpoint already fetches without the repository mutex into a per-request ref (`GET /api/v1/locks/{path}`, spec 028 AC6), so a lock-path network call outside the mutex is an established shape in this codebase.

## Goal

A lock take or release holds the repository mutex only for its local work (the fetch and the commit construction), releases it before the push, and pushes without it. A background flush, pull or ordinary write waiting for the mutex acquires it and completes while a lock attempt is parked in its push. The lock semantics, the endpoint status contract and the priority ordering of spec 028 stay exactly as they are.

**Chosen mechanism (per-attempt hold bound, not pull pre-emption).** One lock attempt's mutex hold is bounded by its fetch timeout plus local work and never spans the push. Making the flush or pull a priority waiter ahead of the lock path is rejected: it would contradict spec 028 AC9 (a lock attempt arriving while an ordinary flush waits is served first) and would make lock pushes wait behind a flush that holds the mutex for its whole run (up to 10 m), against the push-latency target.

## Expected vs Actual

| | Expected | Actual (v0.51.2) |
|---|---|---|
| Mutex hold of one lock attempt | The fetch and local commit under the mutex; the mutex released before the push | Held across fetch, check, commit and push (up to 120 s) |
| Background flush waiting for the mutex while a lock attempt pushes | Acquires the mutex and completes within its budget | Waits for the whole push; at the pull deadline `Pull` logs `pull skipped: flush still running at pull deadline` |
| Sustained lock traffic (~31 POST / 10 min) with slow pushes | Lock commits land and the flush/pull keep running | Flush starved, clone behind, lock pushes rejected `fetch first`, livelock |
| Prod vault writes during lock traffic | Writes acquire the mutex between lock steps | `write file lock: context canceled`, `release lock repository lock: context canceled` |

## Why this is a bug

The pre-pull flush is documented with its own 10 m budget independent of the pull deadline (`--flush-timeout`, `docs/deployment.md`), and `Pull` is documented to wait for it until its own context expires and otherwise skip the pull — the design assumes the flush makes progress within its budget. A lock attempt holding the mutex across a 120 s network push, served ahead of every ordinary waiter, makes that assumption false: the flush cannot acquire the mutex at all while lock traffic is continuous, so the pull is permanently skipped and the clone can never catch up. It also contradicts the stated invariant that every repository operation serializes on the mutex to make bounded progress: the lock path's hold is bounded only by the push timeout, and the priority lane lets new attempts cut ahead of the flush indefinitely.

## Do-Nothing Option

Keeping today's behaviour is not acceptable: on nuke dev the writer livelocks (0 `push succeeded` while lock pushes are rejected `fetch first` and the flush never completes), and on nuke prod vault-api writes time out (`write file lock: context canceled`, ×126 in 20 min) because the lock path holds the mutex for a whole fetch-plus-push attempt. The only steady-state alternatives are to disable the lock path or to pause the dev lock stream by hand — both remove the feature the goal depends on, and neither fixes the prod writes. The fix is one mutex-scope change in the lock attempt path; no new flag, metric or protocol.

## Non-goals

- Coalescing lock/release commits into the write buffer — lock commits stay one commit on the fetched head, never batched.
- Changing the lock fields, the lock format, the lock liveness rule (`S = 2 minutes`), the lock endpoint status contract, or the lock rejection/merge behaviour.
- Changing `lockPushMaxAttempts` (5), `lockPushTimeout` (120 s), `pushBackoff` or `lockFetchTimeout` defaults.
- Changing the priority-lane ordering between a lock attempt and a queued ordinary flush (spec 028 AC9 stays).
- The lock read endpoint (`GET /api/v1/locks/{path}`) — already mutex-free on its fetch.
- Changing the flush's own behaviour (it still holds the mutex for its whole run) or the pull state machine.
- The dev-pause escape (scaling the dev openclaw executor/controller down) — a separate dev-cluster action.

## Assumptions

- The lock attempt's fetch stays under the repository mutex: it updates the shared remote-tracking ref and is bounded by `lockFetchTimeout` (default 5 s), far below the 10 m flush budget. Only the push is the long step that must leave the mutex.
- A mutex-free lock push is safe against a concurrent flush/pull commit and push: the lock push names its commit explicitly (`origin <commit>:refs/heads/<branch>`) and the commit's objects were written before the mutex was released; the lock commit is built on a temp index and never touches the worktree or the main index. A concurrent push race is resolved by the existing retry paths — the lock path retries on a rejected push with a fresh fetch, and the flush's `pushWithRetry` fetches, merges and retries.
- The lock path's shared in-process state (`lockIndex`, recorded remote head, metrics) is still touched only under the repository mutex, so releasing the mutex before the push does not expose it to a data race.
- Spec 028's AC1–AC8 and AC11–AC16 (one commit on the fetched head, non-force push, rejection drops the commit, race yields one winner, lost-reply resolution, ordinary-write guard, lock index incrementality, four-part push metric, lock-attempt counter) stay as they are. Spec 028 AC10's lock-wait wording is superseded for lock pushes only — the four series and their labels stay, and an ordinary push's lock-wait still measures the wait before its push starts — while AC10's test on ordinary pushes stays unmodified.

## Reproduction

Observed on nuke dev and nuke prod on 2026-12-27 (git-rest `v0.51.2`, read-only diagnosis recorded in the vault task `Cut the OpenClaw Vault Commit Rate by Coalescing Agent Task Writes`):

- dev `vault-obsidian-openclaw-0`, window 01:17–11:25 CET: 13 `push succeeded` / 3,207 `push failed` / 3,031 `lock push rejected`; log lines `pull skipped: flush still running at pull deadline flush_timeout=10m`, `flush lock wait cancelled error=context deadline exceeded`, `lock push rejected` (non-fast-forward / `fetch first`). A rollout restart did not clear it: 25 min after, 0 `push succeeded`, 97 `push failed`, 88 `cannot lock ref|fetch first`, `pull skipped` again.
- prod `vault-obsidian-openclaw-0`, since ~13:33 CET: `write file lock: context canceled` ×126 in the last 20 min, `release lock repository lock: context canceled`, `lock fetch failed branch=main error="git [fetch --no-tags origin main]: signal: killed"` ×14, ~311 `lock re-check after merge` cycles in 20 min while 194 pushes succeeded.

Deterministic rung-1 replay (fails on `v0.51.2`, passes after the fix). The pre-receive hook blocks only lock commits, so the flush's push is not blocked:

```bash
set -e
REPO_UNDER_TEST="${REPO_UNDER_TEST:-$(git rev-parse --show-toplevel)}"
BASE=/tmp/git-rest-lock-mutex-repro && rm -rf "$BASE" && mkdir -p "$BASE" && cd "$BASE"

# 1. Bare origin seeded with one task file.
git init -q --bare -b test/repro origin.git
git clone -q origin.git seed && cd seed
git config user.email repro@local && git config user.name repro
mkdir -p tasks
printf -- '---\ntitle: Locked Task\nstatus: in_progress\nphase: execution\n---\n# Locked\n\nbody\n' > tasks/locked.md
git add -A && git commit -q -m init
BRANCH=$(git rev-parse --abbrev-ref HEAD) && git push -q origin "$BRANCH"
cd "$BASE"

# 2. Work clone (the repo git-rest serves).
git clone -q origin.git work && cd work
git config user.email repro@local && git config user.name repro
cd "$BASE"

# 3. Pre-receive hook: block only commits whose subject starts with "git-rest: lock".
mkdir -p origin.git/hooks
cat > origin.git/hooks/pre-receive <<'EOF'
#!/bin/sh
while read old new ref; do
  case "$(git log -1 --format=%s "$new" 2>/dev/null)" in
    "git-rest: lock"*)
      touch "$(dirname "$0")/../blocking.marker"
      i=0
      while [ ! -f "$(dirname "$0")/../blocking.release" ] && [ "$i" -lt 600 ]; do
        sleep 0.1; i=$((i+1))
      done
      ;;
  esac
done
exit 0
EOF
chmod +x origin.git/hooks/pre-receive
git -C origin.git config core.hooksPath hooks

# 4. Build and start git-rest: 5 s pull ticks, 2 s pull deadline, 10 m flush budget.
cd "$REPO_UNDER_TEST" && go build -o /tmp/git-rest-lock-mutex-bin .
/tmp/git-rest-lock-mutex-bin -listen=:18449 -repo="$BASE/work" \
  -pull-interval=5s -pull-timeout=2s -flush-timeout=10m \
  -write-coalesce-delay=2s -write-coalesce-max-delay=5s \
  -lock-enabled=true -cluster=test -v=1 > "$BASE/run.log" 2>&1 &
sleep 3

# 5. Queue an ordinary write (coalesced, pending) and park a lock take in its push.
curl -s -o /dev/null -X POST --data-binary 'hello' \
  "http://localhost:18449/api/v1/files/notes/x.md"
VALID_UNTIL=$(date -u -v+1H +%Y-%m-%dT%H:%M:%SZ)
curl -s -o /dev/null -X POST -H 'Content-Type: application/json' \
  -d "{\"lock_cluster\":\"test\",\"lock_job\":\"repro\",\"lock_id\":\"lock-1\",\"lock_valid_until\":\"$VALID_UNTIL\",\"lock_keys\":[\"task/locked\"]}" \
  "http://localhost:18449/api/v1/locks/tasks/locked.md" &
sleep 12

# 6. Observe while the lock push is parked.
grep -c 'pull skipped: flush still running at pull deadline' "$BASE/run.log" || true
grep -c 'git-rest: flushed pending writes' "$BASE/run.log" || true
touch origin.git/blocking.release
```

Pre-fix: `pull skipped: flush still running at pull deadline` ≥ 1 and `git-rest: flushed pending writes` = 0. Post-fix: `pull skipped` = 0 and `git-rest: flushed pending writes` ≥ 1, and the lock push lands after the hook releases (it may be rejected non-fast-forward and retried with a fresh fetch once the flush moved the remote).

## Acceptance Criteria

- [ ] **AC1 — A lock attempt parked in its push does not block a background flush or a pull.** In a `pkg/git` test with a blocking pre-receive hook on the temp origin (blocking lock commits only, marker/release files), start a `TakeLock` in a goroutine and wait for the hook marker (the attempt is parked in its push); with a pending coalesced write queued, call `Pull` with a context deadline shorter than the hook's block time and `WithFlushTimeout` shorter than the hook's block time. Evidence: the background flush completes — `git-rest: flushed pending writes` is logged (or the flush commit reaches the origin) — and `Pull` does not log `pull skipped: flush still running at pull deadline`; release the hook and the lock push lands or is rejected and retried to a `200`. On `v0.51.2` the same test logs `pull skipped: flush still running at pull deadline` (or the flush's `flush lock wait cancelled`) and fails — record the failing run on the pre-fix commit and the passing run after the fix.
- [ ] **AC2 — One lock attempt's mutex hold is released before the push (take and release).** In a `pkg/git` test, park a `TakeLock` in its push via the blocking hook and, while the hook marker is present, acquire the repository mutex (`git.HoldRepoLockForTest(client)` in a goroutine with a timeout, or `FlushPending` with a short deadline) — it succeeds while the push is still parked, proving the mutex is not held across the push. Repeat the same shape for `ReleaseLock` (`client.ReleaseLock`). Evidence: both acquisitions succeed before the hook is released; on `v0.51.2` both time out because the attempt holds the mutex until its push returns.
- [ ] **AC3 — The priority ordering of spec 028 AC9 is unchanged.** The existing `pkg/git` test "is served before a queued ordinary flush" (`pkg/git/lock_priority_test.go`) passes unchanged: with an ordinary-write flush waiting for the repository mutex and a lock request arriving, the lock attempt registers as a priority waiter and is served first. Evidence: the test passes unmodified; `RepoMutexWaitersForTest` still reports the lock attempt in the priority lane.
- [ ] **AC4 — Lock semantics are unchanged with a mutex-free push.** The existing lock suites (`pkg/git/locks_test.go`, `lock_priority_test.go`, `lock_race_test.go`, `locks_internal_test.go`) pass unchanged: one commit on the fetched head whose parent is the pre-lock head; only the task file changes; push without force; a rejected push retries with a fresh fetch up to 5 attempts; a lost reply is resolved; a rejected lock commit is on no ref, reflog or remote; a lock commit is never batched with the pending write set; two instances racing produce one winner. Evidence: `make test` exits 0 with those tests unmodified.
- [ ] **AC5 — A flush racing a parked lock push loses no commit.** With the hook blocking a lock push and a pending coalesced write, let the flush complete and push (the hook lets non-lock commits through), then release the hook: the lock push is rejected non-fast-forward and retried with a fresh fetch, and it lands on top of the flush commit. Evidence: the final remote head carries both the flush commit and the lock commit (`git show <head>:tasks/locked.md` carries the lock fields; `git show <head>:notes/x.md` carries the flushed write; the lock commit's parent is the flush commit), and no commit is missing from `git rev-list`.
- [ ] **AC6 — `docs/locks.md` states the mutex rule and the metric's meaning.** The Take/Release documentation names the per-attempt mutex rule: the repository mutex is held for the fetch and commit construction and released before the push; the push runs without it. The `git_rest_push_lock_wait_seconds` metric row states that a lock push's lock-wait is the wait for its fetch-and-commit acquisition. Evidence: `grep -n 'repository mutex' docs/locks.md` returns ≥ 1 line and `grep -n 'before the push' docs/locks.md` returns ≥ 1 line, both inside the `### Take — POST /api/v1/locks/{path}` and `### Release — DELETE /api/v1/locks/{path}?lock_id=<id>` sections; the metric table row for `git_rest_push_lock_wait_seconds` names the lock-push fetch-and-commit wait.
- [ ] **AC7 — `CHANGELOG.md` carries the change under `## Unreleased`.** `origin/master` carries no `## Unreleased` heading (the release bot renames it to `## vX.Y.Z`), so the heading must be created. Evidence: `awk '/^## /{sec=$0} /lock/{print sec}' CHANGELOG.md | head -1` prints `## Unreleased`.
- [ ] **AC8 — `make precommit` exits 0** from the repo root.

Scenario coverage — none. Every assertion is reachable through in-process integration tests against the real `git` binary in a temp working tree; no multi-service interaction is load-bearing, so a scenario would add ceremony without signal.

## Verification

### Container-executable

```
make precommit
```

`make precommit` includes `test`, so it covers AC1–AC5. AC6 and AC7 are grep assertions; run them explicitly if the reviewer wants them machine-checked. The rung model this verification follows is `docs/verifying-specs.md`.

### Operator-executable (rung 2, dev — the task's SC3)

These deployed-system checks are the vault task's SC3 and SC4 and are intentionally outside this spec's ACs; the spec's ACs are container-executable. After the release is deployed to nuke dev, run the SC3 load: at least 31 `POST /api/v1/locks` per 10 min against a git-rest instance whose push is slowed to 120 s, for at least 60 min (≥ 6× the 10 m flush budget), with no lock-path code change landing during the run and the load generator the only writer. Expect `push succeeded` and `git-rest: flushed pending writes` lines, zero `pull skipped: flush still running at pull deadline`, zero `fetch first` rejections.

### Operator-executable (rung 3, prod — the task's SC4)

After the release is deployed to nuke prod (through the task's operator card), take a trailing 24 h window on `vault-obsidian-openclaw-0`: zero `write file lock: context canceled`, zero `release lock repository lock: context canceled`, and at least one `git-rest: flushed pending writes` with `push=ok` in the same window.

## Desired Behavior

1. A lock take or release holds the repository mutex only for its local work — the fetch of the served branch and the commit construction — and releases it before the push; the push runs without the repository mutex.
2. While a lock attempt is parked in its push, a background flush, a `Pull`, or an ordinary write waiting for the mutex acquires it and completes; `Pull` does not log `pull skipped: flush still running at pull deadline`.
3. The priority-lane ordering is unchanged: a lock attempt and a queued ordinary flush both waiting for the mutex are served lock first (spec 028 AC9).
4. Lock semantics are unchanged: one commit on the fetched head; only the task file changes; push without force; a rejected push retries with a fresh fetch up to 5 attempts with jittered backoff; a lost push reply is resolved; a race yields one winner; a rejected lock commit appears on no ref, reflog or remote; the lock commit is never batched into the pending write set.
5. A flush that runs while a lock attempt's push is in flight completes its commit and push. When the lock push lands first the flush's push retries through the existing fetch-merge-push path; when the flush lands first the lock push is rejected and retried with a fresh fetch. Neither commit is lost.

## Constraints

- Errors wrapped with `github.com/bborbe/errors`; no `fmt.Errorf`.
- `log/slog` in `pkg/git`; `pkg/git/yaml_merge_resolver.go` keeps `glog` — do not touch it.
- Timestamps from the injected `libtime` getter, never `time.Now()` in new code.
- No new `context.Background()` in non-test `pkg/` code; thread the caller's `ctx`.
- Interface → Constructor → Struct → Method; factory functions stay pure composition.
- No new metric and no new alert; the four-part push metric and `git_rest_lock_attempts_total` keep their series and labels. A lock push that no longer takes the mutex records its lock-wait as the wait for the fetch-and-commit acquisition.
- The lock endpoint status contract (`docs/locks.md`) is unchanged: `200`/`400`/`404`/`409`/`413`/`422`/`503` as documented.
- The lock attempt's shared in-process state (`lockIndex`, recorded remote head, metrics) is still accessed only under the repository mutex.
- `docs/locks.md` gains the per-attempt mutex rule in the Take/Release section and the metric-row clarification.
- `CHANGELOG.md` gains a new `## Unreleased` heading carrying the entry (origin/master has none).
- The existing spec 028 tests (`pkg/git/lock_priority_test.go`, `pkg/git/locks_test.go`, `pkg/git/lock_race_test.go`, `pkg/git/locks_internal_test.go`) stay unmodified and pass.
- The existing test helpers (`git.HoldRepoLockForTest`, `git.RepoMutexWaitersForTest`, `git.WithFlushTimeout` in `pkg/git/export_test.go`) are frozen contracts — use them as they are; do not change their signatures.

## Failure Modes

| Trigger | Expected behavior | Recovery | Detection | Reversibility | Concurrency |
|---|---|---|---|---|---|
| Lock push is slow or parked (remote slow, hook) | The mutex is free; a waiting flush, pull or ordinary write acquires it and completes | None needed | `git-rest: flushed pending writes` while the lock push is parked; no `pull skipped` | Reversible | Flush and lock push run concurrently; the loser of a push race retries |
| Flush lands first while the lock push is in flight | Lock push is rejected non-fast-forward; the next attempt fetches the fresh head and re-checks the blockers | Lock path retries with a fresh fetch (≤ 5 attempts) | `git-rest: lock push rejected` then a `won` attempt or `LOCK_HELD` | Reversible | Existing lock retry loop |
| Lock push lands first while the flush is in flight | Flush push is rejected; `pushWithRetry` fetches, merges and retries | Existing fetch-merge-push retry | `git-rest: push retry` then success | Reversible | Existing push retry loop |
| Lock attempt's fetch is slow or fails | Mutex held for the fetch only (≤ `lockFetchTimeout`); on failure the attempt errors as today (`503`/`LOCK_UNAVAILABLE`) | Retry the request | `git-rest: lock fetch failed` | Reversible | Fetch still serialized under the mutex |
| Lock push rejected after 5 attempts | `409` `LOCK_CONFLICT`, commit on no ref/reflog/remote | Caller retries | `lock push rejected` lines | Reversible | Existing |
| Lost push reply | Resolved by fetching the served branch and looking for the caller's `lock_id` (unchanged) | Existing resolution | `git-rest: release push reply lost; checking remote` / take resolution log | Reversible | Existing |
| Flush still running at the pull deadline for another reason (flush itself slow) | `Pull` logs `pull skipped` as today — the fix does not change the flush's own budget | Next pull cycle picks up the flush result | `pull skipped: flush still running at pull deadline` | Reversible | Existing |
| Context cancelled while a lock attempt waits for the mutex | The attempt returns the cancellation error as today, no lock state change | Caller retries | Error response | Reversible | Existing |
| Process restarts while a lock push is in flight (commit built, push not landed) | No lock commit on any remote ref; the caller retries and re-takes the lock | Retry the lock request | Missing `push succeeded` for the attempt; no lock fields on the remote | Reversible | Existing |

## Security / Abuse Cases

- No new HTTP surface and no change to the gateway-secret middleware or the lock validation.
- The mutex-free push uses the same non-force `git push origin <commit>:refs/heads/<branch>` invocation with a SHA that was committed locally under the mutex; no caller-supplied ref or force flag is introduced.
- Path validation and the lock-field rewrite checks are unchanged.

## Suggested Decomposition

| # | Prompt focus | Covers DBs | Covers ACs | Depends on |
|---|---|---|---|---|
| 1 | Split take and release attempts so the mutex is released before the push; push runs outside the mutex; tests for a parked push leaving the mutex free (take and release), flush/Pull completing while a lock push is parked, the priority ordering, and the existing lock suites | 1, 2, 3, 4 | 1, 2, 3, 4, 8 | — |
| 2 | The concurrent flush/lock-push race test, the `docs/locks.md` paragraph and metric-row clarification, and the `CHANGELOG.md` `## Unreleased` entry | 5 | 5, 6, 7 | prompt 1 |

One prompt can carry both if kept small; the split keeps the load-bearing mutex change independently shippable and testable before the docs/CHANGELOG tail.
