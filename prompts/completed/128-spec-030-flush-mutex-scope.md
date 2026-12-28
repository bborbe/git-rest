---
status: completed
spec: [030-bug-pull-flush-push-mutex-release]
summary: Released the repository mutex before the flush push with snapshot-clearing of committed pending entries, added the three flush/ordinary-write scope integration tests, updated the stale deadline test and CHANGELOG, and make precommit passed.
execution_id: a13bbe20-e6ac-574b-b2bf-c9dfdc1fccd0-exec-128-spec-030-flush-mutex-scope
dark-factory-version: dev
created: "2026-12-28T14:57:19Z"
queued: "2026-12-28T15:48:42Z"
started: "2026-12-28T16:08:47Z"
completed: "2026-12-28T16:27:31Z"
branch: dark-factory/bug-pull-flush-push-mutex-release
task: a13bbe20-e6ac-574b-b2bf-c9dfdc1fccd0
---

# Release the repository mutex before the flush's push and keep concurrent writes pending

<!--
OPEN QUESTION FOR THE HUMAN REVIEWER (audit time):
Spec 030 AC5 says the existing suites pass with only one existing test changed
(pkg/git/lock_priority_test.go, Part 2 of "waits for the repository mutex then rechecks")
and that `git diff --name-status 621e7629..HEAD -- 'pkg/git/*_test.go'` lists only A rows
for the new test file plus M for lock_priority_test.go. That is incompatible with the
spec's own AC4 and Desired Behavior 5: pkg/git/flush_deadline_test.go's
TestWriteFileRespectsDeadlineDuringBackgroundFlush asserts that a coalesced WriteFile
fails at its 200 ms deadline while a background flush push is in flight — it relied on the
flush holding the repository mutex across its push. Once the flush releases the mutex
before its push, that WriteFile acquires the mutex, stages notes/y.md and returns nil, so
the test fails unless updated. This prompt updates that one test to the new contract (the
write succeeds while the flush push is parked and stays pending). The spec's AC5 evidence
command must therefore be amended to also allow M pkg/git/flush_deadline_test.go.
-->

<summary>
- The flush path now holds the repository mutex only for reading the pending set, building the commit message and running the commit; it releases the mutex before its push.
- Each push retry's fetch-and-merge re-acquires the mutex for that fetch-and-merge and releases it again before the retried push; the mutex is held again before the flush returns to its caller.
- A lock take, lock release, flush or ordinary write waiting for the mutex now acquires it and completes while a flush push is in flight.
- A write that arrives while a flush push is in flight stays pending: the flush clears only the entries it committed, leaving any entry created or updated during the push for the next flush.
- A failed or deadline-cut flush still retains its commit, clears the entries it committed, records its metrics and returns its error without unlocking an unheld mutex.
- Ordinary-write, delete, recover-pending-writes and claim-ref pushes keep holding the mutex across their pushes and retries; only the flush path releases it.
- Three new integration tests prove the flush push releases the mutex, a concurrent write during a parked flush push stays pending, and an ordinary write still holds the mutex across its push.
- One stale deadline test is updated to the new contract: a write during a parked background flush push now stages and enqueues instead of blocking behind the flush push.
</summary>

<objective>
Fix spec `030-bug-pull-flush-push-mutex-release` (flush half): in `pkg/git/git.go`, make the flush path release its repository-mutex lease before `pushWithRetry`, re-acquire the lease for each retry's fetch-and-merge, clear only the pending entries it committed (unchanged since its snapshot), and re-acquire the lease before recording its outcome; add the flush and ordinary-write-scope tests to `pkg/git/pull_flush_mutex_scope_test.go`; update the one stale deadline test to the new contract.
</objective>

<context>
This prompt depends on prompt 1 (`prompts/1-spec-030-pull-mutex-scope.md`) having landed: the `repoLockLease` type, `newRepoLockLease`, `withRepoLockLease`, `repoLockLeaseFromContext`, the lease-aware `pushWithRetry`/`retryPush`/`rescueDirtyTree`, and `pkg/git/pull_flush_mutex_scope_test.go` with `installBlockingNonLockPushHook`, `installBlockingPreMergeCommitHook`, `parkCount`, `commitFile`, `assertRepoMutexFree`. If `repoLockLease` is missing from `pkg/git/git.go` or `pkg/git/pull_flush_mutex_scope_test.go` does not exist, stop and report the missing dependency instead of recreating prompt 1's work.

Read before changing anything:

- `specs/in-progress/030-bug-pull-flush-push-mutex-release.md` — Summary, Problem, Goal, Desired Behavior 3, 4, 5, 6, 7, Non-goals, Constraints, Failure Modes, Assumptions, AC2, AC4, AC5, AC6.
- `prompts/1-spec-030-pull-mutex-scope.md` — the lease helpers, `pushWithRetry`/`retryPush` changes and the new test file's helpers.
- `pkg/git/git.go` — `repoLockLease`, `newRepoLockLease`, `withRepoLockLease`, `repoLockLeaseFromContext`, `pushWithRetry`, `FlushPending`, `FlushPendingIfDue`, `flushPendingLocked`, `retainCommitAfterFailedPushLocked`, `flushCommitMessageLocked`, `beginBackgroundFlush`, `DeleteFile`, `WriteFile`, `writeFileLocked`, `RecoverPendingWrites`, `pendingWrite`, `enqueuePendingLocked`.
- `pkg/git/push_metrics.go` — `withPushTiming`, `pushTiming.recordLockWait` (first acquisition only), `recordLockWaitForContext`.
- `pkg/git/pull_flush_mutex_scope_test.go` — the file created by prompt 1 and its helpers.
- `pkg/git/lock_priority_test.go` — `newLockPriorityFixture`, `lockPriorityLongCoalesce`, `priorityOrdinarySeed`, `priorityOrdinaryUpdated`, `lockPriorityPendingCount`.
- `pkg/git/locks_test.go` (`remoteHead`, `waitForFile`), `pkg/git/claim_refs_test.go` (`mustGit`), `pkg/git/git_test.go` (`captureSlogLogs`, `shellQuote`), `pkg/git/coalesce_test.go` (`waitFor`), `pkg/git/coalesce_durability_test.go` (`TestFlushPushFailureKeepsPending`), `pkg/git/flush_deadline_test.go` (`TestFlushDeadlineCut`, `TestFlushPendingRespectsDeadlineDuringBackgroundFlush`, `TestWriteFileRespectsDeadlineDuringBackgroundFlush`), `pkg/git/flush_rescue_test.go`, `pkg/git/flush_retained_commit_test.go`.
- `pkg/git/export_test.go` — the frozen seams `HoldRepoLockForTest`, `WaitBackgroundFlushForTest`; do NOT change any signature.
- `docs/dod.md` — project Definition of Done.

Coding guides (in-container paths):

- `/home/node/.claude/plugins/marketplaces/coding/docs/go-concurrency-patterns.md`
- `/home/node/.claude/plugins/marketplaces/coding/docs/go-error-wrapping-guide.md`
- `/home/node/.claude/plugins/marketplaces/coding/docs/go-testing-guide.md`
- `/home/node/.claude/plugins/marketplaces/coding/docs/go-precommit.md`
</context>

<requirements>

## 1. Snapshot-clear the flushed pending entries (`pkg/git/git.go`)

Add a helper next to `flushPendingLocked`:

```go
// clearFlushedPendingLocked removes the pending entries the flush committed,
// leaving any entry created or updated while the push was in flight for the
// next flush. An entry is cleared only when it is unchanged since snapshot (the
// same created flag and firstSeen/lastModified instants). The caller holds the
// repository mutex.
func (g *git) clearFlushedPendingLocked(snapshot map[string]pendingWrite) {
	for path, entry := range snapshot {
		current, ok := g.pending[path]
		if !ok {
			continue
		}
		if current.created == entry.created &&
			current.firstSeen.Equal(entry.firstSeen) &&
			current.lastModified.Equal(entry.lastModified) {
			delete(g.pending, path)
		}
	}
	g.metrics.SetWritePending(len(g.pending))
}
```

`enqueuePendingLocked` preserves `created` and `firstSeen` on an update and refreshes `lastModified` with `time.Now()`, so an update arriving during the push changes `lastModified` and is kept; a new path is absent from `snapshot` and is kept.

## 2. `flushPendingLocked` releases the lease before the push and re-acquires it for its outcome (`pkg/git/git.go`)

Replace `flushPendingLocked` with:

```go
// flushPendingLocked commits and pushes the pending write set. The repository
// mutex is held only for reading the pending snapshot, building the commit
// message and running git commit; the push runs without it, the retry's
// fetch-and-merge re-acquires it and releases it again before the retried push,
// and the mutex is re-acquired before the flush records its outcome. A push
// failure or a flush cut at its own deadline leaves the commit at HEAD, clears
// the pending entries it committed, and returns the push error. The caller
// holds g.mu and passes its lease in ctx.
func (g *git) flushPendingLocked(ctx context.Context) error {
	lease := repoLockLeaseFromContext(ctx)
	if len(g.pending) == 0 {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return errors.Wrap(ctx, err, "flush pending writes")
	}

	paths := make([]string, 0, len(g.pending))
	snapshot := make(map[string]pendingWrite, len(g.pending))
	for path, entry := range g.pending {
		paths = append(paths, path)
		snapshot[path] = entry
	}
	sort.Strings(paths)
	message := g.flushCommitMessageLocked(paths)

	commitOut, err := g.runCmdRaw(ctx, g.repoPath, "commit", "-m", message)
	if err != nil && !strings.Contains(string(commitOut), "nothing to commit") {
		g.metrics.IncWriteFlush("error")
		return errors.Wrapf(ctx, err, "git commit: %s", strings.TrimSpace(string(commitOut)))
	}

	pushOutcome := "skipped"
	if g.hasRemote(ctx) {
		if pushErr := g.pushWithRetry(ctx, ""); pushErr != nil {
			// pushWithRetry re-acquires with the caller's ctx, which may be done
			// when the flush was cut at its deadline; a non-cancelled re-acquire
			// guarantees the retained commit and the pending clear run under the
			// repository mutex. The lease stays unheld if the acquire fails and
			// the guarded release is then a no-op.
			if acquireErr := lease.acquire(context.WithoutCancel(ctx)); acquireErr != nil {
				g.metrics.IncWriteFlush("error")
				return errors.Wrap(ctx, pushErr, "git push")
			}
			g.retainCommitAfterFailedPushLocked(ctx, paths, snapshot, pushErr)
			g.metrics.IncWriteFlush("error")
			return errors.Wrap(ctx, pushErr, "git push")
		}
		pushOutcome = "ok"
	}

	g.clearFlushedPendingLocked(snapshot)
	g.metrics.IncWriteFlush("ok")
	slog.InfoContext(
		ctx,
		"git-rest: flushed pending writes",
		"paths", len(paths),
		"push", pushOutcome,
	)
	return nil
}
```

`pushWithRetry` already releases the lease before every push attempt, lets `retryPush` re-acquire/release it for each retry's fetch-and-merge, and re-acquires the lease before returning (with `context.WithoutCancel` on success, with `ctx` on failure). Do not change `pushWithRetry`, `retryPush` or `rescueDirtyTree` in this prompt.

Update `retainCommitAfterFailedPushLocked` to take the snapshot and clear only the committed entries:

```go
// retainCommitAfterFailedPushLocked keeps the commit a failed flush push left at
// HEAD and clears the pending entries it committed, so a delivery failure never
// unmakes the write: the commit stays in local history for the next pull to push
// or merge, and a write that arrived during the push stays pending. The HEAD read
// runs without cancellation because a flush cut by its own deadline still holds a
// committed HEAD, and rev-parse is a fast local operation. The caller holds the
// repository mutex.
func (g *git) retainCommitAfterFailedPushLocked(
	ctx context.Context,
	paths []string,
	snapshot map[string]pendingWrite,
	pushErr error,
) {
	headOut, headErr := g.runCmdOutput(
		context.WithoutCancel(ctx), g.repoPath, "rev-parse", "HEAD",
	)
	g.clearFlushedPendingLocked(snapshot)
	if headErr != nil {
		slog.WarnContext(
			ctx,
			"git-rest: flush push failed, commit retained",
			"paths", len(paths),
			"error", pushErr.Error(),
			"head_error", headErr.Error(),
		)
		return
	}
	slog.WarnContext(
		ctx,
		"git-rest: flush push failed, commit retained",
		"commit", strings.TrimSpace(string(headOut)),
		"paths", len(paths),
		"error", pushErr.Error(),
	)
}
```

## 3. Flush callers pass their lease (`pkg/git/git.go`)

3.1 `FlushPending`:

```go
func (g *git) FlushPending(ctx context.Context) error {
	ctx, _ = withPushTiming(ctx)
	if err := g.lockWithContext(ctx); err != nil {
		return errors.Wrap(ctx, err, "flush pending writes")
	}
	lease := newRepoLockLease(g)
	defer lease.release()
	return g.flushPendingLocked(withRepoLockLease(ctx, lease))
}
```

3.2 `FlushPendingIfDue`: replace `defer g.mu.Unlock()` with

```go
	lease := newRepoLockLease(g)
	defer lease.release()
```

and change the final call to `return g.flushPendingLocked(withRepoLockLease(ctx, lease))`. Keep the empty-pending and not-due early returns unchanged (the lease is held and the deferred guarded release unlocks on return).

3.3 `beginBackgroundFlush`: update the doc comment sentence "The flush holds g.mu for its whole run, so no other git operation overlaps it." to state that the flush holds `g.mu` only for its local work (reading the pending set, building the message and running `git commit`) and releases it before the push, so a lock take or release, a pull or an ordinary write acquires it and completes while the flush push is in flight. In the `run.Run` closure, after `g.lockWithContext(flushCtx)` succeeds, add:

```go
		lease := newRepoLockLease(g)
		defer lease.release()
```

and change the call to `if err := g.flushPendingLocked(withRepoLockLease(flushCtx, lease)); err != nil {`. Keep the `flush lock wait cancelled`, `flush started`, `flush deadline exceeded` and `flush pending writes before pull failed` log lines unchanged.

3.4 `DeleteFile`: replace

```go
	defer g.mu.Unlock()

	// Flush pending writes first: a delete that jumped the queue would leave the
	// path re-created by the later flush.
	if err := g.flushPendingLocked(ctx); err != nil {
```

with

```go
	lease := newRepoLockLease(g)
	defer lease.release()

	// Flush pending writes first: a delete that jumped the queue would leave the
	// path re-created by the later flush. The flush releases the repository mutex
	// before its own push and re-acquires it before returning; this delete's own
	// push keeps the mutex held across the push and its retries.
	if err := g.flushPendingLocked(withRepoLockLease(ctx, lease)); err != nil {
```

Leave the rest of `DeleteFile` unchanged: its own `g.pushWithRetry(ctx, "")` uses the plain `ctx` with no lease, so the delete push keeps holding the mutex across the push and its retries.

3.5 Do NOT change `RecoverPendingWrites`, `WriteFile`, `WriteFileIfAbsent`, `writeFileLocked`, `claim_refs.go`, `claim_mirror.go` or `locks.go`: those push paths keep their current mutex scope.

## 4. Integration tests for AC2, AC4 and AC6 (`pkg/git/pull_flush_mutex_scope_test.go`, package `git_test`)

Add these plain top-level `testing` tests to the existing `pkg/git/pull_flush_mutex_scope_test.go` created by prompt 1 (package `git_test`; add the `"errors"` and `"github.com/bborbe/git-rest/mocks"` imports only if needed by the assertions you write; keep the file compiling against `621e7629`). Reuse the existing helpers; do not change any existing helper signature.

4.1 `TestFlushPushReleasesRepositoryMutexBeforePush` (AC2):

- `client, fake, _, bare := newLockPriorityFixture(t, lockPriorityLongCoalesce())`.
- `client.WriteFile(ctx, "tasks/ordinary.md", []byte(priorityOrdinaryUpdated))`; assert `lockPriorityPendingCount(fake) == 1`.
- `marker, release, _ := installBlockingNonLockPushHook(t, bare)`.
- `buf, restore := captureSlogLogs(); defer restore()`.
- Start `client.FlushPending(ctx)` in a goroutine (`flushDone := make(chan error, 1)`); `waitForFile(t, marker, 10*time.Second)` proves the flush push is parked.
- Probe the repository mutex with `git.HoldRepoLockForTest` in a goroutine and a 2 s timeout:

```go
	acquired := make(chan func(), 1)
	go func() { acquired <- git.HoldRepoLockForTest(client) }()
	var releaseLock func()
	select {
	case releaseLock = <-acquired:
	case <-time.After(2 * time.Second):
	}
	if releaseLock == nil {
		// Release the hook so the parked flush finishes and the probe goroutine
		// drains before failing, rather than leaking a blocked waiter.
		_ = os.WriteFile(release, []byte("go\n"), 0o600)
		select {
		case releaseLock = <-acquired:
			releaseLock()
		case <-time.After(10 * time.Second):
		}
		select {
		case <-flushDone:
		case <-time.After(30 * time.Second):
		}
		t.Fatal("repository mutex was not acquirable while the flush push was parked")
	}
	releaseLock()
```

- Write `release`; wait up to 30 s for `flushDone`; assert nil.
- Assert the logs contain `git-rest: flushed pending writes` with `push=ok`, and `mustGit(t, bare, "show", "main:tasks/ordinary.md")` contains `updated`.
- Comment above the test: on `621e7629` the probe times out because `FlushPending` holds the repository mutex across its push; it passes after this change.

4.2 `TestFlushPushKeepsConcurrentWritePending` (AC4):

- `client, fake, _, bare := newLockPriorityFixture(t, lockPriorityLongCoalesce())`.
- `client.WriteFile(ctx, "tasks/ordinary.md", []byte(priorityOrdinaryUpdated))` (pending 1).
- `marker, release, _ := installBlockingNonLockPushHook(t, bare)`; `buf, restore := captureSlogLogs(); defer restore()`.
- Start `client.FlushPending(ctx)` in a goroutine (`flushDone`); `waitForFile(t, marker, 10*time.Second)` (flush push parked).
- With a 5 s context, write a new coalesced file: `writeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second); defer cancel(); if err := client.WriteFile(writeCtx, "tasks/second.md", []byte("---\ntitle: Second\nstatus: todo\nphase: execution\n---\n# Second\n\nsecond\n")); err != nil { t.Fatalf("write during parked flush push: %v", err) }`. Assert `lockPriorityPendingCount(fake) == 2` (the new write is staged and pending while the mutex is free).
- Write `release`; wait up to 30 s for `flushDone`; assert nil.
- Assert exactly one `git-rest: flushed pending writes` log line so far; that line contains `paths=1` and `push=ok` (it excludes the new file). Assert `lockPriorityPendingCount(fake) == 1` (the new file stays pending). Assert the flush commit on origin changed only `tasks/ordinary.md`: `firstHead := remoteHead(t, bare)`; `strings.Fields(mustGit(t, bare, "show", "--name-only", "--format=", firstHead))` equals `[]string{"tasks/ordinary.md"}`.
- Remove the origin hook so the second flush's push is not parked: `if err := os.Remove(filepath.Join(bare, "hooks", "pre-receive")); err != nil { t.Fatalf("remove blocking hook: %v", err) }`.
- Call `client.FlushPending(ctx)`; assert nil. Assert the logs now contain two `git-rest: flushed pending writes` lines; the second line contains `paths=1` and `push=ok` (it carries the new file). Assert `lockPriorityPendingCount(fake) == 0`.
- Assert the new write reached origin: `mustGit(t, bare, "show", "main:tasks/second.md")` contains `second`, and `mustGit(t, bare, "log", "-1", "--format=%s", "main")` equals `git-rest: create tasks/second.md`.
- Comment above the test: on `621e7629` the write during the parked flush push blocks on the repository mutex and fails its deadline; after the fix it stages and stays pending for the next flush.

4.3 `TestOrdinaryWritePushKeepsRepositoryMutex` (AC6):

- `client, _, _, bare := newLockPriorityFixture(t)` (coalescing is disabled by default — no `WithCoalesce` option).
- `marker, release, _ := installBlockingNonLockPushHook(t, bare)`.
- Start `client.WriteFile(ctx, "tasks/ordinary.md", []byte(priorityOrdinaryUpdated))` in a goroutine (`writeDone := make(chan error, 1)`); `waitForFile(t, marker, 10*time.Second)`. Add a comment: the marker assertion runs before the probe so a run that never parked the push cannot pass.
- While the push is parked, call `client.FlushPending` with a 2 s context deadline; assert the error is non-nil and `errors.Is(err, context.DeadlineExceeded)` is true (the ordinary write still holds the repository mutex across its push and its retries).
- Write `release`; wait up to 30 s for `writeDone`; assert nil.
- Assert `mustGit(t, bare, "show", "main:tasks/ordinary.md")` contains `updated`.
- Comment above the test: the test passes both on `621e7629` and on the fix, and fails against a build that releases the repository mutex before an ordinary write's push (mutation check).

## 5. Update the stale deadline test (`pkg/git/flush_deadline_test.go`)

The existing `TestWriteFileRespectsDeadlineDuringBackgroundFlush` asserts the pre-fix behaviour (a coalesced write fails at its 200 ms deadline while a background flush push is in flight) and contradicts AC4. Update only this test:

5.1 Replace its doc comment with one stating the new contract: the background flush releases the repository mutex before its push, so a write whose context has a 200 ms deadline acquires the mutex, stages the file and enqueues it immediately while the flush push is parked in the slow hook; it no longer blocks behind the flush push, and the new write stays pending for the next flush.

5.2 Capture the metrics fake: change `client, _, _, bare := newCoalesceFixtureWithMetricsAndOptions(...)` to `client, fake, _, bare := newCoalesceFixtureWithMetricsAndOptions(...)`.

5.3 Replace

```go
	writeCtx, writeCancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer writeCancel()
	started := time.Now()
	if err := client.WriteFile(writeCtx, "notes/y.md", []byte("M")); err == nil {
		t.Fatal("want WriteFile to fail at its deadline while the background flush holds the mutex")
	}
	if elapsed := time.Since(started); elapsed > 1500*time.Millisecond {
		t.Fatalf("WriteFile blocked for %v past its 200ms deadline", elapsed)
	}
```

with

```go
	writeCtx, writeCancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer writeCancel()
	started := time.Now()
	if err := client.WriteFile(writeCtx, "notes/y.md", []byte("M")); err != nil {
		t.Fatalf(
			"WriteFile while the background flush push is parked: %v; want it to stage and enqueue",
			err,
		)
	}
	if elapsed := time.Since(started); elapsed > 1500*time.Millisecond {
		t.Fatalf("WriteFile blocked for %v behind the parked background flush push", elapsed)
	}
```

5.4 After `git.WaitBackgroundFlushForTest(client)`, assert the new write stayed pending for the next flush: `if got := lockPriorityPendingCount(fake); got != 1 { t.Fatalf("pending count after background flush = %d, want 1 (notes/y.md)", got) }`. Keep the existing `landed` assertion for `git-rest: update notes/x.md` on origin.

Do NOT modify any other test in `pkg/git/flush_deadline_test.go` and do not modify any other existing test file (`pkg/git/lock_priority_test.go`, `pkg/git/locks_test.go`, `pkg/git/coalesce_test.go`, `pkg/git/export_test.go`, etc.).

</requirements>

<constraints>
- Do NOT commit — dark-factory handles git.
- Do NOT modify `CHANGELOG.md`, `docs/deployment.md` or `docs/locks.md` in this prompt; prompt 3 adds those.
- Do NOT modify `pkg/git/lock_priority_test.go`, `pkg/git/export_test.go`, or any existing test file other than the single test `TestWriteFileRespectsDeadlineDuringBackgroundFlush` in `pkg/git/flush_deadline_test.go`.
- The existing test helpers (`newLockPriorityFixture`, `captureSlogLogs`, `waitForFile`, `waitFor`, `git.HoldRepoLockForTest`, `git.WaitBackgroundFlushForTest`, `git.WithFlushTimeout`) are frozen contracts — use them as they are; do not change their signatures.
- Errors wrapped with `github.com/bborbe/errors`; no `fmt.Errorf`. `log/slog` in `pkg/git`; `pkg/git/yaml_merge_resolver.go` keeps `glog` — do not touch it.
- Timestamps from the injected `libtime` getter, never `time.Now()` in new non-test code. No new `context.Background()` in non-test `pkg/` code; thread the caller's `ctx`. `context.WithoutCancel(ctx)` is allowed where stated.
- The mutex must never be unlocked when not held: every release path is paired with the lease's held-state guard, so a cancelled retry, a failed re-acquire or a failed push cannot double-unlock or unlock an unheld mutex.
- The mutex release is per-caller: only the pull path (prompt 1) and the flush path release the mutex before their pushes; ordinary write, delete, recover-pending-writes and claim-ref pushes keep holding it across the push and its retries.
- No new metric, flag or alert; the four-part push metric keeps its series and labels and still records the wait of the operation's first mutex acquisition as `git_rest_push_lock_wait_seconds`.
- The flush commit content and message (`git-rest: create/update ...`), the retry count (5) and backoff, the four-part push metric, the retained-commit behaviour and the `v0.51.3` lock path keep their behaviour and series. The `git-rest: flushed pending writes` log line keeps `paths` (the committed snapshot count) and `push` fields; `git-rest: flush push failed, commit retained` keeps `commit`, `paths` and `error`.
- Security: no new HTTP surface and no change to the gateway-secret middleware or lock validation; the mutex-free flush push uses the same non-force `git push` invocation with a locally committed SHA.
- `make precommit` exits 0.
</constraints>

<verification>
Run from the repository root inside the container:

```
go test ./pkg/git -race -count=1 -run 'TestFlushPushReleasesRepositoryMutexBeforePush|TestFlushPushKeepsConcurrentWritePending|TestOrdinaryWritePushKeepsRepositoryMutex'
go test ./pkg/git -race -count=1 -run 'TestFlush|TestCoalesc|TestWriteFile|TestDelete|TestRecoverPendingWrites'
make precommit
```

All three commands must exit 0. `make precommit` includes `test`, so it also covers the existing flush, coalescing, pull and lock suites.

Confirm the new tests exist in the shared test file:

```
grep -c 'func TestFlushPushReleasesRepositoryMutexBeforePush\|func TestFlushPushKeepsConcurrentWritePending\|func TestOrdinaryWritePushKeepsRepositoryMutex' pkg/git/pull_flush_mutex_scope_test.go
```

prints `3`.
</verification>
