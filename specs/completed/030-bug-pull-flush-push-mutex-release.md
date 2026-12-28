---
status: completed
approved: "2026-12-28T12:58:33Z"
generating: "2026-12-28T14:37:24Z"
prompted: "2026-12-28T15:26:14Z"
verifying: "2026-12-28T16:33:17Z"
completed: "2026-12-28T16:33:23Z"
branch: dark-factory/bug-pull-flush-push-mutex-release
task: a13bbe20-e6ac-574b-b2bf-c9dfdc1fccd0
---

## Summary

- `Pull` holds the repository mutex for its whole body — the fetch, the merge, the push and up to five push retries — so a lock take, a lock release, a flush or an ordinary write arriving while a pull pushes waits behind it and its client cancels (`take lock repository lock: context canceled`); on nuke dev the pull's backlog push holds the mutex ~27 s of every ~33 s.
- The background flush holds the same mutex across its commit and its push and retries, so a lock release arriving while a flush pushes waits and cancels (`release lock repository lock: context canceled`).
- The fix keeps the mutex only for the local work — the fetch, the merge and the commit construction — releases it before the push, and re-acquires it for each push retry's fetch-and-merge before releasing it again for the retried push.
- The pull state machine, the flush commit, the retry backoff and the four-part push metric stay as they are; a write that arrives while a flush push is in flight stays pending for the next flush.

## Problem

`Pull` (`pkg/git/git.go`) takes the repository mutex with `lockWithContext` and keeps it through `syncWithUpstream` → `pullFetchSHAs`, the merge (clean, conflict-resolved, or fast-forward with dirty-tree rescue) and `pushWithRetry` — the push plus up to five attempts, each retry doing a fetch and a merge under the same hold. `flushPendingLocked` (`pkg/git/git.go`) is called with the mutex held by `FlushPending`, `FlushPendingIfDue`, `DeleteFile` and `beginBackgroundFlush`, and keeps it across `pushWithRetry` too.

After `v0.51.3` released the mutex before the lock path's push, the dev clone still did not converge: over 10:19Z–11:19Z on 2026-12-28 the dev pod `vault-obsidian-openclaw-0` (`v0.51.3`) logged 1 `push succeeded`, 279 `push failed`, 107 `lock push rejected`, 22 `fetch first`, 34 `git pull failed`, 167 `context canceled` and 0 `flushed pending writes`. Pull timing: `pull_start 10:49:46` → `merged diverged history 10:49:49` → `push retry attempt=2..5` (10:49:51, 10:49:56, 10:50:01, 10:50:07) → `git pull failed 10:50:13` → next `pull_start 10:50:19`: the pull holds the mutex ~27 s of every ~33 s, so a lock take arriving in that window waits and the vault-api client cancels (`take lock repository lock: context canceled`). On nuke prod after `v0.51.3` (deployed 11:52Z) `write file lock: context canceled` fell to ~0, but `release lock repository lock: context canceled` continued (11:55:49, 11:56:14, 11:56:47): a release DELETE waits for the mutex while the background flush holds it across its push and retry (`flush started 11:56:10` → push failed 11:56:12 → `push retry attempt=2` → `push succeeded 11:56:19` → release canceled 11:56:14).

## Goal

The pull's and the flush's pushes run without the repository mutex: the mutex is held only for the local work (fetch, merge, commit construction), released before each push, and re-acquired for each retry's fetch-and-merge before being released again for that retry's push. A lock take, lock release, flush or ordinary write waiting for the mutex acquires it and completes while a pull push or a flush push is in flight. The pull state machine, the flush commit content and message, the retry count and backoff, and the lock-path behaviour of `v0.51.3` stay unchanged.

## Non-goals

- The lock-path mutex fix itself (`v0.51.3`, already shipped).
- The ordinary-write, delete, recover-pending-writes and claim-ref pushes keep their current mutex scope (only the pull and flush paths are in scope).
- Coalescing lock/release commits into the write buffer.
- Changing `pushMaxAttempts` (5), `pushBackoff`, timeouts, metric series or labels.
- Changing the pull state machine (fast-forward / diverged / conflict resolution), the dirty-tree rescue semantics, or the flush commit message format.
- Reducing the prod pod's push rate or pausing the dev openclaw executor (separate actions).

## Acceptance Criteria

- [ ] **AC1 — Every pull-path push runs without the repository mutex.** Four `pkg/git` tests, each with the origin's blocking pre-receive hook parking the push (the hook blocks every commit whose subject is not a lock or release commit), waiting for the hook marker, then acquiring the repository mutex (`FlushPending` with a short deadline, or `git.HoldRepoLockForTest(client)` in a goroutine with a timeout) before releasing the hook:
  - `TestPullMergeAndPushReleasesRepositoryMutexBeforePush` — diverged history (a local commit and an origin commit): `Pull` merges and pushes; the mutex is acquirable while that push is parked. This is the incident path (`merged diverged history`).
  - `TestPullPushReleasesRepositoryMutexBeforePush` — local ahead, origin unchanged: `Pull` pushes; the mutex is acquirable while that push is parked.
  - `TestPullResolvedConflictPushReleasesRepositoryMutexBeforePush` — diverged history with a content conflict the configured resolver resolves: `Pull` commits the resolved merge and pushes; the mutex is acquirable while that push is parked.
  - `TestPullRescuePushReleasesRepositoryMutexBeforePush` — dirty working tree and origin ahead (fast-forward): `Pull` pushes the rescue branch; the mutex is acquirable while that push is parked, and after the release the working tree is reset and the pull completes.
  Evidence: each test passes on the fix and fails on `621e7629` (`v0.51.3`) with the mutex acquisition timing out; record the failing runs on `621e7629` and the passing runs on the fix (test names and output).

- [ ] **AC2 — A flush push parked in the pre-receive hook does not hold the repository mutex.** In a `pkg/git` test named `TestFlushPushReleasesRepositoryMutexBeforePush`: queue a pending coalesced write, start `FlushPending` in a goroutine, wait for the hook marker (the flush push is parked), then acquire the repository mutex (`FlushPending` with a short deadline, or `git.HoldRepoLockForTest(client)` in a goroutine with a timeout) — it succeeds while the flush push is parked; release the hook and the flush completes. Evidence: the test passes on the fix and fails on `621e7629`; record both runs.

- [ ] **AC3 — A push retry's fetch-and-merge runs under the repository mutex and every push attempt runs without it.** In a `pkg/git` test named `TestPushRetryMergeHoldsRepositoryMutexAndPushReleasesIt`: start from a diverged history and park the first push with the origin's blocking pre-receive hook; assert a concurrent mutex acquisition succeeds while that first push is parked (the merge-and-push path released it); a peer advances the origin; release the hook so the push is rejected non-fast-forward and the retry begins; park the retry's merge with the work clone's `pre-merge-commit` hook (marker/release files, `core.hooksPath` pinned); while the merge is parked, a concurrent mutex acquisition (`FlushPending` with a short deadline) times out (the mutex is held for the fetch-and-merge); release the merge hook; when the retried push is parked again, a concurrent mutex acquisition succeeds (the mutex is released before the retried push). Evidence: the test passes on the fix and fails on `621e7629`; record both runs.

- [ ] **AC4 — A write arriving while a flush push is in flight is not lost.** In a `pkg/git` test named `TestFlushPushKeepsConcurrentWritePending`: with the flush push parked by the blocking hook, write a new coalesced file (it is staged and pending while the mutex is free); release the hook so the flush's push completes; then a later `FlushPending` commits and pushes the new write. Evidence: the first flush logs `git-rest: flushed pending writes` with a `paths` count that excludes the new file, the second flush logs `git-rest: flushed pending writes` including it, and `git show <origin head>:<new path>` on the bare origin carries its content.

- [ ] **AC5 — Pull, flush and retry semantics are unchanged; the one test that asserts the old pull-push mutex scope is updated.** The existing suites (`pkg/git` pull, conflict resolution and quarantine, dirty-tree rescue, flush and coalescing, lock path and lock race) pass with only one existing test changed — Part 2 of the Ginkgo spec `waits for the repository mutex then rechecks` in `pkg/git/lock_priority_test.go` — and that change is the new mutex scope: while the pull's merge-and-push is parked in the hook, `TakeLock` does not queue behind the pull (no `git.RepoMutexWaitersForTest` priority wait) and completes during the parked push, still returning `*LockHeldError` with `lock_id` `competing-pull`; its remaining assertions (two-parent merge commit, `origin/main` == final head, one lock commit, `competing-pull` fields) stay unchanged. `make test` exits 0, and `git diff --name-status 621e7629..HEAD -- 'pkg/git/*_test.go'` lists only `A` rows for the new test file plus `M` for `pkg/git/lock_priority_test.go`. Evidence: `make test` exit 0, the diff name-status output, and the updated spec failing on `621e7629` (the take blocks until the hook releases) and passing on the fix.

- [ ] **AC6 — The mutex scope of the other push paths is unchanged.** In a `pkg/git` test named `TestOrdinaryWritePushKeepsRepositoryMutex`: with coalescing disabled, an ordinary write commits and pushes; park that push in the origin's blocking pre-receive hook and assert the hook marker exists before probing (so a run that never parked the push cannot pass); while it is parked, a concurrent `FlushPending` with a short deadline times out (the ordinary write still holds the repository mutex across its push and its retries). Evidence: the test passes both on `621e7629` and on the fix, and it fails against a build that releases the mutex before an ordinary write's push (mutation check); the mutex release is confined to the pull and flush paths.

- [ ] **AC7 — `docs/deployment.md`, `docs/locks.md` and `CHANGELOG.md` record the change.** The `git_rest_push_lock_wait_seconds` row in both docs states that for a lock push the lock-wait is the wait for its fetch-and-commit acquisition and for a pull or flush push the wait for its fetch-and-merge acquisition; `docs/locks.md` states the pull and flush mutex rule (the mutex is held for the fetch, merge and commit and released before the push) beside the existing lock-path rule; `CHANGELOG.md` gains a `## Unreleased` heading (origin/master has none — the release bot renames it) with a bullet naming the released mutex scope for the pull and flush pushes. Evidence: `grep -n 'git_rest_push_lock_wait_seconds.*fetch-and-merge' docs/deployment.md docs/locks.md` returns ≥ 1 line per file; `grep -nE 'pull and flush|pull or flush' docs/locks.md` returns ≥ 1 line (no such line exists today); `awk '/^## /{sec=$0} /mutex/ && /push/ && sec=="## Unreleased"{print}' CHANGELOG.md | wc -l` prints ≥ 1; `grep -c '^## Unreleased$' CHANGELOG.md` prints `1`.

- [ ] **AC8 — `make precommit` exits 0** from the repo root.

Scenario coverage — none. Every assertion is reachable through in-process integration tests against the real `git` binary in a temp working tree; no multi-service interaction is load-bearing, so a scenario would add ceremony without signal.

## Verification

### Container-executable

```
make precommit
go test ./pkg/git -race -v -run 'TestPullMergeAndPushReleasesRepositoryMutexBeforePush|TestPullPushReleasesRepositoryMutexBeforePush|TestPullResolvedConflictPushReleasesRepositoryMutexBeforePush|TestPullRescuePushReleasesRepositoryMutexBeforePush|TestFlushPushReleasesRepositoryMutexBeforePush|TestPushRetryMergeHoldsRepositoryMutexAndPushReleasesIt|TestFlushPushKeepsConcurrentWritePending|TestOrdinaryWritePushKeepsRepositoryMutex'
go test ./pkg/git -race -ginkgo.focus 'waits for the repository mutex then rechecks'
git diff --name-status 621e7629..HEAD -- 'pkg/git/*_test.go'
grep -n 'git_rest_push_lock_wait_seconds.*fetch-and-merge' docs/deployment.md docs/locks.md
grep -nE 'pull and flush|pull or flush' docs/locks.md
awk '/^## /{sec=$0} /mutex/ && /push/ && sec=="## Unreleased"{print}' CHANGELOG.md | wc -l
grep -c '^## Unreleased$' CHANGELOG.md
```

Pre-fix evidence (the new test file compiles against `621e7629` with the existing helpers; expect the pull/flush/retry tests to FAIL there):

```
git worktree add /tmp/git-rest-prefix 621e7629
cp pkg/git/pull_flush_mutex_scope_test.go /tmp/git-rest-prefix/pkg/git/
(cd /tmp/git-rest-prefix && go test ./pkg/git -race -run 'TestPullMergeAndPushReleasesRepositoryMutexBeforePush|TestPullPushReleasesRepositoryMutexBeforePush|TestPullResolvedConflictPushReleasesRepositoryMutexBeforePush|TestPullRescuePushReleasesRepositoryMutexBeforePush|TestFlushPushReleasesRepositoryMutexBeforePush|TestPushRetryMergeHoldsRepositoryMutexAndPushReleasesIt')
```

`make precommit` includes `test`, so it covers AC1–AC6. AC7 is grep/awk assertions. The rung model this verification follows is `docs/verifying-specs.md`.

### Operator-executable (rung 2, dev — the vault task's SC2)

These deployed-system checks belong to the vault task and are NOT spec-verifier ACs; the verifier does not walk them. After the release is deployed to nuke dev, over a ≥ 60 min window on `vault-obsidian-openclaw-0`: zero `pull skipped: flush still running at pull deadline`, zero `fetch first`, zero `take lock repository lock: context canceled`, ≥ 1 `push succeeded`, and ≥ 1 `git-rest: flushed pending writes` with `push=ok`.

### Operator-executable (rung 3, prod — the vault task's SC2)

After the release is deployed to nuke prod, over a trailing 24 h window on `vault-obsidian-openclaw-0`: zero `write file lock: context canceled`, zero `release lock repository lock: context canceled`, and ≥ 1 `git-rest: flushed pending writes` with `push=ok`.

## Desired Behavior

1. The pull path holds the repository mutex only for the local work — the fetch, the state detection, the merge (fast-forward, clean merge, conflict-resolved merge) and the commit construction — and releases it before every push it performs: the local-ahead push, the merge-and-push, the resolved-conflict push and the dirty-tree rescue push. Each of those pushes runs without the repository mutex.
2. Before every push attempt of the pull's retry loop the mutex is released; the retry's fetch-and-merge re-acquires the mutex for that fetch-and-merge and releases it again before the retried push. After a retry the mutex is held again for the next local step (merge, conflict resolution, or rescue reset).
3. The flush path holds the mutex only for reading the pending set, building the commit message and running `git commit`; it releases the mutex before the push and re-acquires it for each retry's fetch-and-merge, releasing it again before the retried push. The mutex is held again before the flush returns to its caller, so a failed push still records the retained commit under the mutex and the caller's remaining work stays serialized.
4. While a pull push or a flush push is parked in the pre-receive hook, a waiting `lockWithContext` / `FlushPending` / lock take / lock release / ordinary write acquires the repository mutex and completes. In particular a `TakeLock` arriving while the pull's merge-and-push is parked no longer queues behind the pull: it fetches the served branch and resolves against the remote head (returning `LOCK_HELD` when the remote carries a live competing lock).
5. A write that arrives while a flush push is in flight stays pending: the flush clears only the pending entries it committed (entries unchanged since its snapshot), leaving any entry created or updated during the push for the next flush.
6. Pull, flush and retry semantics are unchanged: the four-state sync, the conflict resolution and quarantine, the dirty-tree rescue, the retry count (5) and backoff (100 ms base, doubling, jitter), the four-part push metric, and the `v0.51.3` lock path (release before push, priority lane, race retries) keep their behaviour and series. A push rejected non-fast-forward still retries with a fresh fetch-and-merge and lands both commits.
7. The mutex scope of the other push paths is unchanged: ordinary write, delete, recover-pending-writes and claim-ref pushes keep their current scope; only the pull and flush paths release the mutex before their pushes.

## Constraints

- Errors wrapped with `github.com/bborbe/errors`; no `fmt.Errorf`. `log/slog` in `pkg/git`; `pkg/git/yaml_merge_resolver.go` keeps `glog` — do not touch it.
- Timestamps from the injected `libtime` getter, never `time.Now()` in new code. No new `context.Background()` in non-test `pkg/` code; thread the caller's `ctx`.
- The mutex must never be unlocked when not held: every release path is paired with a held-state guard (a lease or equivalent), so a cancelled retry, a failed re-acquire or a failed push cannot double-unlock or unlock an unheld mutex.
- The mutex release is per-caller: only the pull and flush paths release the mutex before their pushes; `pushWithRetry`'s other callers (ordinary write, delete, recover-pending-writes) keep holding it across the push and its retries.
- No new metric, flag, or alert; the four-part push metric keeps its series and labels and still records the wait of the operation's first mutex acquisition as `git_rest_push_lock_wait_seconds`.
- New tests live in `pkg/git/pull_flush_mutex_scope_test.go` and use only the existing helpers (`newLockPriorityFixture`, `captureSlogLogs`, `waitForFile`, `git.HoldRepoLockForTest`, `git.WithFlushTimeout`) so the file compiles against `621e7629`; the existing helpers' signatures are frozen. A hook helper that parks non-lock pushes and the `pre-merge-commit` hook helper are plain functions in the new test file — no new export. Existing test files stay unmodified except `pkg/git/lock_priority_test.go` Part 2 of the Ginkgo spec `waits for the repository mutex then rechecks`: its pre-fix assertion (a `TakeLock` queues behind a parked `Pull` push, checked with `git.RepoMutexWaitersForTest`) contradicts the new mutex scope and must be updated as AC5 describes — remove the queue assertion and assert the take completes while the pull push is parked; keep its remaining assertions.
- `docs/deployment.md` and `docs/locks.md` gain the push-metric wording and the pull/flush mutex rule; `CHANGELOG.md` gains a new `## Unreleased` heading carrying the entry.
- Container-executable only: no `kubectl`, deploy, secret or operator step inside the prompts.

## Failure Modes

| Trigger | Expected behavior | Recovery | Detection | Reversibility | Concurrency |
|---|---|---|---|---|---|
| Pull push is slow or parked (remote slow, hook) | The mutex is free; a waiting lock take/release, flush or write acquires it and completes | None needed | lock request `200` / `git-rest: flushed pending writes` while the pull push is parked | Reversible | Pull push runs concurrently with other operations; a push race resolves through the existing retry paths |
| Flush push is slow or parked | The mutex is free; a waiting lock take/release, pull or write acquires it and completes | None needed | lock request `200` while the flush push is parked | Reversible | Flush push runs concurrently with other operations |
| Write arrives while a flush push is in flight | The new write stays pending; the flush clears only the entries it committed | Next flush commits and pushes the new write | second `git-rest: flushed pending writes` includes the path | Reversible | Pending snapshot compared under the re-acquired mutex |
| Push rejected non-fast-forward while another writer moved the remote | The retry re-acquires the mutex for its fetch-and-merge and releases it before the retried push | Existing retry loop (5 attempts, jittered backoff) | `grep 'push retry' run.log` then `git-rest: push succeeded` | Reversible | Retry fetch-and-merge serialized under the mutex; retried push concurrent |
| Context cancelled while the retry waits for the mutex | Error returned; the mutex is not held (lease state consistent); no unlock of an unheld mutex | Next pull cycle / flush retries | `grep 'git pull failed.*pull lock' run.log` or the flush error log line | Reversible | Lease guard |
| Push rejected after 5 attempts | Error returned as today; the flush's commit is retained at HEAD | Next pull pushes it | `grep 'push retry' run.log` (5 attempts) then `git-rest: flush push failed, commit retained` | Reversible | Existing |
| Re-acquire after the push fails (ctx done) | The flush returns the error without unlocking an unheld mutex | Next flush or pull | `grep 'flush pending writes' run.log` error line | Reversible | Lease guard |
| Lock take/release racing a pull or flush push | Both proceed concurrently; the loser of the push race retries | Existing lock retry and push retry | `git-rest: lock push rejected` then `won`, or `push retry` then `push succeeded` | Reversible | Existing |

## Security / Abuse Cases

- No new HTTP surface and no change to the gateway-secret middleware, path validation or lock validation.
- The mutex-free pushes use the same non-force `git push` invocations; no caller-supplied ref or force flag is introduced.

## Reproduction

Observed on nuke dev and nuke prod on 2026-12-28 (git-rest `v0.51.3`, read-only diagnosis recorded in the vault task `Release the Repository Mutex Before the Pull's Push So the Dev Clone Can Catch Up`):

- dev `vault-obsidian-openclaw-0`, window 10:19Z–11:19Z: 1 `push succeeded`, 279 `push failed`, 107 `lock push rejected`, 22 `fetch first`, 34 `git pull failed`, 167 `context canceled`, 0 `flushed pending writes`, 0 `pull skipped`; log lines `pull_start`, `merged diverged history`, `push retry attempt=2..5`, `git pull failed`, `take lock repository lock: context canceled`.
- prod `vault-obsidian-openclaw-0`, window 11:52Z–12:07Z: 8 `write file lock: context canceled`, 2 `release lock repository lock: context canceled` (11:55:49, 11:56:14), 145 `push succeeded`, 23 `flushed pending writes`; `flush started 11:56:10` → push failed 11:56:12 → `push retry attempt=2` → `push succeeded 11:56:19` → release canceled 11:56:14.

Deterministic rung-1 replay (fails on `621e7629`, passes after the fix). The origin's pre-receive hook blocks every commit whose subject is not a lock or release commit, so the pull's merge-and-push is parked and the lock push passes through:

```bash
set -e
REPO_UNDER_TEST="${REPO_UNDER_TEST:-$(git rev-parse --show-toplevel)}"
BASE=/tmp/git-rest-pull-push-mutex-repro && rm -rf "$BASE" && mkdir -p "$BASE" && cd "$BASE"

# 1. Bare origin seeded with one task file.
git init -q --bare -b test/repro origin.git
git clone -q origin.git seed && cd seed
git config user.email repro@local && git config user.name repro
mkdir -p tasks
printf -- '---\ntitle: Locked Task\nstatus: in_progress\nphase: execution\n---\n# Locked\n\nbody\n' > tasks/locked.md
git add -A && git commit -q -m init
BRANCH=$(git rev-parse --abbrev-ref HEAD) && git push -q origin "$BRANCH"
cd "$BASE"

# 2. Work clone (the repo git-rest serves) with one local commit ahead of origin.
git clone -q origin.git work && cd work
git config user.email repro@local && git config user.name repro
echo local > local.txt && git add local.txt && git commit -q -m 'local change'
cd "$BASE"

# 3. Peer advances origin so the pull must merge and push (the incident path).
git clone -q origin.git peer && cd peer
git config user.email repro@local && git config user.name repro
echo peer > peer.txt && git add peer.txt && git commit -q -m 'peer change'
git push -q origin HEAD:main
cd "$BASE"

# 4. Pre-receive hook: block every commit that is not a lock or release commit.
mkdir -p origin.git/hooks
cat > origin.git/hooks/pre-receive <<'EOF'
#!/bin/sh
block=0
while read old new ref; do
  case "$(git log -1 --format=%s "$new" 2>/dev/null)" in
    "git-rest: lock "*|"git-rest: release "*) ;;
    *) block=1 ;;
  esac
done
if [ "$block" = "1" ]; then
  touch "$(dirname "$0")/../blocking.marker"
  i=0
  while [ ! -f "$(dirname "$0")/../blocking.release" ] && [ "$i" -lt 600 ]; do
    sleep 0.1; i=$((i+1))
  done
fi
exit 0
EOF
chmod +x origin.git/hooks/pre-receive
git -C origin.git config core.hooksPath hooks

# 5. Build and start git-rest: 5 s pull ticks, 10 s pull deadline, 10 m flush budget.
cd "$REPO_UNDER_TEST" && go build -o /tmp/git-rest-pull-push-mutex-bin .
/tmp/git-rest-pull-push-mutex-bin -listen=:18451 -repo="$BASE/work" \
  -pull-interval=5s -pull-timeout=10s -flush-timeout=10m \
  -write-coalesce-delay=10m -write-coalesce-max-delay=10m \
  -lock-enabled=true -cluster=test -v=1 > "$BASE/run.log" 2>&1 &
sleep 3

# 6. Wait for the pull's merge-and-push to park, then take a lock with a 2 s client timeout.
for i in $(seq 1 100); do [ -f "$BASE/origin.git/blocking.marker" ] && break; sleep 0.1; done
VALID_UNTIL=$(date -u -v+1H +%Y-%m-%dT%H:%M:%SZ)
curl -s -o "$BASE/lock.out" -w '%{http_code}\n' --max-time 2 -X POST -H 'Content-Type: application/json' \
  -d "{\"lock_cluster\":\"test\",\"lock_job\":\"repro\",\"lock_id\":\"lock-1\",\"lock_valid_until\":\"$VALID_UNTIL\",\"lock_keys\":[\"task/locked\"]}" \
  "http://localhost:18451/api/v1/locks/tasks/locked.md" || true
grep -c 'take lock repository lock: context canceled' "$BASE/run.log" || true
touch "$BASE/origin.git/blocking.release"
```

Pre-fix: the lock POST returns no `200` (curl exits 28 on the 2 s timeout) and `grep -c 'take lock repository lock: context canceled'` prints ≥ 1. Post-fix: the lock POST returns `200` with a `lock_id` (the pull released the mutex before its parked merge-and-push and the lock push passes the hook).

Flush half (same fixture, fresh `$BASE`): start a lock on `tasks/locked.md` (200), queue a coalesced write (`POST /api/v1/files/notes/x.md`), wait for the next pull's background flush to park in its push (hook marker), then `curl --max-time 2 -X DELETE "http://localhost:18451/api/v1/locks/tasks/locked.md?lock_id=lock-1"`: pre-fix no `200` and `grep -c 'release lock repository lock: context canceled'` ≥ 1; post-fix `200`.

## Expected vs Actual

| | Expected | Actual (`621e7629`, `v0.51.3`) |
|---|---|---|
| Mutex hold of a pull | The fetch, the merge and the commit construction under the mutex; released before the push and before each retry's push; re-acquired for each retry's fetch-and-merge | Held across the fetch, the merge, the push and every retry |
| Mutex hold of a flush | The commit under the mutex; released before the push and before each retry's push; re-acquired for each retry's fetch-and-merge | Held across the commit, the push and every retry |
| Lock take during a pull push | Acquires the mutex and returns `200` while the push is in flight | Waits for the pull; `take lock repository lock: context canceled` |
| Lock release during a flush push | Acquires the mutex and returns `200` while the push is in flight | Waits for the flush; `release lock repository lock: context canceled` |
| Write during a flush push | Staged and pending; committed and pushed by the next flush | Waits for the flush to finish before it is staged |

## Why this is a bug

Every repository operation serializes on the repository mutex to make bounded progress: the `v0.51.3` fix already established the rule that a lock attempt's mutex hold is the local work only and the push runs without the mutex (`docs/locks.md`). `Pull` and the background flush still hold the mutex across a network push of up to 120 s per attempt and five attempts — on a backlogged clone 25–27 s per pull — so lock takes and releases arriving in that window wait past their client deadline and cancel. The documented contract that the background flush runs on its own budget and that a lock take/release is served while other work runs is broken by the hold.

## Assumptions

- The push may run without the mutex because the commits it sends were constructed under the mutex; `git push` reads the object store and refs only and does not touch the worktree or the index. A commit that lands between the release and the push is either included (the push resolves the branch ref at push time) or the push is rejected non-fast-forward and retried through the existing fetch-merge-push path.
- The fetch stays under the mutex (it updates the shared remote-tracking ref); the retry's fetch-and-merge also runs under the mutex.
- The four-part push metric's lock-wait keeps measuring the wait of the operation's first mutex acquisition (unchanged recording), so series and labels stay identical.
- `pre-merge-commit` runs on `git merge --no-edit` when the merge creates a merge commit, and is available in the test environment's git.
- A write arriving during a flush push is staged (`git add`) in the index under the mutex; the flush commit was already created before the release, so the new staged content is not part of the flush commit and is committed by the next flush.

## Suggested Decomposition

| # | Prompt focus | Covers DBs | Covers ACs | Depends on |
|---|---|---|---|---|
| 1 | Repository-mutex lease and release before every pull-path push (local-ahead, merge-and-push, resolved-conflict, dirty-tree rescue); re-acquire for each retry's fetch-and-merge; tests for the four pull-path pushes and the retry | 1, 3, 5, 6, 7 | AC1, AC3, AC5, AC8 | — |
| 2 | Flush path: release before the push, re-acquire for each retry's fetch-and-merge, snapshot-clear only the flushed pending entries; tests for the flush push, the concurrent write and the ordinary-write scope | 2, 3, 4, 5, 6, 7 | AC2, AC4, AC6, AC5, AC8 | prompt 1 |
| 3 | `docs/deployment.md` and `docs/locks.md` push-metric wording and pull/flush mutex rule; `CHANGELOG.md` `## Unreleased` entry | — | AC7 | prompt 1 |

## Do-Nothing Option

Keeping today's behaviour is not acceptable: on nuke dev the pull holds the mutex ~27 s of every ~33 s while its backlog push retries, so lock takes and writes arriving in that window cancel (`take lock repository lock: context canceled`, 167 `context canceled` in the 60-min window) and the clone never converges; on nuke prod a lock release waits behind the background flush's push and retry (`release lock repository lock: context canceled`). The alternatives are worse or insufficient:

- Shorten the push timeout or `pushMaxAttempts` — only shrinks the hold; a single 25–27 s backlog push still blocks every waiter for its duration, and lowering the attempt count loses the retry that resolves a rejected push.
- Release the mutex only before the pull's push (not the flush's) — leaves the prod `release lock repository lock: context canceled` symptom.
- Release the mutex only before the flush's push (not the pull's) — leaves the dev livelock and `take lock repository lock: context canceled`.
- Raise the vault-api client timeouts — hides the symptom and keeps the mutex serialized behind a multi-second network push; it does not let a lock take or write complete during the hold.
- Remove the retry from the push — loses the conflict recovery that the lock and pull races depend on.

The fix is a mutex-scope change in one file plus tests; no new flag, metric or protocol.
