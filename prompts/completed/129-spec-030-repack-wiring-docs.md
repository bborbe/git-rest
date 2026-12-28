---
status: completed
spec: [030-periodic-incremental-repack]
summary: Wired --repack-interval/REPACK_INTERVAL into main.go, added binary-level TestRepackFlags coverage, and documented the repack feature in README, deployment guide, and CHANGELOG Unreleased.
execution_id: ac04204a-6e54-5d55-99d3-8b730ea26996-exec-129-spec-030-repack-wiring-docs
dark-factory-version: dev
created: "2026-12-28T11:08:42Z"
queued: "2026-12-28T11:52:54Z"
started: "2026-12-28T11:59:41Z"
completed: "2026-12-28T12:11:21Z"
branch: dark-factory/periodic-incremental-repack
task: ac04204a-6e54-5d55-99d3-8b730ea26996
---

# Wire the repack flag and document the feature

<summary>
- git-rest accepts `--repack-interval` / `REPACK_INTERVAL` with default `0`, which disables the repack loop.
- At startup the binary logs that the scheduled repack is disabled when the interval is `0`, or that it is enabled with the interval and first-run delay when it is positive.
- The new flag is listed in `--help` and the existing startup argument log shows its default as `0s`.
- The periodic repack loop is started by the service alongside the existing gc loop, without changing the gc loop.
- The README configuration table documents the flag, the deployment guide explains the repack schedule, marker, metrics, and chart value, and the changelog has an Unreleased entry.
- Binary-level flag tests exercise the flag, the environment variable, the default, and invalid input through the real argument parser.
</summary>

<objective>
Wire the repack runner into `main.go` behind `--repack-interval` / `REPACK_INTERVAL` (default `0`), add a binary flag test in `main_test.go`, and update `README.md`, `docs/deployment.md` § Garbage collection, and `CHANGELOG.md` (AC1 and AC6).
</objective>

<context>
Read `docs/dod.md` for the project Definition of Done, then read these before changing anything.

- `specs/in-progress/030-periodic-incremental-repack.md` — Summary, Goal, Non-goals, AC1, AC6, Desired Behavior 1–2 and 5–6, Constraints, Failure Modes, Suggested Decomposition.
- `main.go` — the `application` struct (the `GCInterval libtime.Duration` field with its `arg`/`env`/`usage`/`default` tags), `Run` with the `service.Run(...)` list (`a.createGarbageCollector(gitClient)`), and `createGarbageCollector` (`gc.New(gitClient, a.GCInterval, libtime.NewCurrentDateTime()).Run(ctx)`). The `gc` package is already imported.
- `pkg/gc/repack.go` — `gc.NewRepack(g git.Git, interval libtime.Duration, currentDateTimeGetter libtime.CurrentDateTimeGetter) Runner` (added by prompt 2).
- `main_test.go` — `TestWriteCoalesceFlags` and `TestLockFlags`, plus the helpers `buildGitRestTestBinary`, `initFlagTestRepo`, `startFlagTestBinary`, and `assertBinaryKeepsRunning`. Use the same binary-level pattern for the new flag test.
- `README.md` — the Configuration table; the `--gc-interval` row is the sibling of the new row.
- `docs/deployment.md` — the `### Garbage collection` section; its existing paragraph describes `--gc-interval`, `.git/git-rest-gc-last-run`, the restart semantics, the log lines, and `git_rest_git_operation_duration_seconds{operation="gc"}`. Extend that section with the repack paragraph.
- `CHANGELOG.md` — top section is currently `## v0.51.3`; there is no `## Unreleased` section yet.
- `docs/verifying-specs.md` — Rung 2/Rung 3 classification for a CLI env var and a StatefulSet template change; the `bborbe/nuke` rollout is operator-side and out of scope for these prompts.

Coding guides (in-container paths):

- `/home/node/.claude/plugins/marketplaces/coding/docs/changelog-guide.md` — `## Unreleased` heading and `feat:` prefix rules.
- `/home/node/.claude/plugins/marketplaces/coding/docs/go-cli-guide.md`
- `/home/node/.claude/plugins/marketplaces/coding/docs/go-precommit.md`
</context>

<requirements>

## 1. Add the flag and wire the runner (`main.go`)

1.1 Add a field to the `application` struct immediately after `GCInterval`:

```go
	RepackInterval        libtime.Duration  `required:"false" arg:"repack-interval"          env:"REPACK_INTERVAL"          usage:"how often git-rest runs git repack -d to pack loose objects; 0 disables it." default:"0"`
```

Keep the existing `GCInterval` field and tags byte-identical. `default:"0"` is valid: `libtime.Duration` parses `"0"` as zero.

1.2 Add `a.createRepacker(gitClient)` to the `service.Run(...)` call in `Run`, immediately after `a.createGarbageCollector(gitClient)`:

```go
	return service.Run(ctx,
		a.createGitRefresher(gitClient),
		a.createWriteFlusher(gitClient),
		a.createShutdownFlusher(gitClient),
		a.createHTTPServer(gitClient, metrics.NewMetrics(), a.Repo),
		a.createMemoryReporter(),
		a.createGarbageCollector(gitClient),
		a.createRepacker(gitClient),
	)
```

1.3 Add `createRepacker` immediately after `createGarbageCollector`:

```go
// createRepacker runs git repack -d on git-rest's own schedule. It packs loose
// objects into a new pack without pruning, so the loose set stays bounded
// between the daily gc runs. A zero interval disables it.
func (a *application) createRepacker(gitClient git.Git) run.Func {
	return func(ctx context.Context) error {
		return gc.NewRepack(gitClient, a.RepackInterval, libtime.NewCurrentDateTime()).Run(ctx)
	}
}
```

1.4 Do not change `GCInterval`, `createGarbageCollector`, the gc runner, the gc marker, or any existing flag.

## 2. Binary flag tests (`main_test.go`)

2.1 Add `TestRepackFlags(t *testing.T)` using the existing `buildGitRestTestBinary(t)` and `initFlagTestRepo(t)` helpers. It must cover:

- **`--help` lists the flag**: run `exec.Command(bin, "--help")`, take `CombinedOutput()`, and assert the output contains `repack-interval`.
- **Default is disabled**: start the binary against a temp repo with no repack flag and no `REPACK_INTERVAL` env, let it run for one second, kill it, wait for exit, then assert the captured stderr contains both `RepackInterval '0s'` (the startup argument log) and `git-rest: scheduled repack disabled`.
- **Flag is accepted and logs enabled**: start with `--repack-interval=30m`, run for one second, kill, wait, then assert stderr contains `git-rest: scheduled repack enabled` and `interval=30m`.
- **Env is accepted and logs enabled**: start with `REPACK_INTERVAL=30m` in the environment, run for one second, kill, wait, then assert stderr contains `git-rest: scheduled repack enabled`.
- **Invalid value is rejected at parse time**: run the binary with `--repo=<temp repo> --listen=127.0.0.1:0` and `REPACK_INTERVAL=bogus`; assert it exits non-zero and the combined output contains `parse app failed`.

2.2 Add a local helper (or reuse the pattern in `assertBinaryKeepsRunning`) that starts the binary via `startFlagTestBinary`, waits one second (failing if the process exits early), kills it, waits for `done`, and only then returns `stderr.String()` — do not read the `bytes.Buffer` while the process is still running. Example:

```go
// runBinaryFor starts the binary, waits one second, kills it, waits for exit
// and returns the captured stderr. Reading the buffer after Wait avoids racing
// the process's stderr copier goroutine.
func runBinaryFor(t *testing.T, bin, repo string, extraEnv []string, args ...string) string {
	t.Helper()
	cmd, stderr, done := startFlagTestBinary(t, bin, repo, extraEnv, args...)
	select {
	case err := <-done:
		t.Fatalf("binary exited early: %v: stderr=%s", err, stderr.String())
	case <-time.After(time.Second):
	}
	_ = cmd.Process.Kill()
	<-done
	return stderr.String()
}
```

2.3 Do not modify `TestWriteCoalesceFlags`, `TestLockFlags`, or their helpers; reuse `startFlagTestBinary` as-is.

## 3. Documentation

3.1 `README.md` — add one row to the Configuration table immediately after the `--gc-interval` row:

```
| `--repack-interval` | `REPACK_INTERVAL` | no | `0` | How often git-rest runs `git repack -d` to pack loose objects into a new pack and delete the loose copies; `0` disables it. The daily `git gc` still prunes and consolidates packs |
```

3.2 `docs/deployment.md` — extend the `### Garbage collection` section with a paragraph describing the incremental repack. It must state all of:

- `--repack-interval` / `REPACK_INTERVAL`, default `0` (disabled), runs `git repack -d` every interval;
- `git repack -d` packs the loose objects into a new pack and deletes the loose copies, without `-a`/`-A`, prune, reflog expiry, or pack-refs;
- the daily `git gc` still prunes and consolidates the packs;
- the schedule is anchored on `.git/git-rest-repack-last-run`, stamped before the repack starts, with the same restart semantics as the gc marker (a restart waits only the remainder of the interval, an overdue attempt runs at once, a repository with no record is stamped at first start, an unreadable or future marker waits one full interval);
- each run logs `git-rest: scheduled repack started` and `git-rest: scheduled repack finished` (or `git-rest: scheduled repack failed`), is timed in `git_rest_git_operation_duration_seconds{operation="repack"}`, and a failure increments `git_rest_git_operation_errors_total{conflict="",operation="repack"}`;
- the helm chart renders `REPACK_INTERVAL` from a per-vault `vaults[].repackInterval` value, and unset renders no env var.

The existing gc paragraph must stay unchanged.

3.3 `CHANGELOG.md` — add a `## Unreleased` section above the current top released section (after the SemVer preamble), unless one already exists, with exactly one bullet:

```
- feat: add a periodic incremental repack (`--repack-interval` / `REPACK_INTERVAL`, default `0` disabled) that runs `git repack -d` on the gc marker schedule and a per-vault `repackInterval` chart value, bounding loose-object growth between the daily gc runs
```

Do not touch a released section.

## 4. Out of scope

4.1 Do NOT edit any `helm/` file in this prompt; prompt 4 owns the chart template, values, chart README, and chart version bump.

4.2 Do NOT touch any `bborbe/nuke` file; setting `repackInterval: 30m` on the openclaw vault is an operator Rung-2/Rung-3 step.

</requirements>

<constraints>
- No change to the gc loop, the gc marker, or the gc metrics; `--gc-interval` still defaults to `24h` and `GarbageCollect` still runs `git gc`.
- Default behaviour is unchanged: `--repack-interval` defaults to `0`, which disables the repack loop and logs `git-rest: scheduled repack disabled`.
- Errors are wrapped with `github.com/bborbe/errors`; logging uses `log/slog`; new code takes timestamps from the injected `libtime` getter, not `time.Now()`.
- Interface → Constructor → Struct → Method; factory functions stay pure composition.
- No new runtime dependency; no new HTTP route or input parsing.
- The helm chart value is per-vault only (`vaults[].repackInterval`); no top-level chart-wide default is documented or added.
- Only these files change in this prompt: `main.go`, `main_test.go`, `README.md`, `docs/deployment.md`, `CHANGELOG.md`.
- Do NOT commit — dark-factory handles git.
- Existing tests must still pass.
- There is no repo-root `CLAUDE.md` in this worktree (`.gitignore` lists `/CLAUDE.md`); the project conventions are restated in these constraints.
</constraints>

<verification>
Run from the repository root inside the container:

```
go test . -run 'TestRepackFlags' -count=1
make precommit
```

All must exit 0. `make precommit` runs the full suite, including the existing flag tests.

Structural checks for AC1 and AC6:

```
test "$(grep -cF 'repack-interval' README.md)" -ge 1
test "$(grep -cF 'REPACK_INTERVAL' README.md)" -ge 1
test "$(grep -cF 'REPACK_INTERVAL' docs/deployment.md)" -ge 1
test "$(grep -cF 'git repack -d' docs/deployment.md)" -ge 1
test "$(grep -cF 'git-rest-repack-last-run' docs/deployment.md)" -ge 1
test "$(grep -cF 'repackInterval' docs/deployment.md)" -ge 1
test "$(grep -c '^## Unreleased$' CHANGELOG.md)" = 1
test "$(awk '/^## /{sec=$0} /repack-interval/{print sec; exit}' CHANGELOG.md)" = "## Unreleased"
test "$(grep -cF 'arg:"repack-interval"' main.go)" = 1
test "$(grep -cF 'env:"REPACK_INTERVAL"' main.go)" = 1
test "$(grep -cF 'default:"0"' main.go)" -ge 1
test "$(grep -cF 'a.createRepacker(gitClient)' main.go)" = 1
```

All must exit 0. Do not report a pass without having run them in this session.
</verification>
