---
status: completed
spec: [030-periodic-incremental-repack]
summary: Added the periodic incremental repack runner (NewRepack) in pkg/gc/repack.go with Ginkgo tests in pkg/gc/repack_test.go and a CHANGELOG Unreleased entry, leaving gc.go and gc_test.go unchanged.
execution_id: ac04204a-6e54-5d55-99d3-8b730ea26996-exec-128-spec-030-gc-repack-runner
dark-factory-version: dev
created: "2026-12-28T11:08:42Z"
queued: "2026-12-28T11:48:49Z"
started: "2026-12-28T11:52:41Z"
completed: "2026-12-28T11:59:40Z"
branch: dark-factory/periodic-incremental-repack
task: ac04204a-6e54-5d55-99d3-8b730ea26996
---

# Add the periodic repack runner to the gc package

<summary>
- git-rest gains a periodic incremental repack loop that runs one repack per interval, anchored on the last repack attempt recorded in the repository rather than on process start.
- A zero or negative interval disables the loop: it logs that the scheduled repack is disabled, waits for shutdown, and runs no repack.
- After a restart the loop waits only the remaining part of the interval, runs at once when the last attempt is overdue, and waits a full interval when the recorded time is unreadable or in the future.
- A failed repack is logged and the loop keeps running; the next attempt lands one interval later.
- The loop emits the startup, started, finished, failed, and unreadable-marker log lines specified for the feature.
- The existing garbage-collection loop, its logs, and its tests are left completely unchanged.
- New unit tests cover the schedule with a fake git client and a pinned fake clock.
</summary>

<objective>
Implement the repack runner in `pkg/gc` as a new file that mirrors the gc runner's anchoring and loop semantics, with `NewRepack` and the full set of log lines, plus Ginkgo tests using the Counterfeiter `FakeGit` and a pinned `libtime` clock (AC1, AC2, and the gc-unchanged part of AC7).
</objective>

<context>
Read `docs/dod.md` for the project Definition of Done, then read these before changing anything.

- `specs/in-progress/030-periodic-incremental-repack.md` — Summary, Goal, Non-goals, Assumptions, AC1, AC2, AC7, Desired Behavior 1–2 and 6, Constraints, Failure Modes, Suggested Decomposition.
- `pkg/gc/gc.go` — the `Runner` interface and the existing gc runner (`New`, `runner`, `Run`, `firstDelay`, `runOnce`). The repack runner mirrors this file's structure and anchoring; **do not edit `gc.go`** (AC7 requires its diff to be empty).
- `pkg/gc/gc_test.go` — the existing gc runner tests (`fakeGit`, `clock`, `run` helper, the `LastGarbageCollectReturns` cases, and the `It` names that contain the word `gc` for `-ginkgo.focus 'gc'`).
- `pkg/gc/gc_suite_test.go` — Ginkgo suite setup; the package already runs Ginkgo v2 / Gomega.
- `mocks/gc_runner.go` — generated `FakeGCRunner`; `mocks/git.go` is the regenerated `FakeGit` from prompt 1 (it has `Repack`, `LastRepack`, and their `CallCount`/`Returns`/`ReturnsOnCall`/`Stub` helpers).
- `pkg/git/git.go` — `Repack(ctx context.Context) error` and `LastRepack(ctx context.Context) (time.Time, error)` (added by prompt 1).
- `pkg/git/git_test.go` — `captureSlogLogs` pattern (in `pkg/git`; recreate a small local helper in `pkg/gc/repack_test.go`).

Coding guides (in-container paths):

- `/home/node/.claude/plugins/marketplaces/coding/docs/go-concurrency-patterns.md`
- `/home/node/.claude/plugins/marketplaces/coding/docs/go-testing-guide.md`
- `/home/node/.claude/plugins/marketplaces/coding/docs/go-doc-best-practices.md`
- `/home/node/.claude/plugins/marketplaces/coding/docs/go-precommit.md`
</context>

<requirements>

## 1. Create `pkg/gc/repack.go`

1.1 Create a new file `pkg/gc/repack.go` with the standard project license header:

```go
// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.
```

1.2 Implement the runner, reusing the existing `Runner` interface from `pkg/gc/gc.go` (do NOT redeclare it, and do NOT edit `gc.go`):

```go
package gc

import (
	"context"
	"log/slog"
	"time"

	libtime "github.com/bborbe/time"

	"github.com/bborbe/git-rest/pkg/git"
)

// NewRepack returns a Runner that calls g.Repack once per interval.
// An interval of zero or less disables it: Run then only waits for ctx.
func NewRepack(
	g git.Git,
	interval libtime.Duration,
	currentDateTimeGetter libtime.CurrentDateTimeGetter,
) Runner {
	return &repackRunner{
		git:                   g,
		interval:              interval,
		currentDateTimeGetter: currentDateTimeGetter,
	}
}

type repackRunner struct {
	git                   git.Git
	interval              libtime.Duration
	currentDateTimeGetter libtime.CurrentDateTimeGetter
}

// Run starts the periodic incremental repack loop. It returns when ctx is cancelled.
//
// The schedule is anchored on the last repack attempt, which the repository
// records, and not on process start: a process restarted more often than the
// interval would otherwise never reach its first tick and never repack.
func (r *repackRunner) Run(ctx context.Context) error {
	if r.interval <= 0 {
		slog.InfoContext(ctx, "git-rest: scheduled repack disabled")
		<-ctx.Done()
		return ctx.Err()
	}
	delay := r.firstDelay(ctx)
	slog.InfoContext(ctx, "git-rest: scheduled repack enabled",
		"interval", r.interval.String(),
		"first_run_in", delay.String(),
	)
	timer := time.NewTimer(delay)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
			r.runOnce(ctx)
			timer.Reset(time.Duration(r.interval))
		}
	}
}

// firstDelay returns how long to wait before the first repack: the part of the
// interval not yet elapsed since the last attempt, and zero when it is overdue.
// A last-run time that cannot be read costs one full interval, never an
// immediate repack.
func (r *repackRunner) firstDelay(ctx context.Context) time.Duration {
	interval := time.Duration(r.interval)
	last, err := r.git.LastRepack(ctx)
	if err != nil {
		slog.WarnContext(
			ctx,
			"git-rest: last repack time unreadable, waiting one interval",
			"error",
			err,
		)
		return interval
	}
	elapsed := time.Time(r.currentDateTimeGetter.Now()).Sub(last)
	if elapsed >= interval {
		return 0
	}
	if elapsed < 0 {
		return interval
	}
	return interval - elapsed
}

// runOnce executes one repack. A failure is logged and never ends the loop.
func (r *repackRunner) runOnce(ctx context.Context) {
	slog.InfoContext(ctx, "git-rest: scheduled repack started")
	if err := r.git.Repack(ctx); err != nil {
		slog.WarnContext(ctx, "git-rest: scheduled repack failed", "error", err)
		return
	}
	slog.InfoContext(ctx, "git-rest: scheduled repack finished")
}
```

1.3 The log messages are exact and must match AC1: `git-rest: scheduled repack disabled`, `git-rest: scheduled repack enabled` (with attributes `interval` and `first_run_in`), `git-rest: scheduled repack started`, `git-rest: scheduled repack finished`, `git-rest: scheduled repack failed` (with `error`), and `git-rest: last repack time unreadable, waiting one interval` (with `error`).

1.4 `Run` must never call `Repack` when the interval is zero or negative, and must return the context error when `ctx` is already cancelled.

## 2. Tests (`pkg/gc/repack_test.go`, package `gc_test`)

Create a new file `pkg/gc/repack_test.go` with the standard project license header. Use Ginkgo v2 / Gomega with `gitmocks.FakeGit` from `github.com/bborbe/git-rest/mocks`. Name the top-level container `Describe("RepackRunner", ...)` so `go test ./pkg/gc -ginkgo.focus 'Repack'` selects the new specs. Do NOT modify `pkg/gc/gc_test.go`.

2.1 Use a pinned fake clock and fake git in `BeforeEach`:

```go
var (
	fakeGit *gitmocks.FakeGit
	clock   libtime.CurrentDateTime
	now     time.Time
)

BeforeEach(func() {
	fakeGit = &gitmocks.FakeGit{}
	clock = libtime.NewCurrentDateTime()
	now = time.Now().Truncate(time.Second)
	clock.SetNow(libtime.DateTime(now))
	// Default: the last repack just happened, so the first run is one interval away.
	fakeGit.LastRepackReturns(now, nil)
})
```

Use `libtime.NewCurrentDateTime()` (which implements `CurrentDateTimeSetter`) and `clock.SetNow(libtime.DateTime(now))` to pin the clock. Run helper:

```go
run := func(interval, lifetime time.Duration) error {
	r := gc.NewRepack(fakeGit, libtime.Duration(interval), clock)
	ctx, cancel := context.WithTimeout(context.Background(), lifetime)
	defer cancel()
	return r.Run(ctx)
}
```

2.2 Add the schedule specs (AC2):

- **One repack per interval**: use a 10 ms interval, a context with a 5 s safety timeout, and a `RepackStub` that calls `cancel()` when `fakeGit.RepackCallCount() == 3` and returns nil; assert `Run` returns `context.Canceled` and `fakeGit.RepackCallCount() == 3`. (The stub runs after the mock records the call, so the third call sees count 3 and cancels; the loop then returns on `ctx.Done()` without a fourth call.)
- **Waits a full interval when the last repack just happened**: `run(time.Hour, 300*time.Millisecond)` returns `context.DeadlineExceeded` and `fakeGit.RepackCallCount() == 0`.
- **Runs at once when the last repack is older than the interval**: `fakeGit.LastRepackReturns(now.Add(-2*time.Hour), nil)`, `run(time.Hour, 300*time.Millisecond)` returns `context.DeadlineExceeded` and `fakeGit.RepackCallCount() == 1`.
- **Waits only the remainder of the interval after a restart**: `fakeGit.LastRepackReturns(now.Add(-time.Hour+50*time.Millisecond), nil)`, `run(time.Hour, time.Second)` returns `context.DeadlineExceeded` and `fakeGit.RepackCallCount() == 1`.
- **Waits a full interval when the last repack time cannot be read**: `fakeGit.LastRepackReturns(time.Time{}, errors.New("stat failed"))`, `run(time.Hour, 300*time.Millisecond)` returns `context.DeadlineExceeded` and `fakeGit.RepackCallCount() == 0`.
- **Waits a full interval when the marker time is in the future (clock skew)**: `fakeGit.LastRepackReturns(now.Add(time.Hour), nil)`, `run(time.Hour, 300*time.Millisecond)` returns `context.DeadlineExceeded` and `fakeGit.RepackCallCount() == 0`.
- **Keeps running after a repack fails**: `fakeGit.RepackReturnsOnCall(0, errors.New("repack failed"))`, `run(10*time.Millisecond, time.Second)` returns `context.DeadlineExceeded` and `fakeGit.RepackCallCount()` is `>= 2`.
- **Never runs a repack when the interval is zero**: `fakeGit.LastRepackReturns(now.Add(-2*time.Hour), nil)`, `run(0, 300*time.Millisecond)` returns `context.DeadlineExceeded` and `fakeGit.RepackCallCount() == 0`.
- **Never runs a repack when the interval is negative**: `run(-time.Second, 300*time.Millisecond)` returns `context.DeadlineExceeded` and `fakeGit.RepackCallCount() == 0`.
- **Returns the context error when already cancelled**: construct `gc.NewRepack(fakeGit, libtime.Duration(10*time.Millisecond), clock)`, use a cancelled context, assert `Run(ctx) == context.Canceled` and `fakeGit.RepackCallCount() == 0`.

2.3 Add log-line specs (AC1). Add a local helper in `pkg/gc/repack_test.go`:

```go
func captureSlogLogs() (*bytes.Buffer, func()) {
	buf := &bytes.Buffer{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelInfo})))
	return buf, func() { slog.SetDefault(prev) }
}
```

Each test calls `logs, restore := captureSlogLogs(); defer restore()` and asserts on `logs.String()`:

- **Disabled**: interval 0 with a 300 ms lifetime logs `git-rest: scheduled repack disabled` and runs no repack.
- **Enabled**: interval 10 ms with `LastRepackReturns(now, nil)` and a short lifetime logs `git-rest: scheduled repack enabled`, `interval=10ms`, and `first_run_in=10ms`.
- **Started then finished**: with `RepackStub` cancelling on the first call, the logs contain `git-rest: scheduled repack started` and `git-rest: scheduled repack finished`, and the started line appears before the finished line.
- **Failed**: with `RepackStub` returning `errors.New("repack failed")` and cancelling, the logs contain `git-rest: scheduled repack failed`.
- **Unreadable marker**: with `LastRepackReturns(time.Time{}, errors.New("stat failed"))` and a 300 ms lifetime, the logs contain `last repack time unreadable, waiting one interval`.

2.4 Do not modify `pkg/gc/gc.go` or `pkg/gc/gc_test.go`. The existing gc specs must keep running under `go test ./pkg/gc -ginkgo.focus 'gc'` with a spec count > 0.

</requirements>

<constraints>
- No change to the gc loop, the gc marker, or the gc metrics; `pkg/gc/gc.go` and `pkg/gc/gc_test.go` must remain unmodified (`git diff --exit-code HEAD -- pkg/gc/gc.go`).
- The repack runner mirrors the gc runner's anchoring: the delay before the first repack is the part of the interval not yet elapsed since the marker's modification time (zero when overdue); an unreadable marker costs one full interval; a marker in the future costs one full interval; a marker that does not exist is created with the current time by `LastRepack` (first repack one full interval away); after each run the next tick is scheduled one interval after the previous tick; a failed repack is logged and never ends the loop.
- Interval zero or negative disables the loop: log `git-rest: scheduled repack disabled`, wait for the context to end, return its error, and run no `git repack`.
- Errors are wrapped with `github.com/bborbe/errors`; logging uses `log/slog`; timestamps come from the injected `libtime` getter, not `time.Now()` (the test uses a pinned `libtime` clock).
- Interface → Constructor → Struct → Method; `NewRepack` returns the existing `Runner` interface.
- New unit tests use Ginkgo v2 / Gomega with Counterfeiter mocks (`docs/dod.md`); do not hand-edit mocks.
- No new runtime dependency.
- Default behaviour is unchanged: an unset/zero interval disables the loop.
- Do NOT commit — dark-factory handles git.
- Existing tests must still pass.
- There is no repo-root `CLAUDE.md` in this worktree (`.gitignore` lists `/CLAUDE.md`); the project conventions are restated in these constraints.
</constraints>

<verification>
Run from the repository root inside the container:

```
go test ./pkg/gc -ginkgo.focus 'Repack' -count=1
go test ./pkg/gc -ginkgo.focus 'gc' -count=1
make precommit
```

All must exit 0. The first command must run the new repack specs; the second must run the existing gc specs (ginkgo summary spec count > 0).

Also confirm the gc loop file is untouched:

```
git diff --exit-code HEAD -- pkg/gc/gc.go
```

And confirm the new files exist:

```
test -f pkg/gc/repack.go && test -f pkg/gc/repack_test.go && echo ok
```
</verification>
