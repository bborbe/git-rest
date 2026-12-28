---
status: completed
spec: [029-bug-lock-attempt-mutex-hold]
summary: Bound each lock take/release attempt's repository-mutex hold to the local fetch-and-commit phase, released the mutex before pushLockCommit, guarded lost-reply fetches under the mutex, and added AC1/AC2 integration tests plus a CHANGELOG entry
execution_id: git-rest-lock-mutex-exec-125-spec-029-lock-mutex-scope
dark-factory-version: v0.201.8
created: "2026-12-27T23:37:59Z"
queued: "2026-12-28T00:05:01Z"
started: "2026-12-28T00:05:12Z"
completed: "2026-12-28T00:21:24Z"
branch: dark-factory/bug-lock-attempt-mutex-hold
---

# Release the repository mutex before a lock attempt's push

<summary>
- A lock take or release now holds the repository mutex only for its short local work (the fetch, the blocker/lock-id check and the commit construction) and releases it before the push.
- The push runs without the repository mutex, so a background flush, a pull or an ordinary write waiting for the mutex acquires it and completes while a lock attempt is parked in its push.
- Pull no longer logs `pull skipped: flush still running at pull deadline` because of a lock attempt holding the mutex; the pre-pull flush completes within its own budget.
- Lock semantics are unchanged: one commit on the fetched head, only the task file changes, non-force push, a rejected push retries with a fresh fetch up to five attempts, a lost reply is resolved, and two racing takes still produce one winner.
- The priority lane between a lock attempt and a queued ordinary flush (spec 028 AC9) is unchanged: the lock attempt still acquires the mutex as a priority waiter, just for a shorter window.
- A lost push reply resolution still fetches under the repository mutex, so the shared remote-tracking ref is updated serialized as before.
- New integration tests prove the mutex is free while a lock take or release push is parked, and that a background flush and Pull complete while a lock push is parked.
- No new flag, metric, alert, HTTP surface or lock field is added; the push lock-wait metric keeps recording the wait for the fetch-and-commit acquisition.
</summary>

<objective>
Fix spec `029-bug-lock-attempt-mutex-hold`: in `pkg/git/locks.go`, bound one lock take or release attempt's repository-mutex hold to the fetch and commit construction, release the mutex before the push, and run the push without it, so a waiting background flush, pull or ordinary write acquires the mutex and completes while a lock attempt is parked in its push. Add the `pkg/git` integration tests for AC1 and AC2 while keeping the existing lock suites (AC3, AC4) unmodified and passing.
</objective>

<context>
Read before changing anything:

- `specs/in-progress/029-bug-lock-attempt-mutex-hold.md` — Summary, Problem, Goal, Expected vs Actual, Non-goals, Assumptions, Failure Modes, Constraints, AC1–AC4, AC8, Suggested Decomposition.
- `docs/dod.md` — project Definition of Done.
- `pkg/git/locks.go` — the whole lock path, especially `takeLockAttemptLocked`, `takeLockAttempt`, `releaseLockAttemptLocked`, `releaseLockAttempt`, `resolveTakePushFailure`, `resolveLostLockReply`, `resolveLostReleaseReply`, `pushLockCommit`, `fetchServedBranch`, `commitOnHead`, `checkTakeBlockers`, `recordRemoteHead`, `recordLockOutcome`, and the constants `lockPushMaxAttempts` (5), `lockPushTimeout` (120 s), `defaultLockFetchTimeout` (5 s).
- `pkg/git/git.go` — `lockWithContext`, `lockPriorityWithContextContended`, `beginBackgroundFlush`, `Pull`, `FlushPending`, `pushWithRetry`, and `pushBackoff`.
- `pkg/git/repomutex.go` — the priority-aware repository mutex (`LockPriorityWithContended`, `Unlock`); the mutex is handed directly to the next waiter on `Unlock`.
- `pkg/git/push_metrics.go` — `withPushTiming`, `recordLockWaitForContext`, `runPushOnce`, `takeLockWait`; a lock push's lock-wait is the wait for the fetch-and-commit acquisition (already recorded by `lockPriorityWithContextContended`).
- `pkg/git/export_test.go` — the frozen test seams `HoldRepoLockForTest`, `RepoMutexWaitersForTest`, `WaitBackgroundFlushForTest`; do NOT change their signatures.
- `pkg/git/lock_priority_test.go`, `pkg/git/locks_test.go`, `pkg/git/lock_race_test.go`, `pkg/git/locks_internal_test.go` — existing lock suites; read them to understand the assertions that must keep passing unmodified.
- `pkg/git/coalesce_test.go`, `pkg/git/flush_deadline_test.go`, `pkg/git/git_test.go` — fixture and test-helper patterns (`newCoalesceFixtureWithMetricsAndOptions`, `captureSlogLogs`, `waitFor`, `installBlockingPreReceive`). The DoD's Ginkgo rule (`docs/dod.md`) and the coding guide's `go-testing/no-testing-t-direct` rule are overridden for the new file: like `flush_deadline_test.go`, it stays plain `testing.T` so `go test ./pkg/git -run 'TestLockAttempt'` selects the tests directly.
- `pkg/git/locks_test.go` — `lockTestRequest`, `remoteHead`, `installRejectFirstLockPushHook`; `pkg/git/lock_priority_test.go` — `newLockPriorityFixture`, `lockPriorityLongCoalesce`, `lockPriorityPendingCount`, `priorityOrdinaryUpdated`, `isAncestor`; `pkg/git/claim_refs_test.go` — `mustGit`, `configureClaimIdentity`; `pkg/git/git_test.go` — `shellQuote`.

Coding guides (in-container paths):

- `/home/node/.claude/plugins/marketplaces/coding/docs/go-concurrency-patterns.md`
- `/home/node/.claude/plugins/marketplaces/coding/docs/go-error-wrapping-guide.md`
- `/home/node/.claude/plugins/marketplaces/coding/docs/go-testing-guide.md`
- `/home/node/.claude/plugins/marketplaces/coding/docs/go-precommit.md`
- `/home/node/.claude/plugins/marketplaces/coding/docs/go-doc-best-practices.md`
</context>

<requirements>

## 1. Split one take attempt into a mutex-held local phase and a mutex-free push (`pkg/git/locks.go`)

1.1 Add a small unexported result type near the lock attempt functions:

```go
// lockPrepared is the local work of one lock attempt: the commit built on the
// fetched head and the task file's status and phase at that head.
type lockPrepared struct {
	commit string
	status string
	phase  string
}
```

1.2 Add `takeLockPrepareLocked` holding the current local body of `takeLockAttempt` (everything from `fetchServedBranch` through `commitOnHead`), and delete `takeLockAttempt` (it has no callers outside `locks.go`). Exact signature and behaviour:

```go
// takeLockPrepareLocked performs one take attempt's local work under the
// repository mutex: fetch the served branch, read and check the task file,
// check the blockers, and build the lock commit on the fetched head. It returns
// proceed=false with a terminal result when the attempt needs no push (an
// idempotent repeat or a blocking lock). The caller holds the repository mutex.
func (g *git) takeLockPrepareLocked(
	ctx context.Context,
	branch, path string,
	request LockRequest,
	now time.Time,
) (LockResult, lockPrepared, bool, error) {
	head, err := g.fetchServedBranch(ctx, branch)
	if err != nil {
		return LockResult{}, lockPrepared{}, false, err
	}
	content, err := g.showFileAt(ctx, head, path)
	if err != nil {
		return LockResult{}, lockPrepared{}, false, err
	}
	fields, hasFM, err := parseLockFields(content)
	if err != nil {
		return LockResult{}, lockPrepared{}, false, errors.Wrap(ctx, err, "parse lock fields")
	}
	if !hasFM {
		return LockResult{}, lockPrepared{}, false, errors.Wrap(
			ctx,
			ErrMissingFrontmatter,
			"task file has no frontmatter",
		)
	}
	if simple, _ := lockGuardSimpleForm(content); !simple {
		return LockResult{}, lockPrepared{}, false, errors.Wrapf(
			ctx,
			ErrLockFieldsReadonly,
			"lock fields on %s are not in simple form",
			path,
		)
	}
	result, proceed, err := g.checkTakeBlockers(ctx, head, path, fields, request, now)
	if err != nil || !proceed {
		return result, lockPrepared{}, false, err
	}
	intended := LockFields{
		LockCluster:    request.LockCluster,
		LockJob:        request.LockJob,
		LockID:         request.LockID,
		LockValidUntil: request.LockValidUntil,
		LockKeys:       request.LockKeys,
	}
	newContent, err := withLockFields(content, intended)
	if err != nil {
		return LockResult{}, lockPrepared{}, false, errors.Wrap(ctx, err, "apply lock fields")
	}
	if err := verifyLockRewrite(ctx, content, newContent, &intended); err != nil {
		return LockResult{}, lockPrepared{}, false, err
	}
	commit, err := g.commitOnHead(ctx, head, path, newContent, "git-rest: lock "+path)
	if err != nil {
		return LockResult{}, lockPrepared{}, false, err
	}
	return LockResult{}, lockPrepared{
		commit: commit,
		status: fields.Status,
		phase:  fields.Phase,
	}, true, nil
}
```

1.3 Replace `takeLockAttemptLocked` with the version below. The mutex is released with an explicit `g.mu.Unlock()` on every return path after the priority acquisition, before `pushLockCommit`; do NOT use `defer g.mu.Unlock()` here (that would keep the mutex held across the push). Keep the existing `lock re-check after merge` log, the re-read clock check, the push-failure classification and the retry loop unchanged.

```go
// takeLockAttemptLocked runs one take attempt. The repository mutex is held
// only for the local work (the fetch, the blocker check and the commit
// construction) and is released before the push, so a waiting flush, pull or
// ordinary write acquires it while the push is in flight.
func (g *git) takeLockAttemptLocked(
	ctx context.Context,
	branch, path string,
	request LockRequest,
	attempt int,
) (LockResult, bool, error) {
	contended, err := g.lockPriorityWithContextContended(ctx)
	if err != nil {
		return LockResult{}, false, errors.Wrap(ctx, err, "take lock repository lock")
	}
	if contended {
		slog.InfoContext(ctx, "lock re-check after merge", "path", path)
	}
	// Re-read the clock after the mutex is held: the wait for an ordinary push
	// can outlast lock_valid_until, and an already-expired lock must not be
	// committed.
	now := g.now()
	validUntil, parseErr := time.Parse(time.RFC3339, request.LockValidUntil)
	if parseErr != nil || !validUntil.After(now) {
		g.mu.Unlock()
		return LockResult{}, false, errors.Wrap(ctx, ErrLockConflict, "lock_valid_until has passed")
	}
	result, prepared, proceed, prepareErr := g.takeLockPrepareLocked(ctx, branch, path, request, now)
	g.mu.Unlock()
	if prepareErr != nil || !proceed {
		return result, false, prepareErr
	}
	out, pushErr := g.pushLockCommit(ctx, branch, prepared.commit)
	if pushErr == nil {
		// recordRemoteHead takes remoteHeadMu; no repository mutex is held across the push.
		g.recordRemoteHead(prepared.commit)
		g.recordLockOutcome(ctx, lockResultWon)
		return LockResult{
			LockID:         request.LockID,
			LockValidUntil: request.LockValidUntil,
			Status:         prepared.status,
			Phase:          prepared.phase,
			HeadSHA:        prepared.commit,
		}, false, nil
	}
	return g.resolveTakePushFailure(ctx, branch, path, request, attempt, out, pushErr)
}
```

1.4 Update the doc comment on `takeLockAttempts` so it states the mutex is held only for one attempt's local work (the fetch and commit construction), not across the push; the backoff sleep between attempts stays outside the mutex as today.

## 2. Split one release attempt the same way (`pkg/git/locks.go`)

2.1 Add `releaseLockPrepareLocked` holding the current local body of `releaseLockAttempt` (from `fetchServedBranch` through `commitOnHead`), and delete `releaseLockAttempt` (no callers outside `locks.go`):

```go
// releaseLockPrepareLocked performs one release attempt's local work under the
// repository mutex: fetch the served branch, validate the lock id and simple
// form, rewrite the content without the lock fields, and build the release
// commit on the fetched head. The caller holds the repository mutex.
func (g *git) releaseLockPrepareLocked(
	ctx context.Context,
	branch, path, lockID string,
) (lockPrepared, error) {
	head, err := g.fetchServedBranch(ctx, branch)
	if err != nil {
		return lockPrepared{}, err
	}
	content, err := g.showFileAt(ctx, head, path)
	if err != nil {
		return lockPrepared{}, err
	}
	fields, hasFM, err := parseLockFields(content)
	if err != nil {
		return lockPrepared{}, errors.Wrap(ctx, err, "parse lock fields")
	}
	if !hasFM || fields.LockID != lockID {
		return lockPrepared{}, errors.Wrap(ctx, ErrLockIDMismatch, "lock id mismatch")
	}
	if simple, _ := lockGuardSimpleForm(content); !simple {
		return lockPrepared{}, errors.Wrapf(
			ctx,
			ErrLockFieldsReadonly,
			"lock fields on %s are not in simple form",
			path,
		)
	}
	newContent, err := rewriteReleasedContent(ctx, content)
	if err != nil {
		return lockPrepared{}, err
	}
	commit, err := g.commitOnHead(ctx, head, path, newContent, "git-rest: release "+path)
	if err != nil {
		return lockPrepared{}, err
	}
	return lockPrepared{commit: commit}, nil
}
```

2.2 Replace `releaseLockAttemptLocked` with the version below; keep the existing definite-rejection log/retry branch, the lost-reply log and `resolveLostReleaseReply` call unchanged:

```go
// releaseLockAttemptLocked runs one release attempt. The repository mutex is
// held only for the local work (the fetch, the lock-id check and the commit
// construction) and is released before the push, so a waiting flush, pull or
// ordinary write acquires it while the push is in flight.
func (g *git) releaseLockAttemptLocked(
	ctx context.Context,
	branch, path, lockID string,
	attempt int,
) (LockReleaseResult, bool, error) {
	contended, err := g.lockPriorityWithContextContended(ctx)
	if err != nil {
		return LockReleaseResult{}, false, errors.Wrap(ctx, err, "release lock repository lock")
	}
	if contended {
		slog.InfoContext(ctx, "lock re-check after merge", "path", path)
	}
	prepared, prepareErr := g.releaseLockPrepareLocked(ctx, branch, path, lockID)
	g.mu.Unlock()
	if prepareErr != nil {
		return LockReleaseResult{}, false, prepareErr
	}
	out, pushErr := g.pushLockCommit(ctx, branch, prepared.commit)
	if pushErr == nil {
		g.recordRemoteHead(prepared.commit)
		return LockReleaseResult{HeadSHA: prepared.commit}, false, nil
	}
	if isDefiniteLockPushRejection(string(out)) {
		slog.WarnContext(
			ctx,
			"git-rest: release push rejected",
			"attempt",
			attempt,
			"path",
			path,
			"output",
			strings.TrimSpace(string(out)),
			"error",
			pushErr.Error(),
		)
		if attempt >= lockPushMaxAttempts {
			return LockReleaseResult{}, false, errors.Wrapf(
				ctx,
				ErrLockConflict,
				"release push rejected after %d attempts",
				attempt,
			)
		}
		return LockReleaseResult{}, true, nil
	}
	slog.WarnContext(
		ctx,
		"git-rest: release push reply lost; checking remote",
		"attempt",
		attempt,
		"path",
		path,
		"error",
		pushErr.Error(),
		"output",
		strings.TrimSpace(string(out)),
	)
	return g.resolveLostReleaseReply(ctx, branch, path, lockID)
}
```

2.3 Update the doc comment on `releaseLockAttempts` the same way as `takeLockAttempts` (mutex held only for one attempt's local work; the backoff sleep stays outside it).

## 3. Lost-reply resolution fetches under the repository mutex (`pkg/git/locks.go`)

The lock attempt's fetch updates the shared remote-tracking ref, so the lost-reply fetch must still run under the repository mutex. Both `resolveLostLockReply` and `resolveLostReleaseReply` now run after the push, outside the mutex; acquire the priority lane at their start and release it on return:

3.1 At the top of `resolveLostLockReply` (before `fetchServedBranch`):

```go
	if _, err := g.lockPriorityWithContextContended(ctx); err != nil {
		return LockResult{}, false, errors.Wrap(ctx, err, "lock lost-reply repository lock")
	}
	defer g.mu.Unlock()
```

3.2 At the top of `resolveLostReleaseReply` (before `fetchServedBranch`):

```go
	if _, err := g.lockPriorityWithContextContended(ctx); err != nil {
		return LockReleaseResult{}, false, errors.Wrap(ctx, err, "release lock lost-reply repository lock")
	}
	defer g.mu.Unlock()
```

3.3 Keep the rest of both functions unchanged: they fetch, read the task file, record the remote head and lock outcome, and return the same retry/terminal decisions as today. Do NOT hold the mutex across the push anywhere: `pushLockCommit` must always be called after `g.mu.Unlock()`.

## 4. Keep shared state race-free without re-taking the mutex after the push

4.1 Do NOT re-acquire the repository mutex after the push to record state. A lock response must not wait behind a running flush (up to 10 minutes). The post-push `recordRemoteHead` and `recordLockOutcome` calls are safe outside the repository mutex because `recordRemoteHead` is guarded by `g.remoteHeadMu` (and `ReadLock` already calls it without the repository mutex), the metrics implementation is thread-safe, and `g.lockIndex` is touched only inside the local phase under the repository mutex. Add a short comment above the post-push `recordRemoteHead` call in `takeLockAttemptLocked` stating this (e.g. "recordRemoteHead takes remoteHeadMu; no repository mutex is held across the push").

4.2 Do not change `fetchServedBranch` (it stays bounded by `lockFetchTimeoutOrDefault()` and runs under the mutex), `commitOnHead`, `pushLockCommit` (it keeps `context.WithoutCancel(ctx)` with `lockPushTimeout`), `checkTakeBlockers`, the retry loops, the retry backoff, `recordLockOutcome`'s labels, or `lockPushMaxAttempts` / `lockPushTimeout` / `defaultLockFetchTimeout`. No new flag, metric or alert.

4.3 Do not change `Pull`, `beginBackgroundFlush`, `FlushPending`, `pushWithRetry` or `lockWithContext`; the fix is confined to the lock attempt mutex scope.

## 5. Integration tests for AC1 and AC2 (`pkg/git/lock_mutex_scope_test.go`, package `git_test`)

Create a new test file `pkg/git/lock_mutex_scope_test.go` with the standard project license header (`// Copyright (c) 2026 Benjamin Borbe All rights reserved.` / `// Use of this source code is governed by a BSD-style` / `// license that can be found in the LICENSE file.`). Use plain top-level `testing` tests (as in `pkg/git/flush_deadline_test.go`) so `go test ./pkg/git -run 'TestLockAttempt'` selects them. Do NOT modify any existing test file or `pkg/git/export_test.go`.

5.1 Add a helper `installBlockingLockPushHook(t *testing.T, bare string) (marker, release string)` that installs a `pre-receive` hook on the bare origin and sets `core.hooksPath hooks` (same as `installRejectFirstLockPushHook` in `locks_test.go`). The hook must:

- read each `old new ref` line from stdin and check `msg=$(git log -1 --format=%s "$new" 2>/dev/null)`;
- set `block=1` when `$msg` matches `'git-rest: lock '*` or `'git-rest: release '*` (only lock/release commits are blocked; every other commit passes through and the hook exits 0 immediately);
- when `block=1`, `touch` the `marker` path and loop `while [ ! -f <release> ] && [ "$i" -lt 300 ]; do sleep 0.1; i=$((i+1)); done`, then `exit 0`;
- use `shellQuote(marker)` / `shellQuote(release)` when writing paths into the script; put `marker` and `release` in `t.TempDir()`; register `t.Cleanup` that writes `release` so a failed test never leaves the hook blocked.

5.2 Add `TestLockAttemptPushDoesNotBlockFlushOrPull` (AC1):

- Build a client with `newLockPriorityFixture(t, lockPriorityLongCoalesce(), git.WithFlushTimeout(libtime.Duration(10*time.Second)))` (import `libtime "github.com/bborbe/time"`). The coalesce delay is long so `WriteFile` only stages a pending write.
- `client.WriteFile(ctx, "tasks/ordinary.md", []byte(priorityOrdinaryUpdated))` to queue a pending coalesced write; assert `lockPriorityPendingCount(fake) == 1`.
- Install the blocking hook (`marker, release := installBlockingLockPushHook(t, bare)`). Capture slog logs with `captureSlogLogs()`.
- Start `client.TakeLock(ctx, "tasks/locked.md", lockTestRequest("lock-1"))` in a goroutine; `waitForFile(t, marker, 10*time.Second)` to prove the attempt is parked in its push.
- Call `client.Pull` with a context deadline shorter than the hook's block time (`context.WithTimeout(context.Background(), 5*time.Second)`).
- Assert `Pull` returns nil; assert the captured logs do NOT contain `pull skipped: flush still running at pull deadline` and do NOT contain `flush lock wait cancelled`; assert the flush completed — either the logs contain `git-rest: flushed pending writes` or the remote `main:tasks/ordinary.md` contains `updated` (poll with `waitFor(t, 5*time.Second, ...)` against `mustGit(t, bare, "show", "main:tasks/ordinary.md")`). Call `git.WaitBackgroundFlushForTest(client)` before finishing.
- Write `release` to unblock the hook; wait up to 30 s for the `TakeLock` goroutine. Assert no error (the parked push may be rejected non-fast-forward because the flush moved the remote and must retry with a fresh fetch to a 200). Assert `take.result.HeadSHA` is an ancestor of `remoteHead(t, bare)` and `main:tasks/locked.md` carries `lock_id: "lock-1"`.
- Add a comment above the test recording that on `v0.51.2` the same test logs `pull skipped: flush still running at pull deadline` and fails, and that it passes after this change.

5.3 Add `TestLockAttemptReleasesRepositoryMutexBeforePush` (AC2):

- Take case: `newLockPriorityFixture(t)`; install the blocking hook; start `TakeLock` on `tasks/locked.md` with `lockTestRequest("lock-1")`; `waitForFile(t, marker, 10*time.Second)`. While the marker is present and the hook has not been released, call `client.FlushPending` with a 2 s context deadline and assert it returns nil (it acquires the repository mutex as an ordinary waiter, proving the mutex is not held across the push). Then write `release`, wait for `TakeLock` (30 s) and assert it succeeded.
- Release case: after the take succeeded, install a fresh blocking hook (new marker/release), start `client.ReleaseLock(ctx, "tasks/locked.md", "lock-1")` in a goroutine, `waitForFile(t, marker, 10*time.Second)`, call `client.FlushPending` with a 2 s deadline and assert it returns nil, write `release`, wait for `ReleaseLock` (30 s) and assert no error. Assert `main:tasks/locked.md` no longer contains `lock_`.
- On `v0.51.2` both `FlushPending` calls return `context deadline exceeded` because the attempt holds the mutex until its push returns; record that in a comment above the test.

## 6. Unmodified existing tests

Do NOT modify `pkg/git/lock_priority_test.go`, `pkg/git/locks_test.go`, `pkg/git/lock_race_test.go`, `pkg/git/locks_internal_test.go`, or `pkg/git/export_test.go`. They must keep passing as-is (AC3, AC4). Do not change the `git.HoldRepoLockForTest`, `git.RepoMutexWaitersForTest` or `git.WithFlushTimeout` signatures.

</requirements>

<constraints>
- Do NOT commit — dark-factory handles git.
- Do NOT modify `CHANGELOG.md` or `docs/locks.md` in this prompt; prompt 2 adds those.
- Errors wrapped with `github.com/bborbe/errors`; no `fmt.Errorf`.
- `log/slog` in `pkg/git`; `pkg/git/yaml_merge_resolver.go` keeps `glog` — do not touch it.
- Timestamps from the injected `libtime` getter, never `time.Now()` in new non-test code.
- No new `context.Background()` in non-test `pkg/` code; thread the caller's `ctx`.
- Interface → Constructor → Struct → Method; factory functions stay pure composition.
- No new metric and no new alert; the four-part push metric and `git_rest_lock_attempts_total` keep their series and labels. A lock push that no longer takes the mutex records its lock-wait as the wait for the fetch-and-commit acquisition.
- The lock endpoint status contract (`docs/locks.md`) is unchanged: `200`/`400`/`404`/`409`/`413`/`422`/`503` as documented.
- The lock attempt's shared in-process state (`lockIndex`, recorded remote head, metrics) stays race-free: `lockIndex` only under the repository mutex, `recordRemoteHead` under `remoteHeadMu`, metrics thread-safe. Do not hold or re-acquire the repository mutex across or after the push.
- The existing test helpers (`git.HoldRepoLockForTest`, `git.RepoMutexWaitersForTest`, `git.WithFlushTimeout` in `pkg/git/export_test.go`) are frozen contracts — use them as they are; do not change their signatures.
- Security: no new HTTP surface, no change to the gateway-secret middleware or lock validation, and the mutex-free push uses the same non-force `git push origin <commit>:refs/heads/<branch>` invocation with a locally committed SHA; no caller-supplied ref or force flag is introduced.
- `make precommit` exits 0.
</constraints>

<verification>
Run from the repository root inside the container:

```
go test ./pkg/git/ -run 'TestLockAttempt' -count=1
make precommit
```

`make precommit` includes `test`, so it covers the existing lock suites (AC3, AC4) as well. Both commands must exit 0.

Also confirm the new test file exists and prints `ok`:

```
ls pkg/git/lock_mutex_scope_test.go && echo ok
```

The existing test files (`pkg/git/lock_priority_test.go`, `pkg/git/locks_test.go`, `pkg/git/lock_race_test.go`, `pkg/git/locks_internal_test.go`, `pkg/git/export_test.go`) must stay unmodified — do not edit them, and confirm `make precommit` (which runs them) exits 0.
</verification>
