---
status: completed
spec: [032-gc-repack-serialize-shallow]
summary: Added a dedicated context-aware maintenance mutex serializing GarbageCollect and Repack, with tests proving non-overlapping work and cancelled waiters, plus a CHANGELOG entry.
execution_id: cc971787-263f-5275-892b-65d06dfca4bd-exec-134-spec-032-maintenance-lock
dark-factory-version: dev
created: "2026-12-30T14:20:00Z"
queued: "2026-12-30T14:31:59Z"
started: "2026-12-30T14:32:01Z"
completed: "2026-12-30T14:51:31Z"
branch: dark-factory/gc-repack-serialize-shallow
task: cc971787-263f-5275-892b-65d06dfca4bd
---

# Serialize the daily gc and the repack loop on a dedicated maintenance lock

<summary>
- The daily garbage collection and the scheduled repack loop can no longer run at the same time on the same repository.
- While one of them is running the other waits, and it gives up with the context error if the caller cancels before the lock is free.
- The wait is bounded by the caller's context and never runs the git command when the context has ended.
- The repack keeps the lock across both its pack step and its prune step, so nothing can slip between them.
- Ordinary file reads and writes keep running while either maintenance operation runs.
- Neither maintenance operation takes the operation mutex that serializes reads and writes.
- A cancelled waiter leaves no trace in the repository: no marker stamped, no git process started.
- The schedule, the marker files, the log lines and the metric series are unchanged.
- Tests prove that a concurrent gc and repack never overlap and that a cancelled waiter returns the context error without running git.
</summary>

<objective>
Implement the first half of spec `032-gc-repack-serialize-shallow` (Desired Behavior 1, 3, 4; AC1): give `GarbageCollect` and `Repack` a dedicated maintenance mutex in the git client so they never run concurrently, with a context-aware wait and release on return, without taking the operation mutex `g.mu`, and cover it with tests.
</objective>

<context>
Read `docs/dod.md` for the project Definition of Done, then read these before changing anything.

- `specs/in-progress/032-gc-repack-serialize-shallow.md` — Summary, Problem, Goal, Constraints, Non-goals, Assumptions, Desired Behavior 1, 3, 4, Failure Modes, AC1, Verification.
- `pkg/git/git.go` — the `Git` interface (`GarbageCollect`, `LastGarbageCollect`, `Repack`, `LastRepack`), the `git` struct (fields `mu repoMutex`, `lockPushGate repoMutex`, `pruneExpire`, `lockBackoff`), `runCmd`, and the whole block from `GarbageCollect` through `LastRepack` (`gcMarkerName`, `gcMarkerPath`, `stampGarbageCollect`, `LastGarbageCollect`, `pruneExpire`, `pruneExpireOrDefault`, `pruneExpireArg`, `Repack`, `prune`, `repackMarkerName`, `repackMarkerPath`, `stampRepack`, `LastRepack`).
- `pkg/git/repomutex.go` — `repoMutex`, its `Lock(ctx context.Context) error` (context-aware, returns `ctx.Err()` when the context ends while waiting) and `Unlock()`. Reuse this type; do not write a second mutex implementation.
- `pkg/git/export_test.go` — test-only exports; `HoldRepoLockForTest(g Git) func()` is the pattern to mirror for the new maintenance lock.
- `pkg/git/git_test.go` — the `Describe("Git maintenance control", ...)` block with `runGit`, `noopMetrics`, `captureSlogLogs`, and the existing `GarbageCollect` / `LastGarbageCollect` specs.
- `pkg/git/locks_test.go` — `libtime.CurrentDateTimeGetterFunc(func() libtime.DateTime { ... })` shows how a test clock is built.

Coding guides (in-container paths):

- `/home/node/.claude/plugins/marketplaces/coding/docs/go-error-wrapping-guide.md`
- `/home/node/.claude/plugins/marketplaces/coding/docs/go-testing-guide.md`
- `/home/node/.claude/plugins/marketplaces/coding/docs/go-concurrency-patterns.md`
- `/home/node/.claude/plugins/marketplaces/coding/docs/go-precommit.md`
</context>

<requirements>

## 1. Add the maintenance mutex to the git client (`pkg/git/git.go`)

1.1 Add a `maintenanceMu repoMutex` field to the `git` struct in `pkg/git/git.go`, immediately after the existing `mu repoMutex` field:

```go
	// maintenanceMu serializes GarbageCollect and Repack so they never run
	// concurrently on the same repository: on a shallow repository both
	// `git repack` and `git prune` rewrite .git/shallow, and a concurrent
	// rewrite makes the other process die with "fatal: shallow file has
	// changed since we read it". It is separate from mu: file reads and
	// writes continue while a gc or a repack holds it.
	maintenanceMu repoMutex
```

1.2 Add a small helper method next to `lockWithContext` (which stays unchanged):

```go
// lockMaintenance acquires the maintenance mutex, honouring ctx, so a gc and a
// repack never run concurrently. It does not take the operation mutex g.mu.
func (g *git) lockMaintenance(ctx context.Context) error {
	if err := g.maintenanceMu.Lock(ctx); err != nil {
		return errors.Wrap(ctx, err, "maintenance lock")
	}
	return nil
}
```

1.3 Update `GarbageCollect` so it acquires the maintenance lock **before** stamping the gc marker and releases it when it returns. Every injected-clock read and the `git gc` command therefore happen while the lock is held:

```go
func (g *git) GarbageCollect(ctx context.Context) error {
	if err := g.lockMaintenance(ctx); err != nil {
		return err
	}
	defer g.maintenanceMu.Unlock()
	if err := g.stampGarbageCollect(ctx); err != nil {
		return errors.Wrap(ctx, err, "record gc start time")
	}
	start := g.currentDateTimeGetter.Now()
	err := g.runCmd(ctx, g.repoPath, "gc")
	g.metrics.ObserveGitOperation("gc", time.Since(time.Time(start)).Seconds())
	if err != nil {
		g.metrics.IncGitOperationError("gc")
		return errors.Wrap(ctx, err, "git gc")
	}
	return nil
}
```

1.4 Update `Repack` the same way: acquire the maintenance lock before stamping the repack marker, hold it across both `git repack -d` and the `g.prune(ctx)` step, and release it when `Repack` returns:

```go
func (g *git) Repack(ctx context.Context) error {
	if err := g.lockMaintenance(ctx); err != nil {
		return err
	}
	defer g.maintenanceMu.Unlock()
	if err := g.stampRepack(ctx); err != nil {
		return errors.Wrap(ctx, err, "record repack start time")
	}
	start := g.currentDateTimeGetter.Now()
	err := g.runCmd(ctx, g.repoPath, "repack", "-d")
	g.metrics.ObserveGitOperation("repack", time.Since(time.Time(start)).Seconds())
	if err != nil {
		g.metrics.IncGitOperationError("repack")
		return errors.Wrap(ctx, err, "git repack -d")
	}
	g.prune(ctx)
	return nil
}
```

1.5 On a lock-acquisition failure return the wrapped context error immediately: do NOT stamp the marker, do NOT run the git command, and do NOT increment `git_rest_git_operation_errors_total` (no gc or repack ran). The existing error-counter increments for a failed `git gc` / `git repack -d` / `git prune` stay exactly as they are.

1.6 Update the doc comments on the `Git` interface entries and on the `GarbageCollect` / `Repack` methods so they state the serialization: `GarbageCollect` and `Repack` are serialized on the maintenance mutex (one waits for the other, honouring ctx), neither takes the operation mutex `g.mu` so file reads and writes continue while either runs, and `Repack` holds the lock across `git repack -d` and `git prune`. Remove the now-stale sentence in `GarbageCollect`'s comment that says git serialises concurrent gc runs itself through `gc.pid` — the maintenance lock is what serializes them now.

1.7 Do NOT change: the gc marker (`.git/git-rest-gc-last-run`), the repack marker (`.git/git-rest-repack-last-run`), `stampGarbageCollect`, `LastGarbageCollect`, `stampRepack`, `LastRepack`, `prune`, `pruneExpireOrDefault`, `pruneExpireArg`, the metric names or labels, the log lines in `pkg/gc`, or any method signature on `Git`. No `Git` interface change means `mocks/git.go` does not change in this prompt.

1.8 `GarbageCollect` and `Repack` must NOT call `lockWithContext` and must NOT take `g.mu` — the maintenance lock is the only lock they take.

## 2. Test helper (`pkg/git/export_test.go`)

2.1 Add, next to `HoldRepoLockForTest`:

```go
// HoldMaintenanceLockForTest acquires the maintenance mutex and returns a
// function that releases it. Test builds only.
func HoldMaintenanceLockForTest(g Git) func() {
	impl, ok := g.(*git)
	if !ok {
		panic("HoldMaintenanceLockForTest: Git is not a *git")
	}
	if err := impl.maintenanceMu.Lock(context.Background()); err != nil {
		panic("HoldMaintenanceLockForTest: lock maintenance: " + err.Error())
	}
	return impl.maintenanceMu.Unlock
}
```

## 3. Tests (`pkg/git/maintenance_lock_test.go`, package `git_test`)

Create a new file `pkg/git/maintenance_lock_test.go` with the standard project license header:

```go
// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.
```

Use Ginkgo v2 / Gomega (the suite in `pkg/git/git_suite_test.go` already runs it). Reuse `runGit` and `noopMetrics` from `pkg/git/git_test.go`.

### 3.1 Recording instrumentation

AC1 asks for a `git.Git` wrapper that records the start and end timestamp of each `GarbageCollect` and `Repack` call. A wrapper around `git.Git` only sees the call's invocation and return, and a waiting call's interval therefore includes its wait on the maintenance lock — two serialized calls would still show overlapping invocation intervals. To assert that the *work* never overlaps, the test also wires a recording clock and a recording metrics implementation into `git.New`: every `currentDateTimeGetter.Now()` call and every `ObserveGitOperation` call made by `GarbageCollect` / `Repack` happens while the maintenance lock is held (Requirement 1.3 / 1.4), so those events mark the exact locked work interval. Implement these helpers in `pkg/git/maintenance_lock_test.go` (they are reused by prompt 3, so keep them package-level in `git_test`):

```go
type maintenanceEvent struct {
	at   time.Time
	kind string // "clock" or "observe"
	op   string // set for "observe": "gc", "repack", "prune"
}

type eventLog struct {
	mu     sync.Mutex
	events []maintenanceEvent
}

func (l *eventLog) record(kind, op string) {
	l.mu.Lock()
	l.events = append(l.events, maintenanceEvent{at: time.Now(), kind: kind, op: op})
	l.mu.Unlock()
}

func (l *eventLog) snapshot() []maintenanceEvent {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]maintenanceEvent, len(l.events))
	copy(out, l.events)
	return out
}

// recordingClock satisfies libtime.CurrentDateTimeGetter and records every Now
// call into the shared event log.
type recordingClock struct {
	log *eventLog
}

func (c *recordingClock) Now() libtime.DateTime {
	now := time.Now()
	c.log.record("clock", "")
	return libtime.DateTime(now)
}

// recordingMetrics embeds noopMetrics and records every ObserveGitOperation
// call into the shared event log.
type recordingMetrics struct {
	noopMetrics
	log *eventLog
}

func (m *recordingMetrics) ObserveGitOperation(op string, _ float64) {
	m.log.record("observe", op)
}

type recordedCall struct {
	op         string
	invokedAt  time.Time
	returnedAt time.Time
	err        error
}

// recordingGit wraps a git.Git and records the start and end timestamp of every
// GarbageCollect and Repack call, plus its error.
type recordingGit struct {
	git.Git
	mu    sync.Mutex
	calls []recordedCall
}

func (r *recordingGit) GarbageCollect(ctx context.Context) error {
	invokedAt := time.Now()
	err := r.Git.GarbageCollect(ctx)
	r.mu.Lock()
	r.calls = append(r.calls, recordedCall{
		op: "gc", invokedAt: invokedAt, returnedAt: time.Now(), err: err,
	})
	r.mu.Unlock()
	return err
}

func (r *recordingGit) Repack(ctx context.Context) error {
	invokedAt := time.Now()
	err := r.Git.Repack(ctx)
	r.mu.Lock()
	r.calls = append(r.calls, recordedCall{
		op: "repack", invokedAt: invokedAt, returnedAt: time.Now(), err: err,
	})
	r.mu.Unlock()
	return err
}

func (r *recordingGit) snapshotCalls() []recordedCall {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]recordedCall, len(r.calls))
	copy(out, r.calls)
	return out
}
```

Add the work-section extractor and the overlap helper:

```go
type workSection struct {
	op    string // "gc" or "repack"
	start time.Time
	end   time.Time
}

// workSections partitions the event log into locked work sections. Each
// section starts at a clock event and ends at the first observe event whose
// operation is not "repack": Repack's own observe("repack") is followed by the
// prune's clock event while the maintenance lock is still held, so it does not
// end the section. A section that ends with observe("gc") is a gc section; a
// section that ends with observe("prune") or observe("repack") is a repack
// section. If the lock is missing, events from two operations interleave and
// their timestamp spans overlap.
func workSections(events []maintenanceEvent) []workSection {
	var sections []workSection
	var cur *workSection
	var lastObserve string
	for _, e := range events {
		if cur == nil {
			cur = &workSection{start: e.at}
		}
		cur.end = e.at
		if e.kind == "observe" {
			lastObserve = e.op
			if e.op != "repack" {
				cur.op = sectionOp(e.op)
				sections = append(sections, *cur)
				cur = nil
				lastObserve = ""
			}
		}
	}
	if cur != nil {
		cur.op = sectionOp(lastObserve)
		sections = append(sections, *cur)
	}
	return sections
}

func sectionOp(observeOp string) string {
	if observeOp == "gc" {
		return "gc"
	}
	return "repack"
}

func intervalsOverlap(aStart, aEnd, bStart, bEnd time.Time) bool {
	return aStart.Before(bEnd) && bStart.Before(aEnd)
}
```

### 3.2 Concurrent gc and repack test (AC1)

Add `Describe("GarbageCollect maintenance lock", ...)` (the text contains `GarbageCollect`, so `-ginkgo.focus 'GarbageCollect'` selects it). Set up a scratch `git init` repository in `BeforeEach` and commit at least one file using `-c user.name=test -c user.email=test@example.com` so `git gc` has work to do.

Spec 1 — `It("serializes GarbageCollect and Repack with no overlapping work intervals", ...)`:

- build `log := &eventLog{}`; construct the client with `git.New(repoDir, &recordingMetrics{log: log}, &recordingClock{log: log}, "", git.NewMarkerResolver(repoDir))`; wrap it: `g := &recordingGit{Git: base}`.
- start one `g.GarbageCollect(ctx)` and one `g.Repack(ctx)` concurrently (a start barrier channel so both begin together; `sync.WaitGroup`; collect both errors).
- assert both calls return nil.
- assert every `snapshotCalls()` entry has `err == nil`.
- compute `sections := workSections(log.snapshot())`; assert there is at least one section with `op == "gc"` and at least one with `op == "repack"`.
- for every gc section and every repack section assert `!intervalsOverlap(gc.start, gc.end, rp.start, rp.end)`.
- the failure message MUST print both the wrapper's call intervals (per recorded call: op, invokedAt, returnedAt, err) and the work section intervals (per section: op, start, end), so a failing run shows exactly which intervals overlapped. Build one string with `fmt.Sprintf` and pass it as the Gomega failure message, e.g. `Expect(overlap).To(BeFalse(), msg)`.
- use `context.Background()` with a generous timeout (e.g. `context.WithTimeout(ctx, 2*time.Minute)`) so a broken lock cannot hang the suite.

Spec 2 — `It("returns the ctx error without running git when ctx ends while waiting for the maintenance lock", ...)`:

- build a plain `git.New(...)` client on the scratch repo.
- hold the lock: `release := git.HoldMaintenanceLockForTest(g)` (release exactly once via a `sync.Once` wrapper so a failing assertion cannot double-unlock).
- cancelled context: `waitCtx, cancel := context.WithCancel(ctx); cancel()`; call `g.GarbageCollect(waitCtx)`; assert it returns an error with `errors.Is(err, context.Canceled)` (import `"errors"`).
- assert `.git/git-rest-gc-last-run` does NOT exist (`os.Stat` returns `os.IsNotExist`), proving the marker was not stamped and the git command did not run.
- timeout context: `waitCtx2, cancel2 := context.WithTimeout(ctx, 50*time.Millisecond); defer cancel2()`; call `g.Repack(waitCtx2)`; assert `errors.Is(err, context.DeadlineExceeded)`; assert `.git/git-rest-repack-last-run` does NOT exist.
- release the lock, then assert the lock is usable again: call `g.GarbageCollect(ctx)` and assert it succeeds and the gc marker exists.
- also assert the blocked waiter waits rather than failing: start `g.GarbageCollect(ctx)` in a goroutine while the lock is held; use a `select` on its done channel with `time.After(100 * time.Millisecond)` and assert it has NOT completed while the lock is held; then release the lock and assert it completes with nil error.

### 3.3 Keep the existing specs green

The existing `pkg/git` and `pkg/gc` tests must keep passing unchanged (the maintenance lock is a new lock; nothing else changes). If an existing test holds `g.mu` via `HoldRepoLockForTest` and then calls `GarbageCollect` or `Repack`, that still works because neither takes `g.mu`.

</requirements>

<constraints>
- Copied from the spec: the operation mutex `g.mu` is NOT taken by `GarbageCollect` or `Repack` — reads and writes continue while either runs (today's behaviour, must not regress).
- Copied from the spec: the gc and repack runners (`pkg/gc/gc.go`, `pkg/gc/repack.go`) are unchanged: schedule, markers (`.git/git-rest-gc-last-run`, `.git/git-rest-repack-last-run`), log lines and metrics labels stay as they are.
- Copied from the spec: `--repack-interval` default `0`, `--gc-interval` default `24h`, `--prune-expire` default `15m` and the `--prune-expire` validation stay as they are (this prompt does not touch flags).
- Copied from the spec: the metric `git_rest_git_operation_duration_seconds{operation="gc"}` keeps its name and labels; the gc error counter keeps counting a failed gc.
- Copied from the spec: existing `pkg/git` and `pkg/gc` tests keep passing.
- Copied from the spec Non-goals: do NOT unshallow the repository or change `.git/shallow`; do NOT change the repack interval, the prune expiry, the repack marker, or the gc interval/schedule; the lock path, pull/push, or any other git operation keeps running without the maintenance mutex.
- `Repack` holds the maintenance lock across both `git repack -d` and its `git prune`; `GarbageCollect` holds it across `git gc` (and in prompt 2, across its `--no-prune` flag).
- A cancelled waiter returns the wrapped `ctx.Err()` (detectable with `errors.Is`), does not stamp the marker, does not run its git command, and does not increment the git-operation error counter.
- Errors are wrapped with `github.com/bborbe/errors`; logging uses `log/slog`; new code takes timestamps from the injected `libtime` getter.
- No new `Git` interface method and no signature change, so `mocks/git.go` is unchanged in this prompt.
- Do NOT commit — dark-factory handles git.
- There is no repo-root `CLAUDE.md` in this worktree (`.gitignore` lists `/CLAUDE.md`); the project conventions are restated in these constraints.
</constraints>

<verification>
Run from the repository root inside the container:

```
go test ./pkg/git -ginkgo.focus 'GarbageCollect' -count=1
go test ./pkg/git -count=1
go test ./pkg/gc -count=1
make precommit
```

All must exit 0. `make precommit` runs generate, format, test and lint.

Confirm `pkg/gc` is untouched in this prompt:

```
git diff --exit-code HEAD -- pkg/gc/gc.go pkg/gc/repack.go
```

Confirm the maintenance lock exists in the client:

```
grep -q 'maintenanceMu' pkg/git/git.go && echo ok
```
</verification>
