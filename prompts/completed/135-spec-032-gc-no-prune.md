---
status: completed
spec: [032-gc-repack-serialize-shallow]
summary: Added RepackInterval option, git gc --no-prune when the repack loop is enabled, logged gc args, wired the interval from main.go, added tests and CHANGELOG entry.
execution_id: cc971787-263f-5275-892b-65d06dfca4bd-exec-135-spec-032-gc-no-prune
dark-factory-version: dev
created: "2026-12-30T14:25:00Z"
queued: "2026-12-30T14:36:27Z"
started: "2026-12-30T14:51:33Z"
completed: "2026-12-30T15:12:45Z"
branch: dark-factory/gc-repack-serialize-shallow
task: cc971787-263f-5275-892b-65d06dfca4bd
---

# Run `git gc --no-prune` while the repack loop is enabled and wire the repack interval

<summary>
- When the incremental repack loop is enabled, the daily garbage collection now runs with its prune step disabled, so the gc does not repeat the 15-minute prune the repack loop already runs and finishes sooner.
- When the repack loop is disabled (the default), the daily garbage collection runs exactly as before, with its two-week prune.
- The gc logs the exact arguments it runs, so an operator can see from the log whether `--no-prune` was applied.
- The repack interval configured on the command line is passed through to the git client that serves the repository.
- The command-line defaults for the gc interval, repack interval and prune expiry are unchanged.
- Tests assert the rendered gc arguments for both settings, print them, and prove on a real repository that a 20-day-old unreachable object survives the gc with the repack loop enabled and is removed without it.
- The gc and repack runners, the schedule, the markers and the metrics are unchanged.
</summary>

<objective>
Implement the second half of spec `032-gc-repack-serialize-shallow` (Desired Behavior 2 and 5; AC2, AC4): add the `RepackInterval` option to the git client, run `git gc --no-prune` when it is greater than zero (plain `git gc` when it is zero), log the gc arguments, wire `a.RepackInterval` from `main.go`, and cover the argument rendering and the 20-day-old-object behaviour with tests.
</objective>

<context>
Read `docs/dod.md` for the project Definition of Done, then read these before changing anything.

- `specs/in-progress/032-gc-repack-serialize-shallow.md` — Summary, Problem, Goal, Constraints, Non-goals, Assumptions, Desired Behavior 2 and 5, Failure Modes, AC2, AC4, Verification.
- `pkg/git/git.go` — `GitOptions` (e.g. `PruneExpire libtime.Duration`), the `With*` option functions (`WithPruneExpire` is the sibling), `New`, the `git` struct (`pruneExpire libtime.Duration`, `maintenanceMu repoMutex` from prompt 1), and `GarbageCollect` (already holding the maintenance lock from prompt 1). `pruneExpireOrDefault` / `pruneExpireArg` show the existing "zero uses default" option pattern.
- `pkg/git/export_test.go` — where test-only exports live (`PruneExpireArgForTest`, `HoldMaintenanceLockForTest`); add the gc-args export there.
- `pkg/git/maintenance_lock_test.go` — the recording helpers (`eventLog`, `recordingClock`, `recordingMetrics`, `recordingGit`, `workSections`, `intervalsOverlap`) added by prompt 1, and `gitOutput`-style helpers in `pkg/git/git_test.go` (`runGit`, `noopMetrics`, `captureSlogLogs`).
- `pkg/git/git_test.go` — `Describe("Git maintenance control", ...)`, its `Describe("GarbageCollect", ...)` block and its `commitFile` / `looseObjects` / `gitOutput` local helpers.
- `main.go` — the `application` struct (`RepackInterval libtime.Duration` with `arg:"repack-interval"`, default `0`; `GCInterval` default `24h`; `PruneExpire` default `15m`), `validate`, `createGitClient` (the `factory.CreateGitClient` options list ending in `git.WithPruneExpire(a.PruneExpire)`), `createGarbageCollector`, `createRepacker`.
- `main_test.go` — `TestRepackFlags` and `TestPruneExpireFlags` (existing flag tests; do not change them).
- `pkg/factory/factory.go` — `CreateGitClient(..., options ...git.GitOption) git.Git` passes the options straight through to `git.New`.

Coding guides (in-container paths):

- `/home/node/.claude/plugins/marketplaces/coding/docs/go-error-wrapping-guide.md`
- `/home/node/.claude/plugins/marketplaces/coding/docs/go-testing-guide.md`
- `/home/node/.claude/plugins/marketplaces/coding/docs/go-functional-options-pattern.md`
- `/home/node/.claude/plugins/marketplaces/coding/docs/go-precommit.md`
</context>

<requirements>

## 1. `RepackInterval` option (`pkg/git/git.go`)

1.1 Add a field to `GitOptions` immediately after `PruneExpire`:

```go
	// RepackInterval is the configured --repack-interval. When it is greater
	// than zero the incremental repack loop is enabled, so GarbageCollect runs
	// `git gc --no-prune`: the loop's own `git prune` supersedes the gc's
	// two-week prune and dropping the gc's prune phase halves the time the
	// repack loop waits for the gc. Zero or negative leaves `git gc` as it is
	// today, with its prune.
	RepackInterval libtime.Duration
```

1.2 Add the option function immediately after `WithPruneExpire`:

```go
// WithRepackInterval sets the configured repack interval. A positive interval
// means the incremental repack loop is enabled, so GarbageCollect runs
// `git gc --no-prune`.
func WithRepackInterval(interval libtime.Duration) GitOption {
	return func(opts *GitOptions) {
		opts.RepackInterval = interval
	}
}
```

1.3 Add a `repackInterval libtime.Duration` field to the `git` struct next to `pruneExpire`, and set it in `New` from `gitOptions.RepackInterval`:

```go
			repackInterval:        gitOptions.RepackInterval,
```

## 2. `git gc` arguments (`pkg/git/git.go`)

2.1 Add the argument builder next to `GarbageCollect`:

```go
// gcArgs returns the arguments for the gc command: `git gc --no-prune` while
// the repack loop is enabled (RepackInterval > 0), plain `git gc` otherwise.
func (g *git) gcArgs() []string {
	if g.repackInterval > 0 {
		return []string{"gc", "--no-prune"}
	}
	return []string{"gc"}
}
```

2.2 Update `GarbageCollect` to use `g.gcArgs()` and log the rendered arguments before running git. Keep the maintenance lock from prompt 1, the marker stamp, the timing and the error/metric behaviour identical:

```go
func (g *git) GarbageCollect(ctx context.Context) error {
	if err := g.lockMaintenance(ctx); err != nil {
		return err
	}
	defer g.maintenanceMu.Unlock()
	if err := g.stampGarbageCollect(ctx); err != nil {
		return errors.Wrap(ctx, err, "record gc start time")
	}
	args := g.gcArgs()
	slog.InfoContext(ctx, "git-rest: git gc starting", "args", strings.Join(args, " "))
	start := g.currentDateTimeGetter.Now()
	err := g.runCmd(ctx, g.repoPath, args...)
	g.metrics.ObserveGitOperation("gc", time.Since(time.Time(start)).Seconds())
	if err != nil {
		g.metrics.IncGitOperationError("gc")
		return errors.Wrap(ctx, err, "git gc")
	}
	return nil
}
```

2.3 With `RepackInterval <= 0` the arguments are exactly `git gc` (no `--no-prune`); with `RepackInterval > 0` they are exactly `git gc --no-prune`. No other gc flag is added or removed.

2.4 Update the `GarbageCollect` doc comment to state that it runs `git gc --no-prune` while the repack loop is enabled and plain `git gc` otherwise.

## 3. Wire the repack interval from `main.go`

3.1 In `main.go` `createGitClient`, add `git.WithRepackInterval(a.RepackInterval),` to the `factory.CreateGitClient` options list immediately after `git.WithPruneExpire(a.PruneExpire),`:

```go
		git.WithPruneExpire(a.PruneExpire),
		git.WithRepackInterval(a.RepackInterval),
	)
```

3.2 This is the only served-client wiring site. The throwaway clients in `configureUserIfSet` and in the bootstrap clone/init helpers (`main.go` around lines 373, 413, 471) never run a gc or a repack; leave them unchanged. Do not add, remove or rename any flag or default: `--repack-interval` default `0`, `--gc-interval` default `24h`, `--prune-expire` default `15m` and the `--prune-expire` validation stay exactly as they are.

## 4. Test export (`pkg/git/export_test.go`)

4.1 Add:

```go
// GCArgsForTest exposes gcArgs to the external test package. Test builds only.
func GCArgsForTest(g Git) []string {
	impl, ok := g.(*git)
	if !ok {
		panic("GCArgsForTest: Git is not a *git")
	}
	return impl.gcArgs()
}
```

## 5. Tests (`pkg/git/gc_args_test.go`, package `git_test`)

Create a new file `pkg/git/gc_args_test.go` with the standard project license header:

```go
// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.
```

Use Ginkgo v2 / Gomega. Name the top-level container `Describe("GarbageCollect gc arguments", ...)` so `go test ./pkg/git -ginkgo.focus 'GarbageCollect'` selects it. Reuse `runGit`, `noopMetrics`, and `captureSlogLogs` from `pkg/git/git_test.go`. Build clients with `git.New(repoDir, &noopMetrics{}, libtime.NewCurrentDateTime(), "", git.NewMarkerResolver(repoDir), <options...>)`.

5.1 `It("renders git gc --no-prune when the repack interval is positive", ...)`:

- build a client with `git.WithRepackInterval(libtime.Duration(30 * time.Minute))`;
- `args := git.GCArgsForTest(g)`; assert `args` equals `[]string{"gc", "--no-prune"}`;
- print the rendered arguments so they appear in `go test` output: `fmt.Printf("rendered gc args (repack interval 30m): %s\n", strings.Join(args, " "))` (the AC requires the rendered arguments to be printed).

5.2 `It("renders plain git gc when the repack interval is zero or unset", ...)`:

- build a client with no option and assert `git.GCArgsForTest(g)` equals `[]string{"gc"}`; print `fmt.Printf("rendered gc args (repack interval 0): %s\n", strings.Join(args, " "))`;
- build a client with `git.WithRepackInterval(0)` and assert the same `[]string{"gc"}`;
- build a client with a negative interval (e.g. `-time.Minute`) and assert the same `[]string{"gc"}`.

5.3 `It("keeps an unreachable 20-day-old object when the repack loop is enabled", ...)` (AC2, with the loop enabled):

- on a fresh `git init` repo, commit at least one reachable file (`-c user.name=test -c user.email=test@example.com commit`) so there is a reachable loose object;
- create an unreachable loose object: write a temp file, run `git hash-object -w <file>` and capture its sha (trim whitespace), then set the loose object file's times to 20 days ago: `os.Chtimes(filepath.Join(repoDir, ".git", "objects", sha[:2], sha[2:]), old, old)` with `old := time.Now().Add(-20 * 24 * time.Hour)`;
- build the client with `git.WithRepackInterval(libtime.Duration(30 * time.Minute))`;
- call `g.GarbageCollect(ctx)` and assert it succeeds;
- assert `git -C <repoDir> cat-file -e <sha>` exits 0 (the unreachable object still exists because the gc ran with `--no-prune`);
- assert `git -C <repoDir> count-objects -v` prints an `in-pack: N` line with `N >= 1` (the reachable objects were packed).

5.4 `It("removes an unreachable 20-day-old object when the repack loop is disabled", ...)` (AC2, without the loop):

- same repo setup and same 20-day-old unreachable object;
- build the client with no `WithRepackInterval` option (default `0`);
- call `g.GarbageCollect(ctx)` and assert it succeeds;
- assert `git -C <repoDir> cat-file -e <sha>` exits non-zero (the gc's two-week prune removed it).

5.5 `It("logs the rendered gc arguments", ...)`:

- use `captureSlogLogs` (from `pkg/git/git_test.go`) around a `GarbageCollect` call on a scratch repo with the repack interval `30m`; assert the captured log contains `git-rest: git gc starting` and `--no-prune`;
- repeat with the repack interval `0`; assert the captured log contains `git-rest: git gc starting` and does NOT contain `--no-prune`.

5.6 Do not change `TestRepackFlags`, `TestPruneExpireFlags`, or any existing `pkg/git` / `pkg/gc` test. The `--help` defaults (`--repack-interval` default `0`, `--gc-interval` default `24h`) are unchanged by this prompt.

</requirements>

<constraints>
- Copied from the spec: the operation mutex `g.mu` is NOT taken by `GarbageCollect` or `Repack` — reads and writes continue while either runs.
- Copied from the spec: the gc and repack runners (`pkg/gc/gc.go`, `pkg/gc/repack.go`) are unchanged: schedule, markers (`.git/git-rest-gc-last-run`, `.git/git-rest-repack-last-run`), log lines and metrics labels stay as they are.
- Copied from the spec: `--repack-interval` default `0`, `--gc-interval` default `24h`, `--prune-expire` default `15m` and the `--prune-expire` validation stay as they are.
- Copied from the spec: with `--repack-interval` = 0, `git gc` runs exactly as today (no `--no-prune`).
- Copied from the spec: the metric `git_rest_git_operation_duration_seconds{operation="gc"}` keeps its name and labels; the gc error counter keeps counting a failed gc.
- Copied from the spec: existing `pkg/git` and `pkg/gc` tests keep passing.
- Copied from the spec Non-goals: do NOT unshallow the repository or change `.git/shallow`; do NOT change the repack interval default, the prune expiry, the repack marker, or the gc interval/schedule; do NOT replace the daily gc with the repack loop; do NOT change the gc's two-week prune when the repack loop is disabled; the lock path, pull/push and any other git operation keep running without the maintenance mutex.
- The gc log line is exactly `slog.InfoContext(ctx, "git-rest: git gc starting", "args", strings.Join(args, " "))`; do not rename the existing `pkg/gc` runner log lines (`git-rest: scheduled gc started` / `finished` / `failed`).
- `Repack` and `prune` are unchanged in this prompt (prompt 1 already added the maintenance lock around them).
- Errors are wrapped with `github.com/bborbe/errors`; logging uses `log/slog`; timestamps come from the injected `libtime` getter.
- No `Git` interface change; `mocks/git.go` is unchanged in this prompt.
- Do NOT commit — dark-factory handles git.
- There is no repo-root `CLAUDE.md` in this worktree (`.gitignore` lists `/CLAUDE.md`); the project conventions are restated in these constraints.
</constraints>

<verification>
Run from the repository root inside the container:

```
go test ./pkg/git -ginkgo.focus 'GarbageCollect' -count=1
go test ./pkg/git -count=1
go test ./pkg/gc -count=1
go test . -run 'TestRepackFlags|TestPruneExpireFlags' -count=1
make precommit
```

All must exit 0. The focused run must print the rendered gc arguments (both `gc --no-prune` and `gc`).

Confirm `pkg/gc` is untouched and the flags are unchanged:

```
git diff --exit-code HEAD -- pkg/gc/gc.go pkg/gc/repack.go
git diff --exit-code HEAD -- main.go | grep -E '^[+-].*(repack-interval|gc-interval|prune-expire)' || true
```

The second command must print nothing: no flag tag, default or usage line changed in `main.go`.

Confirm the wiring and the option exist:

```
grep -q 'WithRepackInterval(a.RepackInterval)' main.go && echo ok
grep -q 'func WithRepackInterval' pkg/git/git.go && echo ok
```
</verification>
