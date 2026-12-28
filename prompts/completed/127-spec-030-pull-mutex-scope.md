---
status: completed
spec: [030-bug-pull-flush-push-mutex-release]
summary: Added a guarded repository-mutex lease, released the mutex before every pull-path push with re-acquisition for retry fetch-and-merge, updated the lock-priority spec, added the five pull-path integration tests, and updated CHANGELOG.md.
execution_id: a13bbe20-e6ac-574b-b2bf-c9dfdc1fccd0-exec-127-spec-030-pull-mutex-scope
dark-factory-version: dev
created: "2026-12-28T14:57:19Z"
queued: "2026-12-28T15:39:37Z"
started: "2026-12-28T15:39:39Z"
completed: "2026-12-28T16:08:46Z"
branch: dark-factory/bug-pull-flush-push-mutex-release
task: a13bbe20-e6ac-574b-b2bf-c9dfdc1fccd0
---

# Release the repository mutex before every pull-path push

<summary>
- A pull now holds the repository mutex only for its local work — the fetch, the state detection, the merge and the commit construction — and releases it before every push it performs.
- The local-ahead push, the merge-and-push, the resolved-conflict push and the dirty-tree rescue push all run without the repository mutex, so a lock take, lock release, flush or ordinary write waiting for the mutex acquires it and completes while a pull push is in flight.
- Each push retry's fetch-and-merge re-acquires the repository mutex for that fetch-and-merge and releases it again before the retried push; the mutex is held again before the pull returns to its caller.
- A guarded lease tracks whether the repository mutex is held, so a cancelled retry, a failed re-acquire or a failed push can never unlock an unheld mutex or double-unlock it.
- Ordinary writes, deletes, recover-pending-writes and claim-ref pushes keep holding the mutex across their pushes and retries; only the pull path releases it.
- The pull state machine, the conflict resolution and quarantine, the dirty-tree rescue semantics, the retry count and backoff, and the four-part push metric stay unchanged.
- One existing lock-priority spec is updated to the new mutex scope: while a pull's merge-and-push is parked, a lock take no longer queues behind the pull and completes against the remote head, still returning the held-lock error.
- Five new integration tests prove the four pull-path pushes release the mutex and the retry's fetch-and-merge re-acquires it.
</summary>

<objective>
Fix spec `030-bug-pull-flush-push-mutex-release` (pull half): introduce a guarded repository-mutex lease in `pkg/git/git.go`, make `Pull` and its push helpers release the mutex before every pull-path push and re-acquire it for each retry's fetch-and-merge, keep every other push path's mutex scope unchanged, add the five pull-path integration tests in `pkg/git/pull_flush_mutex_scope_test.go`, and update Part 2 of the Ginkgo spec `waits for the repository mutex then rechecks` in `pkg/git/lock_priority_test.go` to the new mutex scope.
</objective>

<context>
Read before changing anything:

- `specs/in-progress/030-bug-pull-flush-push-mutex-release.md` — Summary, Problem, Goal, Desired Behavior 1, 2, 6, 7, Non-goals, Constraints, Failure Modes, Assumptions, AC1, AC3, AC5, Suggested Decomposition.
- `docs/dod.md` — project Definition of Done.
- `pkg/git/git.go` — `lockWithContext`, `lockPriorityWithContextContended`, `pushWithRetry`, `retryPush`, `pushBackoff`, `Pull`, `syncWithUpstream`, `fastForwardOrRescue`, `pullMergeAndPush`, `mergeWithDirtyTreeRescue`, `rescueDirtyTree`, `commitAndPushMerge`, `resolveConflictMerge`, `resolveConflictPaths`, `pullFetchSHAs`, `WriteFile`, `writeFileLocked`, `FlushPending`, `FlushPendingIfDue`, `flushPendingLocked`, `beginBackgroundFlush`, `DeleteFile`, `RecoverPendingWrites`.
- `pkg/git/repomutex.go` — `repoMutex` (`Lock`, `LockPriority`, `Unlock`; `Unlock` panics on an unlocked mutex; the handoff is direct).
- `pkg/git/push_metrics.go` — `withPushTiming`, `pushTiming.recordLockWait` (records only the first acquisition per operation), `recordLockWaitForContext`, `runPushOnce`.
- `pkg/git/locks.go` — the v0.51.3 lock-path pattern (`takeLockAttemptLocked`, `releaseLockAttemptLocked`): local work under the mutex, `g.mu.Unlock()` before the push, no defer-unlock across the push.
- `pkg/git/export_test.go` — the frozen test seams `HoldRepoLockForTest`, `RepoMutexWaitersForTest`, `WaitBackgroundFlushForTest`, `RetryPushForTest`; do NOT change any signature.
- `pkg/git/lock_priority_test.go` — the Ginkgo spec `waits for the repository mutex then rechecks` (Part 2, `client2`/`bare2`) and the helpers `newLockPriorityFixture`, `newLockPriorityPeer`, `lockPriorityLongCoalesce`, `priorityOrdinarySeed`, `priorityOrdinaryUpdated`, `lockPriorityBlockingPreReceiveHook`.
- `pkg/git/lock_mutex_scope_test.go` — the plain-`testing` style and hook-helper style for the new test file.
- `pkg/git/locks_test.go` (`lockTestRequest`, `remoteHead`, `waitForFile`), `pkg/git/claim_refs_test.go` (`mustGit`, `configureClaimIdentity`), `pkg/git/git_test.go` (`captureSlogLogs`, `shellQuote`), `pkg/git/coalesce_test.go` (`waitFor`), `pkg/git/lock_index_test.go` (`ginkgoTestT`).
- `pkg/git/resolve_conflict_merge_test.go` — internal tests call `resolveConflictPaths` and `resolveConflictMerge` with their current signatures and no mutex held; their signatures must NOT change.
- `pkg/git/git_test.go` `Describe("Dirty tree rescue on the push-retry path")` — calls `git.RetryPushForTest(ctx, pg, upstreamRef(), 2)`, so `retryPush(ctx, upstream, nextAttempt)` keeps its signature and works when called without a lease in ctx.
- `pkg/git/flush_deadline_test.go` — the plain-`testing` fixture patterns; prompt 2 handles the flush path and its tests.

Coding guides (in-container paths):

- `/home/node/.claude/plugins/marketplaces/coding/docs/go-concurrency-patterns.md`
- `/home/node/.claude/plugins/marketplaces/coding/docs/go-error-wrapping-guide.md`
- `/home/node/.claude/plugins/marketplaces/coding/docs/go-testing-guide.md`
- `/home/node/.claude/plugins/marketplaces/coding/docs/go-precommit.md`
- `/home/node/.claude/plugins/marketplaces/coding/docs/go-doc-best-practices.md`
</context>

<requirements>

## 1. Guarded repository-mutex lease (`pkg/git/git.go`)

Add the lease type and context helpers in `pkg/git/git.go` directly after `lockPriorityWithContextContended` (keep `pkg/git/repomutex.go` unchanged):

```go
// repoLockLeaseKey is the context key under which an operation carries its
// repository-mutex lease to the push helpers.
type repoLockLeaseKey struct{}

// repoLockLease guards the repository mutex for one operation that releases it
// before a push and re-acquires it for local work. held records whether the
// lease currently owns the mutex, so a release is issued only while held and a
// failed re-acquire leaves the lease unheld instead of unlocking an unheld
// mutex. A lease belongs to one operation and is not safe for concurrent use.
type repoLockLease struct {
	g    *git
	held bool
}

// newRepoLockLease wraps a repository mutex the caller already holds.
func newRepoLockLease(g *git) *repoLockLease {
	return &repoLockLease{g: g, held: true}
}

// release unlocks the repository mutex when the lease holds it and marks the
// lease unheld. A nil or already-released lease is a no-op.
func (l *repoLockLease) release() {
	if l == nil || !l.held {
		return
	}
	l.g.mu.Unlock()
	l.held = false
}

// acquire re-acquires the repository mutex for the lease, honouring ctx, and
// marks the lease held on success. A failed acquire leaves the lease unheld.
// A nil or already-held lease is a no-op.
func (l *repoLockLease) acquire(ctx context.Context) error {
	if l == nil || l.held {
		return nil
	}
	if err := l.g.lockWithContext(ctx); err != nil {
		return err
	}
	l.held = true
	return nil
}

// withRepoLockLease attaches lease to ctx so the push helpers can release the
// repository mutex before a push and re-acquire it afterwards.
func withRepoLockLease(ctx context.Context, lease *repoLockLease) context.Context {
	return context.WithValue(ctx, repoLockLeaseKey{}, lease)
}

// repoLockLeaseFromContext returns the repository-mutex lease attached to ctx,
// or nil when the operation keeps the mutex held across its pushes.
func repoLockLeaseFromContext(ctx context.Context) *repoLockLease {
	lease, _ := ctx.Value(repoLockLeaseKey{}).(*repoLockLease)
	return lease
}
```

`acquire` calls `lockWithContext`, which records the lock wait through `recordLockWaitForContext`; the first acquisition of the operation was already recorded, so re-acquisitions do not overwrite the `git_rest_push_lock_wait_seconds` observation. Do not add a new metric, flag or label.

## 2. `Pull` holds the lease for its body (`pkg/git/git.go`)

In `Pull`, replace

```go
	if err := g.lockWithContext(ctx); err != nil {
		return errors.Wrap(ctx, err, "pull lock")
	}
	defer g.mu.Unlock()
	// Refresh the backlog gauge once per pull cycle, after the merge attempt has
	// resolved. Registering this defer after the unlock defer keeps the walk under
	// the mutex and runs it on every exit path, so a no-op pull still counts a
	// deleted quarantine file down.
	defer g.refreshQuarantinedBacklog(ctx)
```

with

```go
	if err := g.lockWithContext(ctx); err != nil {
		return errors.Wrap(ctx, err, "pull lock")
	}
	lease := newRepoLockLease(g)
	defer lease.release()
	ctx = withRepoLockLease(ctx, lease)
	// Refresh the backlog gauge once per pull cycle, after the merge attempt has
	// resolved. Registering this defer after the lease release defer keeps the
	// walk under the mutex when the lease is held and runs it on every exit path,
	// so a no-op pull still counts a deleted quarantine file down.
	defer g.refreshQuarantinedBacklog(ctx)
```

`beginBackgroundFlush` is called before the pull acquires the mutex, so the flush goroutine does not inherit the pull's lease. Do not change `beginBackgroundFlush`, `FlushPending`, `FlushPendingIfDue`, `flushPendingLocked`, `DeleteFile` or `RecoverPendingWrites` in this prompt; prompt 2 handles the flush path.

## 3. `pushWithRetry` releases the lease before every attempt and re-acquires after (`pkg/git/git.go`)

Replace `pushWithRetry` with this version (keep `pushMaxAttempts`, `isRetryablePushRejection`, `pushBackoff`, `sleepPushBackoff`, `logPushSucceededAfterRetry` unchanged):

```go
// pushWithRetry pushes the current branch and retries in-attempt when git
// rejects the push because the remote moved after our fetch. A first-attempt
// success behaves exactly like a plain `git push`: no extra commands, no log
// line, no counter increment.
//
// When ctx carries a repository-mutex lease (the pull path), the lease is
// released before every push attempt and re-acquired after each attempt and
// each retry's fetch-and-merge, so the push runs without the repository mutex
// while the caller gets the mutex back when this function returns. Without a
// lease (ordinary write, delete, recover-pending-writes) the caller holds the
// mutex across the push and its retries, unchanged.
//
// upstream may be empty; it is resolved from @{u} only on the retry path, so a
// branch without an upstream still surfaces the plain push error unchanged.
func (g *git) pushWithRetry(ctx context.Context, upstream string) error {
	lease := repoLockLeaseFromContext(ctx)
	args := []string{"push"}
	for attempt := 1; attempt <= pushMaxAttempts; attempt++ {
		select {
		case <-ctx.Done():
			pushErr := errors.Wrap(ctx, ctx.Err(), "push retry cancelled")
			if acquireErr := lease.acquire(ctx); acquireErr != nil {
				return errors.Wrap(ctx, acquireErr, "re-acquire repository lock after push")
			}
			return pushErr
		default:
		}
		lease.release()
		start := g.currentDateTimeGetter.Now()
		out, err := g.runPushOnce(ctx, args...)
		g.metrics.ObserveGitOperation("push", time.Since(time.Time(start)).Seconds())
		if err == nil {
			// A successful push always hands the mutex back to the caller; the
			// non-cancelled context prevents a late deadline from stranding the
			// mutex unheld after the push already landed.
			if acquireErr := lease.acquire(context.WithoutCancel(ctx)); acquireErr != nil {
				return errors.Wrap(ctx, acquireErr, "re-acquire repository lock after push")
			}
			if attempt > 1 {
				g.logPushSucceededAfterRetry(ctx, attempt)
			}
			return nil
		}
		if !isRetryablePushRejection(string(out)) || attempt == pushMaxAttempts {
			pushErr := errors.Wrapf(ctx, err, "git %v: %s", args, out)
			if acquireErr := lease.acquire(ctx); acquireErr != nil {
				return errors.Wrap(ctx, acquireErr, "re-acquire repository lock after push")
			}
			return pushErr
		}
		if retryErr := g.retryPush(ctx, upstream, attempt+1); retryErr != nil {
			if acquireErr := lease.acquire(ctx); acquireErr != nil {
				return errors.Wrap(ctx, acquireErr, "re-acquire repository lock after retry")
			}
			return retryErr
		}
	}
	return lease.acquire(ctx)
}
```

The nil lease in the ordinary-write, delete and recover paths makes `lease.release()` and `lease.acquire(...)` no-ops, so those paths keep the mutex across the push and its retries exactly as before.

Update the `pushMaxAttempts` doc comment: the wait between attempts no longer runs under `g.mu` on the pull/flush paths; keep the bound because the flush's own deadline must cover the total retry wait (at most about 3 s with jitter).

## 4. `retryPush` re-acquires the lease for the fetch-and-merge (`pkg/git/git.go`)

Replace the body of `retryPush` (keep its signature `func (g *git) retryPush(ctx context.Context, upstream string, nextAttempt int) error` — `RetryPushForTest` calls it):

```go
// retryPush performs the work between two push attempts: backoff, upstream
// resolution (only when the caller did not know it), fetch and merge. When ctx
// carries a repository-mutex lease the lease is re-acquired for the
// fetch-and-merge and released before returning, so the retried push runs
// without the mutex; without a lease the caller holds the mutex across the
// fetch-and-merge. A merge failure aborts the half-finished merge so the
// repository is left clean and the error surfaces; the caller retains its
// commit (or the merge commit, when this merge succeeded and the following push
// failed), and the next pull's diverged-history path is where that conflict
// reaches the conflict machinery.
func (g *git) retryPush(ctx context.Context, upstream string, nextAttempt int) error {
	slog.InfoContext(ctx, "git-rest: push retry", "attempt", nextAttempt, "max", pushMaxAttempts)
	if err := sleepPushBackoff(ctx, nextAttempt); err != nil {
		return errors.Wrap(ctx, err, "push retry cancelled")
	}
	g.metrics.IncPushRetry()
	if upstream == "" {
		out, err := g.runCmdOutput(
			ctx, g.repoPath, "rev-parse", "--abbrev-ref", "--symbolic-full-name", "@{u}",
		)
		if err != nil {
			return errors.Wrap(ctx, err, "resolve upstream for push retry")
		}
		upstream = strings.TrimSpace(string(out))
	}
	lease := repoLockLeaseFromContext(ctx)
	if err := lease.acquire(ctx); err != nil {
		return errors.Wrap(ctx, err, "push retry repository lock")
	}
	defer lease.release()
	if err := g.runCmd(ctx, g.repoPath, "fetch"); err != nil {
		return errors.Wrap(ctx, err, "fetch before push retry")
	}
	g.recordFetchedServedHead(ctx, upstream)
	mergeOut, mergeErr, rescueErr := g.mergeWithDirtyTreeRescue(ctx, upstream)
	if rescueErr != nil {
		return errors.Wrap(ctx, rescueErr, "merge after dirty-tree rescue failed")
	}
	if mergeErr != nil {
		_, _ = g.runCmdRaw(ctx, g.repoPath, "merge", "--abort")
		slog.WarnContext(
			ctx,
			"git-rest: retry merge failed",
			"upstream",
			upstream,
			"err",
			mergeErr.Error(),
			"output",
			strings.TrimSpace(string(mergeOut)),
		)
		return errors.Wrapf(ctx, mergeErr, "merge %s failed", upstream)
	}
	return nil
}
```

The backoff sleep, `IncPushRetry` and `@{u}` resolution run before the acquire, so the mutex is free during the backoff. The `defer lease.release()` releases the mutex on every return path (including fetch/merge/rescue errors), so the next push attempt runs without the mutex; when the lease is nil (ordinary-write retry path and `RetryPushForTest`), acquire/release are no-ops and the caller's held mutex stays held.

## 5. `rescueDirtyTree` releases the lease before the rescue push (`pkg/git/git.go`)

In `rescueDirtyTree`, replace the block that runs `runPushOnce` with:

```go
	remote := strings.SplitN(upstream, "/", 2)[0]
	// The pull path releases the repository mutex before the rescue push and
	// re-acquires it before the reset and before returning; without a lease
	// (the ordinary-write retry path) the caller's mutex stays held across the
	// rescue push. The push metric's branch label resolves the served branch via
	// servedBranch(ctx); the rescued ref is rescue/<ts>, not the served branch,
	// but the served branch names the repository the rescue push ran against.
	lease := repoLockLeaseFromContext(ctx)
	lease.release()
	out, pushErr := g.runPushOnce(
		ctx,
		"push",
		remote,
		"refs/heads/"+branch+":refs/heads/"+branch,
	)
	if acquireErr := lease.acquire(ctx); acquireErr != nil {
		return errors.Wrap(ctx, acquireErr, "re-acquire repository lock after rescue push")
	}
	if pushErr != nil {
		slog.ErrorContext(
			ctx,
			"rescue push failed, leaving repo for inspection",
			"branch",
			branch,
			"err",
			pushErr.Error(),
			"output",
			strings.TrimSpace(string(out)),
		)
		return errors.Wrapf(
			ctx,
			pushErr,
			"rescue push failed, leaving repo for inspection: %s",
			strings.TrimSpace(string(out)),
		)
	}
```

The rest of `rescueDirtyTree` (the `rescue branch pushed` log, `IncPullRescue`, `reset --hard`, `clean -fd`) stays unchanged and runs under the re-acquired mutex. When the re-acquire fails the lease stays unheld and the error returns without an unlock of an unheld mutex.

Do NOT change `pullMergeAndPush`, `mergeWithDirtyTreeRescue`, `commitAndPushMerge`, `resolveConflictMerge`, `resolveConflictPaths`, `syncWithUpstream`, `fastForwardOrRescue`, `pullFetchSHAs` or `pullRebaseAndPush`: they call `pushWithRetry`/`rescueDirtyTree` with the ctx that carries the pull's lease, so they get the release/re-acquire behaviour without signature changes.

## 6. Update the lock-priority spec to the new pull-push mutex scope (`pkg/git/lock_priority_test.go`, AC5)

This is the ONLY existing test file changed in this prompt (and in the whole spec besides the stale write-deadline test prompt 2 flags). Do NOT modify any other existing test file or `pkg/git/export_test.go`.

6.1 Update the comment above Part 2 in the Ginkgo spec `waits for the repository mutex then rechecks` (the paragraph starting `// Part 2: a slow Pull merges a competing lock commit;`) to state the new mutex scope: while the pull's merge-and-push is parked, the repository mutex is free, so the take does not queue behind the pull; it acquires the mutex, fetches the served branch and sees the live competing lock, still returning `*LockHeldError`. Keep the existing note that the ordinary merge never combines two lock states.

6.2 Replace the Part 2 section from `hookMarker, hookRelease := lockPriorityBlockingPreReceiveHook(t, bare2)` through the `held2.LockID` assertion with:

```go
		hookMarker, hookRelease := lockPriorityBlockingPreReceiveHook(t, bare2)
		pullDone := make(chan error, 1)
		go func() {
			pullDone <- client2.Pull(ctx)
		}()
		Eventually(func() bool {
			_, err := os.Stat(hookMarker)
			return err == nil
		}, 10*time.Second, 10*time.Millisecond).Should(
			BeTrue(), "blocking hook marker did not appear",
		)

		// The pull releases the repository mutex before its merge-and-push, so
		// a take arriving while the push is parked does not queue behind the
		// pull: it acquires the mutex, fetches the served branch and resolves
		// against the remote head, still returning *LockHeldError because the
		// remote carries the live competing lock.
		takeDone2 := make(chan takeOutcome, 1)
		go func() {
			result, err := client2.TakeLock(ctx, "tasks/locked.md", lockTestRequest("loser-pull"))
			takeDone2 <- takeOutcome{result: result, err: err}
		}()
		var outcome2 takeOutcome
		select {
		case outcome2 = <-takeDone2:
		case <-time.After(10 * time.Second):
			Fail("TakeLock did not complete while the pull push was parked")
		}
		_, priorityWaiters := git.RepoMutexWaitersForTest(client2)
		Expect(priorityWaiters).To(
			Equal(0), "TakeLock queued as a priority waiter behind the parked pull",
		)
		var held2 *git.LockHeldError
		Expect(errors.As(outcome2.err, &held2)).To(
			BeTrue(), "expected *LockHeldError after merge, got %v", outcome2.err,
		)
		Expect(held2.LockID).To(
			Equal("competing-pull"), "blocking lock_id = %q, want competing-pull", held2.LockID,
		)
		Expect(
			os.WriteFile(hookRelease, []byte("go\n"), 0o600),
		).To(Succeed(), "release blocking hook")
		select {
		case err := <-pullDone:
			Expect(err).NotTo(HaveOccurred(), "Pull")
		case <-time.After(30 * time.Second):
			Fail("timed out waiting for Pull")
		}
```

6.3 Keep every remaining assertion of Part 2 unchanged: the two-parent merge commit (`rev-list --parents -n 1` has 3 fields), `origin/main` == final head, the merged task file carries only `competing-pull` lock state, and exactly one `git-rest: lock tasks/locked.md` commit on the remote. Do not change Part 1, the other specs, or any helper in the file.

## 7. New integration tests (`pkg/git/pull_flush_mutex_scope_test.go`, package `git_test`)

Create `pkg/git/pull_flush_mutex_scope_test.go` with the standard project license header (`// Copyright (c) 2026 Benjamin Borbe All rights reserved.` / `// Use of this source code is governed by a BSD-style` / `// license that can be found in the LICENSE file.`) and `package git_test`. Use plain top-level `testing` tests (like `pkg/git/lock_mutex_scope_test.go`). Use ONLY the existing helpers (`newLockPriorityFixture`, `newLockPriorityPeer`, `lockPriorityLongCoalesce`, `priorityOrdinarySeed`, `priorityOrdinaryUpdated`, `captureSlogLogs`, `waitFor`, `waitForFile`, `mustGit`, `configureClaimIdentity`, `remoteHead`, `shellQuote`, `git.HoldRepoLockForTest`, `git.WithFlushTimeout`) so the file compiles against `621e7629`; do not change any helper signature. Prompt 2 extends this same file with the flush tests — do not add flush or ordinary-write tests in this prompt.

7.1 Add these plain helper functions to the new file:

```go
// installBlockingNonLockPushHook installs a pre-receive hook on the bare origin
// that parks every push carrying a commit whose subject is not a lock or
// release commit. On each park it appends "parked" to count, touches marker,
// waits until release exists (bounded at 30 s), removes release and exits 0.
// Lock and release commits pass through immediately. A t.Cleanup writes release
// so a failed test never leaves the hook parked.
func installBlockingNonLockPushHook(t *testing.T, bare string) (marker, release, count string) {
	t.Helper()
	dir := t.TempDir()
	marker = filepath.Join(dir, "non-lock-push.marker")
	release = filepath.Join(dir, "non-lock-push.release")
	count = filepath.Join(dir, "non-lock-push.count")
	t.Cleanup(func() { _ = os.WriteFile(release, []byte("cleanup\n"), 0o600) })
	hooksDir := filepath.Join(bare, "hooks")
	if err := os.MkdirAll(hooksDir, 0o750); err != nil {
		t.Fatalf("mkdir hooks: %v", err)
	}
	hook := "#!/bin/sh\n" +
		"block=0\n" +
		"while read old new ref; do\n" +
		"  msg=$(git log -1 --format=%s \"$new\" 2>/dev/null)\n" +
		"  case \"$msg\" in\n" +
		"    'git-rest: lock '*|'git-rest: release '*) ;;\n" +
		"    *) block=1 ;;\n" +
		"  esac\n" +
		"done\n" +
		"if [ \"$block\" = \"1\" ]; then\n" +
		"  echo parked >> " + shellQuote(count) + "\n" +
		"  touch " + shellQuote(marker) + "\n" +
		"  i=0\n" +
		"  while [ ! -f " + shellQuote(release) + " ] && [ \"$i\" -lt 300 ]; do\n" +
		"    sleep 0.1\n" +
		"    i=$((i+1))\n" +
		"  done\n" +
		"  rm -f " + shellQuote(release) + "\n" +
		"fi\n" +
		"exit 0\n"
	if err := os.WriteFile(filepath.Join(hooksDir, "pre-receive"), []byte(hook), 0o750); err != nil {
		t.Fatalf("write pre-receive hook: %v", err)
	}
	mustGit(t, bare, "config", "core.hooksPath", "hooks")
	return marker, release, count
}

// installBlockingPreMergeCommitHook installs a pre-merge-commit hook in the
// work clone that touches marker and waits until release exists (bounded at
// 30 s), then exits 0. It pins core.hooksPath to the clone's .git/hooks
// directory so a global hooksPath cannot bypass it.
func installBlockingPreMergeCommitHook(t *testing.T, work string) (marker, release string) {
	t.Helper()
	dir := t.TempDir()
	marker = filepath.Join(dir, "pre-merge.marker")
	release = filepath.Join(dir, "pre-merge.release")
	t.Cleanup(func() { _ = os.WriteFile(release, []byte("cleanup\n"), 0o600) })
	hooksDir := filepath.Join(work, ".git", "hooks")
	if err := os.MkdirAll(hooksDir, 0o750); err != nil {
		t.Fatalf("mkdir work hooks: %v", err)
	}
	hook := "#!/bin/sh\n" +
		"touch " + shellQuote(marker) + "\n" +
		"i=0\n" +
		"while [ ! -f " + shellQuote(release) + " ] && [ \"$i\" -lt 300 ]; do\n" +
		"  sleep 0.1\n" +
		"  i=$((i+1))\n" +
		"done\n" +
		"exit 0\n"
	if err := os.WriteFile(
		filepath.Join(hooksDir, "pre-merge-commit"), []byte(hook), 0o750,
	); err != nil {
		t.Fatalf("write pre-merge-commit hook: %v", err)
	}
	mustGit(t, work, "config", "core.hooksPath", hooksDir)
	return marker, release
}

// parkCount returns how many times the non-lock hook has parked a push.
func parkCount(t *testing.T, count string) int {
	t.Helper()
	data, err := os.ReadFile(count)
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatalf("read park count: %v", err)
	}
	return strings.Count(string(data), "parked")
}

// commitFile writes content to path in repo, stages it and commits it.
func commitFile(t *testing.T, repo, path, content, message string) {
	t.Helper()
	full := filepath.Join(repo, path)
	if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	mustGit(t, repo, "add", path)
	mustGit(t, repo, "commit", "-m", message)
}

// assertRepoMutexFree fails unless the repository mutex can be acquired within
// timeout while a push is parked. The caller must have an empty pending set
// (FlushPending acquires the mutex and returns immediately).
func assertRepoMutexFree(t *testing.T, client git.Git, timeout time.Duration) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	if err := client.FlushPending(ctx); err != nil {
		t.Fatalf("repository mutex not acquirable while the push was parked: %v", err)
	}
}
```

7.2 Add `TestPullMergeAndPushReleasesRepositoryMutexBeforePush` (AC1, the incident path `merged diverged history`):

- `client, _, work, bare := newLockPriorityFixture(t)`.
- Local commit ahead of origin: `commitFile(t, work, "local.txt", "local\n", "local change")`.
- Peer advances origin: `peer, _ := newLockPriorityPeer(t, bare)`; `commitFile(t, peer, "peer.txt", "peer\n", "peer change")`; `mustGit(t, peer, "push", "origin", "main")`.
- `marker, release, _ := installBlockingNonLockPushHook(t, bare)`.
- Start `client.Pull(ctx)` in a goroutine (`pullDone := make(chan error, 1)`); `waitForFile(t, marker, 10*time.Second)` proves the merge-and-push is parked.
- `assertRepoMutexFree(t, client, 2*time.Second)`.
- Write `release`; wait up to 30 s for `pullDone`; assert nil.
- Assert `mustGit(t, bare, "rev-list", "--parents", "-n", "1", "main")` has 3 fields (the merge commit has two parents) and `mustGit(t, bare, "show", "main:local.txt")` contains `local` and `main:peer.txt` contains `peer`.
- Add a comment above the test recording that on `621e7629` (`v0.51.3`) `assertRepoMutexFree` times out (the pull holds the mutex across its merge-and-push) and that it passes after this change.

7.3 Add `TestPullPushReleasesRepositoryMutexBeforePush` (AC1, local ahead, origin unchanged):

- `client, _, work, bare := newLockPriorityFixture(t)`.
- `commitFile(t, work, "local.txt", "local\n", "local change")`.
- Install the hook; start `client.Pull(ctx)` in a goroutine; `waitForFile(t, marker, 10*time.Second)`.
- `assertRepoMutexFree(t, client, 2*time.Second)`.
- Write `release`; wait for `pullDone` (30 s); assert nil.
- Assert `remoteHead(t, bare)` equals `strings.TrimSpace(mustGit(t, work, "rev-parse", "HEAD"))`.
- Comment recording the pre-fix timeout on `621e7629`.

7.4 Add `TestPullResolvedConflictPushReleasesRepositoryMutexBeforePush` (AC1, resolved-conflict push):

- `client, _, work, bare := newLockPriorityFixture(t)` (its resolver is `git.NewMarkerResolver(work)`).
- Diverged history with a content conflict on `tasks/ordinary.md`: `commitFile(t, work, "tasks/ordinary.md", "LOCAL\n", "local edit")`; `peer, _ := newLockPriorityPeer(t, bare)`; `commitFile(t, peer, "tasks/ordinary.md", "REMOTE\n", "remote edit")`; `mustGit(t, peer, "push", "origin", "main")`.
- Install the hook; start `client.Pull(ctx)` in a goroutine; `waitForFile(t, marker, 10*time.Second)`.
- `assertRepoMutexFree(t, client, 2*time.Second)`.
- Write `release`; wait for `pullDone` (30 s); assert nil.
- Assert `mustGit(t, bare, "rev-list", "--parents", "-n", "1", "main")` has 3 fields, and `mustGit(t, bare, "show", "main:tasks/ordinary.md")` contains `<<<<<<<` and `>>>>>>>` (the marker resolver staged the conflicted content).
- Comment recording the pre-fix timeout on `621e7629`.

7.5 Add `TestPullRescuePushReleasesRepositoryMutexBeforePush` (AC1, dirty-tree rescue push):

- `client, _, work, bare := newLockPriorityFixture(t)`.
- Dirty working tree on `tasks/ordinary.md`: `os.WriteFile(filepath.Join(work, "tasks", "ordinary.md"), []byte("DIRTY LOCAL EDIT\n"), 0o600)` (no commit).
- Peer advances origin on the same path so the fast-forward merge refuses: `peer, _ := newLockPriorityPeer(t, bare)`; `commitFile(t, peer, "tasks/ordinary.md", "REMOTE EDIT\n", "remote edit")`; `mustGit(t, peer, "push", "origin", "main")`.
- Install the hook; start `client.Pull(ctx)` in a goroutine; `waitForFile(t, marker, 10*time.Second)` proves the rescue branch push (`git-rest: rescue dirty working tree`) is parked.
- `assertRepoMutexFree(t, client, 2*time.Second)`.
- Write `release`; wait for `pullDone` (30 s); assert nil.
- Assert the rescue branch reached origin: `strings.TrimSpace(mustGit(t, bare, "for-each-ref", "--format=%(refname)", "refs/heads/rescue/"))` is non-empty; assert the work tree is clean (`strings.TrimSpace(mustGit(t, work, "status", "--porcelain")) == ""`) and `tasks/ordinary.md` in work equals `REMOTE EDIT\n` (reset to the upstream state).
- Comment recording the pre-fix timeout on `621e7629`.

7.6 Add `TestPushRetryMergeHoldsRepositoryMutexAndPushReleasesIt` (AC3):

- `client, _, work, bare := newLockPriorityFixture(t)`.
- Local commit ahead: `commitFile(t, work, "local.txt", "local\n", "local change")`.
- `peer, _ := newLockPriorityPeer(t, bare)`; `commitFile(t, peer, "peer1.txt", "peer1\n", "peer1 change")`; `mustGit(t, peer, "push", "origin", "main")` (diverged history).
- Install the origin blocking non-lock hook (`marker, release, count := installBlockingNonLockPushHook(t, bare)`).
- Start `client.Pull(ctx)` in a goroutine (`pullDone`); `waitForFile(t, marker, 10*time.Second)` (first push parked).
- Assert `assertRepoMutexFree(t, client, 2*time.Second)` (the merge-and-push path released the mutex before the parked first push).
- Install the work clone's merge hook: `mergeMarker, mergeRelease := installBlockingPreMergeCommitHook(t, work)`.
- Advance origin again while the first push is parked: `commitFile(t, peer, "peer2.txt", "peer2\n", "peer2 change")`; `mustGit(t, peer, "push", "origin", "main")`.
- Write `release`; the first push is rejected non-fast-forward and the retry begins.
- `waitForFile(t, mergeMarker, 10*time.Second)` proves the retry's fetch-and-merge is parked.
- While the merge is parked, assert the mutex is HELD: `mergeCtx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond); err := client.FlushPending(mergeCtx); cancel();` — `err` must be non-nil (the mutex is held for the fetch-and-merge).
- Write `mergeRelease`; the merge completes and the retry releases the mutex before the retried push.
- Wait for the retried push to park again: `waitFor(t, 10*time.Second, func() bool { return parkCount(t, count) >= 2 })`.
- Assert `assertRepoMutexFree(t, client, 2*time.Second)` (the mutex is released before the retried push).
- Write `release`; wait for `pullDone` (30 s); assert nil.
- Assert the origin head is a merge commit (`rev-list --parents -n 1 main` has 3 fields) and carries all three files: `main:local.txt`, `main:peer1.txt`, `main:peer2.txt` via `mustGit(t, bare, "show", ...)`.
- Comment recording that on `621e7629` the first `assertRepoMutexFree` times out (the pull holds the mutex across the first push) and that it passes after this change.

7.7 Keep the file compiling against `621e7629`: only the listed existing helpers, no new export, no changes to `pkg/git/export_test.go`.

</requirements>

<constraints>
- Do NOT commit — dark-factory handles git.
- Do NOT modify `CHANGELOG.md`, `docs/deployment.md` or `docs/locks.md` in this prompt; prompt 3 adds those.
- Do NOT modify `pkg/git/flush_deadline_test.go`, `pkg/git/coalesce_test.go`, `pkg/git/locks_test.go`, `pkg/git/lock_race_test.go`, `pkg/git/resolve_conflict_merge_test.go`, `pkg/git/git_test.go`, `pkg/git/lock_mutex_scope_test.go` or `pkg/git/export_test.go`; only `pkg/git/lock_priority_test.go` is changed among existing test files, and only Part 2 of `waits for the repository mutex then rechecks`.
- The existing test helpers (`newLockPriorityFixture`, `newLockPriorityPeer`, `captureSlogLogs`, `waitForFile`, `waitFor`, `git.HoldRepoLockForTest`, `git.RepoMutexWaitersForTest`, `git.WithFlushTimeout`) are frozen contracts — use them as they are; do not change their signatures.
- Errors wrapped with `github.com/bborbe/errors`; no `fmt.Errorf`. `log/slog` in `pkg/git`; `pkg/git/yaml_merge_resolver.go` keeps `glog` — do not touch it.
- Timestamps from the injected `libtime` getter, never `time.Now()` in new non-test code. No new `context.Background()` in non-test `pkg/` code; thread the caller's `ctx`. `context.WithoutCancel(ctx)` is allowed where stated.
- The mutex must never be unlocked when not held: every release path is paired with the lease's held-state guard, so a cancelled retry, a failed re-acquire or a failed push cannot double-unlock or unlock an unheld mutex.
- The mutex release is per-caller: only the pull path releases the mutex before its pushes in this prompt; `pushWithRetry`'s other callers (ordinary write, delete, recover-pending-writes) keep holding it across the push and its retries. `FlushPending`/`FlushPendingIfDue`/`beginBackgroundFlush`/`DeleteFile` are untouched in this prompt (prompt 2).
- No new metric, flag or alert; the four-part push metric keeps its series and labels and still records the wait of the operation's first mutex acquisition as `git_rest_push_lock_wait_seconds`.
- The pull state machine (fast-forward / diverged / conflict resolution / dirty-tree rescue), `pushMaxAttempts` (5), `pushBackoff` (100 ms base, doubling, jitter), the four-part push metric and the `v0.51.3` lock path keep their behaviour and series.
- Security: the mutex-free pushes use the same non-force `git push` invocations with locally committed SHAs; no caller-supplied ref or force flag is introduced.
- `make precommit` exits 0.
</constraints>

<verification>
Run from the repository root inside the container:

```
go test ./pkg/git -race -count=1 -run 'TestPullMergeAndPushReleasesRepositoryMutexBeforePush|TestPullPushReleasesRepositoryMutexBeforePush|TestPullResolvedConflictPushReleasesRepositoryMutexBeforePush|TestPullRescuePushReleasesRepositoryMutexBeforePush|TestPushRetryMergeHoldsRepositoryMutexAndPushReleasesIt'
go test ./pkg/git -race -count=1 -ginkgo.focus 'waits for the repository mutex then rechecks'
make precommit
```

All three commands must exit 0. `make precommit` includes `test`, so it also covers the existing pull, conflict resolution and quarantine, dirty-tree rescue, flush and coalescing, and lock suites.

Confirm the new test file exists:

```
test -f pkg/git/pull_flush_mutex_scope_test.go && echo ok
```
</verification>
