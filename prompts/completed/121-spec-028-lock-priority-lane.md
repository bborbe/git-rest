---
status: completed
spec: [028-lock-commit-path]
summary: Implemented a priority-aware repository mutex serving lock takes/releases ahead of queued ordinary writes, routed lock attempt loops through it, added test seams plus AC9/AC15 priority tests (including the FIFO discrimination proof and HTTP/coalesce spec), and documented the change in CHANGELOG.md.
execution_id: 157bed2e-a848-5d87-b16b-181fbb7b742c-exec-121-spec-028-lock-priority-lane
dark-factory-version: dev
created: "2026-12-23T16:54:53Z"
queued: "2026-12-24T08:14:10Z"
started: "2026-12-24T10:29:16Z"
completed: "2026-12-24T11:08:41Z"
---

# Priority lane: lock ahead of ordinary writes and the repository mutex

<summary>
- A lock take or release is served ahead of queued ordinary writes when both are waiting for the repository mutex.
- A lock commit is always its own commit and is never batched into the coalesced pending-write flush.
- A lock request never waits for the coalesce window.
- A queued ordinary write still lands later, merging with the lock commit while keeping the remote's lock fields verbatim.
- Ordinary writes, pulls, flushes and claim-mirror updates keep their existing serialization and behaviour.
</summary>

<objective>
Implement Desired Behavior 7 of spec `028-lock-commit-path`: a priority-aware repository mutex that serves lock requests ahead of ordinary-write waiters, and cover AC9 (lock commits go before ordinary writes; lock is never batched with ordinary writes).
</objective>

<context>
Read `docs/dod.md` for the project Definition of Done. There is no repo-root `CLAUDE.md` — conventions are restated in `<constraints>`.

Read before changing anything:

- `specs/in-progress/028-lock-commit-path.md` — Desired Behavior 7; Failure Modes (two lock requests in one instance, lock request while a pull/merge runs, ordinary write queued when a lock is taken); AC9, AC15.
- `prompts/1-spec-028-lock-fixes.md` — the per-attempt repository-mutex acquire/release in `TakeLock`/`ReleaseLock`, the contended acquire `lockWithContextContended`, the mutex-free `ReadLock`, and the lock-path fixes this prompt builds on.
- `prompts/completed/117-spec-028-lock-config-and-endpoints.md` — `TakeLock`, `ReleaseLock`, `lockWithContext`, `runPushOnce`, coalesce config.
- `pkg/git/git.go` — `git` struct (`mu sync.Mutex`), `lockWithContext` (the `TryLock` spin loop), `beginBackgroundFlush`, `flushPendingLocked`, `FlushPending`, `FlushPendingIfDue`, `WriteFile`, `Pull`, and every `defer g.mu.Unlock()` call site.
- `pkg/git/claim_mirror.go` — `updateClaimMirrorRef` / `removeClaimMirrorRef` use `g.lockWithContext` + `g.mu.Unlock`.
- `pkg/git/export_test.go` — test-only export precedent.
- `pkg/git/coalesce_test.go`, `pkg/git/coalesce_durability_test.go` — coalesce test fixtures and style.

Coding guides (in-container paths):

- `/home/node/.claude/plugins/marketplaces/coding/docs/go-concurrency-patterns.md`
- `/home/node/.claude/plugins/marketplaces/coding/docs/go-error-wrapping-guide.md`
- `/home/node/.claude/plugins/marketplaces/coding/docs/go-testing-guide.md`
</context>

<requirements>

## 1. Priority-aware repository mutex (`pkg/git/repomutex.go`)

1.1 Replace `mu sync.Mutex` on the `git` struct with a `repoMutex` value (`mu repoMutex`) implementing:

```go
// Lock acquires the repository mutex as an ordinary waiter, honouring ctx.
func (m *repoMutex) Lock(ctx context.Context) error

// LockPriority acquires the repository mutex as a priority waiter. When the
// mutex is released, a priority waiter is served before any ordinary waiter,
// even one that queued earlier.
func (m *repoMutex) LockPriority(ctx context.Context) error

// LockPriorityWithContended acquires the repository mutex as a priority waiter
// and reports whether it had to wait.
func (m *repoMutex) LockPriorityWithContended(ctx context.Context) (contended bool, err error)

// Unlock releases the repository mutex and hands it to the first priority
// waiter if any, otherwise the first ordinary waiter in FIFO order.
func (m *repoMutex) Unlock()
```

Behaviour:

- A waiter registers itself in an ordered waiter list; a priority waiter is served before any ordinary waiter on release (FIFO within the same priority).
- `Lock` / `LockPriority` return `ctx.Err()` when `ctx` ends while waiting and remove the waiter so a cancelled waiter is never granted the mutex later. If `Unlock` has already handed the mutex to this waiter when its `ctx` ends (the cancel-vs-handoff race), the woken waiter must pass the grant on to the next waiter (or release the mutex) before returning `ctx.Err()` — it must never return while still holding the grant, which would wedge every later `Lock`.
- The handoff is direct (the mutex stays held across the handoff), so no third goroutine can steal it between `Unlock` and the woken waiter.
- `Unlock` on an unheld mutex panics (same misuse semantics as `sync.Mutex`), and the mutex's zero value is ready to use (the `git` struct is built as `&git{repoPath: ...}` in tests).
- Use only the standard library (`sync`, `context`, `time`); no new dependency and no raw `go func()` in production code.

1.2 Update `pkg/git/git.go`:

- `lockWithContext(ctx)` becomes `return g.mu.Lock(ctx)` (ordinary waiter).
- Add `lockPriorityWithContextContended(ctx)` returning `g.mu.LockPriorityWithContended(ctx)`.
- Delete `lockWithContextContended` from `pkg/git/locks.go` once 1.3 has moved its call sites to the priority lane (the contended `lock re-check after merge` log from `1-spec-028-lock-fixes.md` stays per contended acquisition in the attempt loops). With no caller left, the repo's `unused` linter (enabled in `.golangci.yml`, run by `make precommit`) rejects the dead unexported method.
- All existing `g.mu.Unlock()` call sites keep working unchanged (`repoMutex.Unlock()` has the same name); remove the `TryLock` spin loop from `lockWithContext`.
- Grep `pkg/git` for any remaining `g.mu.TryLock` or `g.mu.Lock()` call sites and update or delete them — `repoMutex` has no `TryLock`, so leaving one breaks `go build`; `pkg/git/claim_mirror_internal_test.go`'s `g.mu.Lock()` calls are covered by the next bullet.
- Update the internal test `pkg/git/claim_mirror_internal_test.go`, which calls `g.mu.Lock()` with no arguments (lines ~70, ~108, ~176): pass a context and check the returned error, e.g. `if err := g.mu.Lock(context.Background()); err != nil { t.Fatalf("lock repo: %v", err) }` (at line ~176 the test's `ctx` is created after the lock, so use `context.Background()` or move the `ctx` line up). `repoMutex.Lock` returns `error`, and the repo's `errcheck` linter (`make precommit`) rejects an ignored error; otherwise `make precommit` fails to compile or lint the package's internal tests. The same applies to the `HoldRepoLockForTest` helper in requirement 2.1: check the error (panic or fail) instead of discarding it.
- Add a short comment on `repoMutex` explaining the lock lane: the lock path's commit/push must not wait behind a queued ordinary-write flush.

1.3 In `pkg/git/locks.go`, replace the per-attempt `g.lockWithContextContended(ctx)` call sites that `prompts/1-spec-028-lock-fixes.md` added inside `TakeLock`'s and `ReleaseLock`'s attempt loops (`takeLockAttempts` / `releaseLockAttempts`) with `g.lockPriorityWithContextContended(ctx)`. Keep each acquisition inside the attempt loop: the mutex is held for one attempt only and released before `sleepPushBackoff`, so the backoff window never blocks ordinary writes (Desired Behavior 7). Do not wrap the attempt loop in a single acquisition. `ReadLock` takes no repository mutex at all — after `prompts/1-spec-028-lock-fixes.md` it fetches into its own ref (`refs/git-rest/lock-read`) and reads at that commit — so the lane rule does not apply to it and a held mutex never delays it. Everything else about the lock path is unchanged: it does not read or write `g.pending`, does not call `FlushPendingIfDue`, and does not batch its commit with any pending write.

1.4 `WriteFile`, `WriteFileIfAbsent`, `DeleteFile`, `ReadFile`, `ListFiles`, `Status`, `FlushPending`, `FlushPendingIfDue`, `RecoverPendingWrites`, `Pull`, `beginBackgroundFlush`, `Clone`, `Init`, `updateClaimMirrorRef` and `removeClaimMirrorRef` keep the ordinary `lockWithContext` path and their existing behaviour.

## 2. Test seam (`pkg/git/export_test.go`)

2.1 Add a test-only helper that holds the repository mutex and returns a release function:

```go
// HoldRepoLockForTest acquires the repository mutex as an ordinary waiter and
// returns a function that releases it. Test builds only.
func HoldRepoLockForTest(g Git) func()
```

Use it to queue ordinary waiters deterministically in tests. Add `func RepoMutexWaitersForTest(g Git) (ordinary, priority int)` returning the current waiter counts; use it to wait until `FlushPending` is queued before starting `TakeLock`.

## 3. Tests

Plain top-level `testing` tests in `pkg/git/lock_priority_test.go` (package `git_test`), named `TestLockPriority...` so `go test ./pkg/git -run 'TestLock'` selects them; a Ginkgo spec in `locks_priority_http_test.go` (package `main_test`, `Describe("Lock priority", ...)`) for the HTTP/coalesce path.

3.1 `TestLockPriorityNotBatchedWithOrdinaryWrite` (AC9 first half, AC15 overlap): build a client with `WithLockEnabled(true)` and `WithCoalesce(git.CoalesceConfig{Enabled: true, Delay: 10 * time.Minute, MaxDelay: 10 * time.Minute})` (build a local fixture in `lock_priority_test.go` following `newCoalesceFixtureWithMetricsAndOptions` in `coalesce_test.go`, seeding task files with a `---` frontmatter block under `tasks/`; do not change the shared fixture the existing coalesce tests rely on — `TakeLock` returns `ErrMissingFrontmatter`, 422 at the HTTP layer, on a file without frontmatter); `WriteFile` an ordinary task file (staged in the pending set, not committed); `TakeLock` a lock on another task file; assert the remote head is the lock commit and the remote does not yet contain the ordinary change; assert the pending count is still 1 (the lock did not flush or absorb the pending write; read it via the fixture's `FakeMetrics.SetWritePending` calls); then `FlushPending`; assert the remote now carries both the lock fields and the ordinary change. Assert ordering by ancestry, not by `git log` order: the ordinary flush commits on the pre-lock local head and `pushWithRetry` merges the remote, so the ordinary commit is the first parent of a merge commit and `git log` prints it before the lock commit. Assert the lock commit is an ancestor of the final remote head, that the lock commit touches only the locked task file (no ordinary change), and that the flush commit touches only the ordinary task file — no non-merge commit carries both a `lock_` change and the ordinary change.

3.2 `TestLockPriorityServedBeforeQueuedOrdinaryFlush` (AC9 second half): stage an ordinary write (coalesce enabled, long delay), then hold the repository mutex with `HoldRepoLockForTest`; start a goroutine calling `FlushPending` (ordinary waiter — it queues first), wait (bounded poll with a short deadline, or a notification channel exposed by the test seam) until `FlushPending` is registered as a waiter via `RepoMutexWaitersForTest` (requirement 2.1; no fixed sleep), start a goroutine calling `TakeLock` on a different task file (priority waiter), wait until `RepoMutexWaitersForTest` reports `priority == 1`, then release the mutex. Assert both complete successfully and assert priority was actually exercised — these assertions must fail if `TakeLock` still acquires the ordinary lane: the lock commit's parent is the pre-lock head (it did not build on the flush commit), the waiting ordinary write's commit is not an ancestor of the lock commit, and both the lock commit and the ordinary write's commit are reachable from the final remote head (the ordinary change is present on the remote). Do not assert the merge commit's parent order or `git log` order — a correct implementation may produce either. Assert the lock take did not wait for the coalesce window (it completed while the 10-minute delay had not elapsed). Prove the test discriminates: temporarily route `TakeLock` back through `g.lockWithContext` (the plain FIFO variant), run `TestLockPriorityServedBeforeQueuedOrdinaryFlush` and observe it fail; restore the priority lane and observe it pass. Record both runs in a comment above the test.

3.3 `TestLockPriorityLockWaitsForRepositoryMutexThenRechecks`: hold the mutex with `HoldRepoLockForTest`, push a competing lock to the remote from a second clone, start `TakeLock` (blocked on the mutex), release the mutex, and assert the take re-fetches and returns `*LockHeldError` with no lost update and no lock commit from the losing attempt. Also a slow `Pull` that merges a conflicting lock field (`installClaimPreReceiveHook(t, bare, 2)` from `claim_refs_test.go` can slow it; make `Pull` push by leaving the local branch one commit ahead while the remote carries a competing lock commit — diverged, so `pullMergeAndPush` pushes into the slow hook; state the expected take outcome — `*LockHeldError` when the merged lock is live and collides) covers the merge path: the lock take re-fetches and re-checks against the new head (the lock commit's parent is the fetched head; the ordinary merge never combines two lock states). This covers the failure-mode row "Lock request while a pull/merge runs".

3.4 `TestLockPriorityTwoTakesInOneInstanceSerialize`: two concurrent `TakeLock` calls with distinct `lock_id`s on the same task file in one client; both serialize on the repository mutex; exactly one returns a `LockResult` and the other returns `*LockHeldError`; the remote carries the winner's lock fields and no commit from the loser.

3.5 HTTP/coalesce spec in `locks_priority_http_test.go`: router built with a client configured with `WithLockEnabled(true)` and coalesce enabled with a long delay; `POST /api/v1/files/<ordinary task>` (staged, not flushed), then `POST /api/v1/locks/<locked task>`; assert the lock commit is on the remote while the ordinary write is still pending (the 10-minute flush window has not elapsed) and the ordinary write is not in the remote yet.

3.6 Direct `repoMutex` unit tests in `pkg/git/repomutex_internal_test.go` (package `git`), named `TestLockPriority...` so the `-race` verification line covers them: a cancelled `Lock`/`LockPriority` waiter returns `ctx.Err()` and is never granted the mutex when it is later released; a waiter whose `ctx` is cancelled at the same instant `Unlock` hands it the mutex releases the grant to the next waiter and the next waiter is still served (no deadlock — cancel the waiter's context immediately after `Unlock` returns, before the waiter is scheduled, so it observes the grant and its cancelled context together; observe the handoff via `RepoMutexWaitersForTest`); a priority waiter is served before an ordinary waiter that queued earlier; two priority waiters are served FIFO; `Unlock` on an unheld mutex panics; the zero value is usable; `LockPriorityWithContended` returns `contended == false` when the mutex is free and `contended == true` when it has to wait (hold the mutex with `HoldRepoLockForTest`, start the waiter, release).

3.7 Existing coalesce, flush and pull tests must pass unchanged.

</requirements>

<constraints>
- A lock commit is its own commit and is never batched into the coalesced pending-write flush.
- A lock request does not wait for the coalesce window.
- When a lock request and an ordinary-write flush are both waiting for the repository mutex, the lock request is served first.
- Existing `/api/v1/files/*` and `/api/v1/refs/*` behaviour is unchanged; ordinary writes, pulls, flushes and claim-mirror updates keep their serialization.
- No raw `go func()` in production code — use `github.com/bborbe/run` / errgroup where a goroutine is needed (the `repoMutex` implementation needs none).
- Errors wrapped with `github.com/bborbe/errors`; logging with `log/slog`; timestamps from the injected `libtime` getter.
- No new runtime dependency.
- Do NOT commit — dark-factory handles git.
- Existing tests must still pass; `make precommit` exits 0.
</constraints>

<verification>
Run from the repository root inside the container:

```
GOFLAGS=-buildvcs=false go build ./...
GOFLAGS=-buildvcs=false go test ./pkg/git -count=1 -run 'TestLockPriority'
GOFLAGS=-buildvcs=false go test ./pkg/git -race -count=1 -run 'TestLockPriority'
GOFLAGS=-buildvcs=false go test ./pkg/git -count=1 -run 'TestLock'
GOFLAGS=-buildvcs=false go test ./pkg/git -count=1 -ginkgo.focus 'Lock'
GOFLAGS=-buildvcs=false go test . -count=1 -ginkgo.focus 'Lock'
make precommit
```

All must exit 0. Then every line must print `ok`:

```
grep -rq 'type repoMutex struct' pkg/git && echo ok
grep -rq 'func (m \*repoMutex) LockPriority' pkg/git && echo ok
grep -rq 'func (g \*git) lockPriorityWithContextContended' pkg/git && echo ok
grep -rq 'lockPriorityWithContext' pkg/git/locks.go && echo ok
grep -rq 'HoldRepoLockForTest' pkg/git/export_test.go && echo ok
grep -rq 'TestLockPriorityServedBeforeQueuedOrdinaryFlush' pkg/git && echo ok
```
</verification>
