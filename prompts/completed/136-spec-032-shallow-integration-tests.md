---
status: completed
spec: [032-gc-repack-serialize-shallow]
summary: Added pkg/git/shallow_maintenance_test.go with a shallow-repository integration test running GarbageCollect concurrently with repeated Repack calls (asserting no errors, no overlapping work intervals, and an intact repository), plus an argument-rendering spec, and updated CHANGELOG.md
execution_id: cc971787-263f-5275-892b-65d06dfca4bd-exec-136-spec-032-shallow-integration-tests
dark-factory-version: dev
created: "2026-12-30T14:30:00Z"
queued: "2026-12-30T14:41:58Z"
started: "2026-12-30T15:12:46Z"
completed: "2026-12-30T15:28:02Z"
branch: dark-factory/gc-repack-serialize-shallow
task: cc971787-263f-5275-892b-65d06dfca4bd
---

# Integration test: the gc completes on a shallow repository while the repack loop runs

<summary>
- A new integration test builds a real shallow clone, so its `.git/shallow` file exists the way the openclaw vault's does.
- The test adds an unreachable loose object dated 20 days ago, runs the daily garbage collection, and calls the repack repeatedly while the garbage collection is in progress.
- The test fails if either call returns an error, including git's `fatal: shallow file has changed since we read it`.
- The test fails if a repack's work interval starts or ends between the garbage collection's work start and its return.
- The test records every call's start and end through the same wrapper and recording helpers the earlier prompts introduced.
- After the test the repository is still a valid git repository (`git count-objects -v` exits 0).
- No production code changes in this prompt.
</summary>

<objective>
Implement the integration test half of spec `032-gc-repack-serialize-shallow` (Desired Behavior 1, 2, 3, 4; AC1, AC2, AC3): add a shallow-repository integration test that runs `GarbageCollect` concurrently with repeated `Repack` calls, asserts no error and no overlapping work intervals, and asserts the repository is intact afterwards.
</objective>

<context>
Read `docs/dod.md` for the project Definition of Done, then read these before changing anything.

- `specs/in-progress/032-gc-repack-serialize-shallow.md` — Summary, Problem, Goal, Assumptions, Desired Behavior 1–4, Failure Modes, AC3, Verification.
- `pkg/git/maintenance_lock_test.go` — the helpers added by prompt 1: `eventLog`, `recordingClock`, `recordingMetrics`, `recordingGit`, `recordedCall`, `workSection`, `workSections`, `intervalsOverlap`. Reuse them; do NOT duplicate or rename them.
- `pkg/git/gc_args_test.go` — the argument-rendering and 20-day-old-object tests added by prompt 2; reuse their patterns.
- `pkg/git/git.go` — `GarbageCollect` (maintenance lock from prompt 1, `--no-prune` from prompt 2), `Repack` (maintenance lock across `git repack -d` and `git prune` from prompt 1), `gcArgs`, `pruneExpireArg`.
- `pkg/git/git_test.go` — `runGit`, `noopMetrics`, `captureSlogLogs`.
- `pkg/git/repack_test.go` — `gitOutput`-style helpers and the existing `Repack` specs (do not change them).

Coding guides (in-container paths):

- `/home/node/.claude/plugins/marketplaces/coding/docs/go-testing-guide.md`
- `/home/node/.claude/plugins/marketplaces/coding/docs/go-error-wrapping-guide.md`
- `/home/node/.claude/plugins/marketplaces/coding/docs/go-precommit.md`
</context>

<requirements>

## 1. New test file `pkg/git/shallow_maintenance_test.go` (package `git_test`)

Create a new file with the standard project license header:

```go
// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.
```

Use Ginkgo v2 / Gomega. The top-level container MUST contain the lowercase word `shallow` so `go test ./pkg/git -ginkgo.focus 'shallow'` selects it:

```go
var _ = Describe("GarbageCollect and Repack on a shallow repository", func() {
```

### 2. Building the shallow repository

In `BeforeEach` (with `DeferCleanup` removing the temp dir):

- create a temp directory `tmp`, an origin repo `origin := filepath.Join(tmp, "origin")` and a work clone `work := filepath.Join(tmp, "work")`;
- `runGit(origin, "init")`; commit two files in `origin` with `-c user.name=test -c user.email=test@example.com commit -m ...` (two commits so a depth-1 clone has a boundary commit);
- clone shallow: run `git -c protocol.file.allow=always clone --depth 1 file://<origin> <work>` with `exec.Command` (check the error and include `CombinedOutput` in the failure message);
- assert the precondition: `filepath.Join(work, ".git", "shallow")` exists (`os.Stat` returns no error). If it is absent, the test is not exercising a shallow repository — fail loudly.

### 3. Adding the 20-day-old unreachable loose object

Write a temp file, run `git -C <work> hash-object -w <file>` and trim the returned sha; then `os.Chtimes` the loose object file at `filepath.Join(work, ".git", "objects", sha[:2], sha[2:])` to `old := time.Now().Add(-20 * 24 * time.Hour)` (both atime and mtime). Assert `os.Chtimes` succeeds.

### 4. Running the gc and the repack concurrently

Build the client with:

```go
log := &eventLog{}
base := git.New(
	work,
	&recordingMetrics{log: log},
	&recordingClock{log: log},
	"",
	git.NewMarkerResolver(work),
	git.WithRepackInterval(libtime.Duration(30*time.Minute)),
)
g := &recordingGit{Git: base}
```

The `WithRepackInterval(30m)` option is what makes `GarbageCollect` run `git gc --no-prune` (the deployed openclaw configuration); keep it.

The `It` spec — `It("completes the gc while the repack loop keeps running, with no error and no overlap", ...)`:

- use a bounded context, e.g. `ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute); defer cancel()`;
- start the gc in a goroutine: `go func() { gcErr = g.GarbageCollect(ctx) }()` and close a `gcDone` channel when it returns;
- while the gc is running, call `g.Repack(ctx)` repeatedly: start at least three goroutines, each calling `g.Repack(ctx)` once (started through a barrier channel at the same time as the gc, so at least one repack is invoked while the gc is in progress and the rest queue on the maintenance lock), and collect their errors. Every repack call must return nil;
- wait for the gc and all repack goroutines to finish (`sync.WaitGroup`);
- assertions:
  - the gc error is nil and every repack error is nil. The failure message MUST include the returned error text (so a `fatal: shallow file has changed since we read it` is printed verbatim) and the recorded call intervals from `g.snapshotCalls()`;
  - `sections := workSections(log.snapshot())`; there is at least one section with `op == "gc"` and at least one with `op == "repack"`;
  - for every gc section and every repack section, `intervalsOverlap(gc.start, gc.end, rp.start, rp.end)` is false. The failure message MUST print every gc section interval and every repack section interval, and every recorded call interval (`op`, `invokedAt`, `returnedAt`, `err`) — the same diagnostic format prompt 1's test uses;
- after the run, assert `git -C <work> count-objects -v` exits 0 (run it with `exec.Command` and check the error; include `CombinedOutput` on failure), so the repository is still a valid git repository.

### 5. Second spec — argument rendering on the shallow repo (AC2 cross-check)

Add `It("runs git gc --no-prune when the repack loop is enabled", ...)` in the same Describe:

- build a client `base := git.New(work, &noopMetrics{}, libtime.NewCurrentDateTime(), "", git.NewMarkerResolver(work), git.WithRepackInterval(libtime.Duration(30*time.Minute)))` on the shallow repo and assert `git.GCArgsForTest(base)` equals `[]string{"gc", "--no-prune"}` (pass the unwrapped client — `GCArgsForTest` type-asserts `*git`, so passing the `recordingGit` wrapper would panic);
- print the rendered arguments: `fmt.Printf("rendered gc args (shallow repo, repack interval 30m): %s\n", strings.Join(args, " "))`.

### 6. Do not change production code or other tests

This prompt adds one test file only. Do not edit `pkg/git/git.go`, `main.go`, `pkg/gc/*`, `pkg/git/maintenance_lock_test.go`, `pkg/git/gc_args_test.go` or any existing test. If the test fails, the bug is in the implementation from prompts 1–2 — report it, do not weaken the assertion.

</requirements>

<constraints>
- Copied from the spec: `GarbageCollect` and `Repack` never run concurrently on the same repository; while one holds the maintenance lock the other waits (honouring ctx), and each releases the lock when it returns; `Repack` holds it across both its `git repack -d` and its `git prune`.
- Copied from the spec: while the repack loop is enabled (`--repack-interval` > 0), `GarbageCollect` runs `git gc --no-prune`; with `--repack-interval` = 0 it runs `git gc` exactly as today.
- Copied from the spec: neither `GarbageCollect` nor `Repack` takes the operation mutex `g.mu`: reads and writes continue while either runs.
- Copied from the spec: a caller whose ctx ends while waiting for the maintenance lock returns the ctx error and does not run its git command.
- Copied from the spec: the gc and repack runners (`pkg/gc`) are unchanged: the schedule, the markers and the log lines stay as they are.
- Copied from the spec: existing `pkg/git` and `pkg/gc` tests keep passing.
- Copied from the spec Non-goals: do NOT unshallow the repository or change `.git/shallow`; do NOT change the repack interval, the prune expiry, the repack marker, or the gc interval/schedule; the lock path, pull/push, or any other git operation keeps running without the maintenance mutex.
- The test must be deterministic on a small scratch repository: do not rely on a timing window to create the race — the work-interval overlap assertion and the error assertion are the failure criteria.
- The shallow clone must be created with `git clone --depth 1 file://<origin> <work>` so `.git/shallow` exists; assert its existence as a precondition.
- Do NOT commit — dark-factory handles git.
- There is no repo-root `CLAUDE.md` in this worktree (`.gitignore` lists `/CLAUDE.md`); the project conventions are restated in these constraints.
</constraints>

<verification>
Run from the repository root inside the container:

```
go test ./pkg/git -ginkgo.focus 'shallow' -count=1
go test ./pkg/git -ginkgo.focus 'GarbageCollect' -count=1
go test ./pkg/git -count=1
go test ./pkg/gc -count=1
make precommit
```

All must exit 0.

Confirm this prompt changed tests only (prompts 1–2 are already committed at HEAD):

```
git diff --exit-code HEAD -- pkg/git/git.go main.go pkg/gc/gc.go pkg/gc/repack.go
```

That command must print nothing — this prompt adds only `pkg/git/shallow_maintenance_test.go`.

Confirm the shallow test exists and is selected:

```
grep -q 'shallow' pkg/git/shallow_maintenance_test.go && echo ok
```
</verification>
