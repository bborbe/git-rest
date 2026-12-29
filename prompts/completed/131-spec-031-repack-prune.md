---
status: completed
spec: [031-repack-prune-unreachable]
summary: 'Implemented spec 031: added --prune-expire/PRUNE_EXPIRE (default 15m) with startup validation, rendered --expire=<seconds>.seconds.ago, extended pkg/git Repack to run git prune with logs and prune metrics, and added tests plus CHANGELOG entry.'
execution_id: 9c17f095-e95c-52b8-a37a-719cfdedfa41-exec-131-spec-031-repack-prune
dark-factory-version: dev
created: "2026-12-28T17:45:00Z"
queued: "2026-12-28T16:57:29Z"
started: "2026-12-28T16:57:31Z"
completed: "2026-12-28T17:18:59Z"
branch: dark-factory/repack-prune-unreachable
task: 9c17f095-e95c-52b8-a37a-719cfdedfa41
---

# Prune unreachable loose objects in the scheduled repack tick

<summary>
- Each scheduled repack tick also removes unreachable loose git objects older than a configurable expiry, so the loose-object set stays bounded between daily garbage collections.
- A new `--prune-expire` / `PRUNE_EXPIRE` setting defaults to 15 minutes and is only rejected at startup when it is zero or negative while the repack loop is enabled.
- Deployments with the repack loop disabled (the default) behave exactly as before: no repack and no prune.
- The expiry is rendered to git as a whole-seconds approxidate (`<seconds>.seconds.ago`), never as a Go duration string, avoiding git's misparse of values like `15m` and `30m`.
- A prune failure is logged and counted, never fails the repack, and never stops the repack loop; unreachable objects simply stay loose until the next tick.
- Prune runs are timed in the existing git-operation duration histogram and errors counter under a new `prune` operation label.
- The daily garbage collection loop, the repack interval, and both schedule markers are unchanged.
- Tests cover the flag, the environment variable, the default, startup validation, the exact git argument, real pruning on a temporary repository with controlled object ages, and the failure path.
</summary>

<objective>
Implement spec `031-repack-prune-unreachable`: add the `--prune-expire` / `PRUNE_EXPIRE` flag (default `15m`, validated against `--repack-interval`), render the expiry as `--expire=<seconds>.seconds.ago`, run `git prune` after `git repack -d` inside `pkg/git` `Repack` with its own logs and `prune` metrics series, and cover the behavior with tests (AC1, AC2, AC3, AC4).
</objective>

<context>
Read `docs/dod.md` for the project Definition of Done, then read these before changing anything.

- `specs/in-progress/031-repack-prune-unreachable.md` — Summary, Problem, Goal, Non-goals, Assumptions, AC1–AC4, Desired Behavior 1–6, Constraints, Failure Modes, Security, Suggested Decomposition.
- `pkg/git/git.go` — the `Git` interface (`Repack` / `LastRepack`), `GitOptions` and the `With*` option functions, `New`, the `git` struct, `runCmd`, and the whole `Repack` / `repackMarkerName` / `repackMarkerPath` / `stampRepack` / `LastRepack` block. `Repack` is the function being extended.
- `pkg/git/claim_refs.go` — `claimPushTimeout` / `claimPushTimeoutOrDefault`, the existing default-when-zero option pattern to mirror.
- `pkg/git/export_test.go` — where test-only exports live (e.g. `ClaimPushTimeoutForTest`), used to expose the rendered prune argument.
- `pkg/git/repack_test.go` — the existing `Describe("Repack", ...)` and `Describe("LastRepack", ...)` specs plus `repackDurationSampleCount`, `repackErrorCounter`, `incrementPackCount`, and the in-spec helpers `gitOutput`, `looseObjects`, `packCount`, `packFiles`, `commitFile`.
- `pkg/git/git_test.go` — `runGit`, `noopMetrics`, and `captureSlogLogs`.
- `pkg/metrics/metrics.go` — `GitOperationDuration`, `GitOperationErrors`, the `Metrics` interface (`ObserveGitOperation`, `IncGitOperationError`), and the `init()` operation list that pre-initialises `GitOperationErrors`.
- `pkg/metrics/metrics_test.go` — `gatherCounterVecLabelsPresent` and the existing `Describe("GitOperationErrors repack label", ...)` block to mirror for `prune`.
- `main.go` — the `application` struct (`RepackInterval` field and its tags), `Run`, `createGitClient` (the `factory.CreateGitClient` options list), and `createRepacker`.
- `main_test.go` — `TestRepackFlags`, `runBinaryFor`, `buildGitRestTestBinary`, `initFlagTestRepo`, `startFlagTestBinary`.
- `pkg/gc/repack.go` and `pkg/gc/gc.go` — read only; do NOT edit either file.

Coding guides (in-container paths):

- `/home/node/.claude/plugins/marketplaces/coding/docs/go-error-wrapping-guide.md`
- `/home/node/.claude/plugins/marketplaces/coding/docs/go-testing-guide.md`
- `/home/node/.claude/plugins/marketplaces/coding/docs/go-mocking-guide.md`
- `/home/node/.claude/plugins/marketplaces/coding/docs/go-prometheus-metrics-guide.md`
- `/home/node/.claude/plugins/marketplaces/coding/docs/go-cli-guide.md`
- `/home/node/.claude/plugins/marketplaces/coding/docs/go-precommit.md`
</context>

<requirements>

## 1. Prune expiry option, default, and rendering (`pkg/git`)

1.1 Update the `Repack` doc comment on the `Git` interface in `pkg/git/git.go` to describe the prune step. Do not change any method signature:

```go
	// Repack runs one `git repack -d` and then one `git prune` for unreachable
	// loose objects older than the configured prune expiry. It does not take
	// the operation mutex, so reads and writes continue while it runs.
	Repack(ctx context.Context) error
```

1.2 Add a field to `GitOptions` in `pkg/git/git.go`:

```go
	// PruneExpire is the age cutoff for unreachable loose objects removed by
	// the `git prune` step after each repack. Zero or negative uses the default
	// pruneExpire (15m).
	PruneExpire libtime.Duration
```

1.3 Add the option function in `pkg/git/git.go`, immediately after `WithCluster` (or the last existing `With*` function):

```go
// WithPruneExpire sets the age cutoff for unreachable loose objects removed by
// the git prune step after each repack.
func WithPruneExpire(expire libtime.Duration) GitOption {
	return func(opts *GitOptions) {
		opts.PruneExpire = expire
	}
}
```

1.4 Add a `pruneExpire libtime.Duration` field to the `git` struct (next to the other option fields such as `cluster`) and set it in `New` from `gitOptions.PruneExpire`.

1.5 Add the default and the accessor in `pkg/git/git.go`, mirroring `claimPushTimeout` / `claimPushTimeoutOrDefault` in `pkg/git/claim_refs.go`:

```go
// pruneExpire is the default age cutoff for unreachable loose objects removed
// by the git prune step after each repack.
const pruneExpire = libtime.Duration(15 * time.Minute)

// pruneExpireOrDefault returns the configured prune expiry, or the default
// when the field is unset (zero or negative).
func (g *git) pruneExpireOrDefault() libtime.Duration {
	if g.pruneExpire <= 0 {
		return pruneExpire
	}
	return g.pruneExpire
}
```

1.6 Add the renderer in `pkg/git/git.go`:

```go
// pruneExpireArg renders the prune expiry as the git argument
// `--expire=<seconds>.seconds.ago`. git's --expire takes an approxidate, not a
// Go duration: `15m` is misparsed as ~13 days ago and `30m` as now, so the
// duration is converted to whole seconds.
func pruneExpireArg(expire libtime.Duration) string {
	return fmt.Sprintf("--expire=%d.seconds.ago", int64(expire.Duration()/time.Second))
}
```

The argument must be exactly `--expire=900.seconds.ago` for `15m` and `--expire=1800.seconds.ago` for `30m`. Never pass `expire.String()` or `expire.Duration().String()` to git.

1.7 Extend `func (g *git) Repack(ctx context.Context) error` in `pkg/git/git.go` to run the prune after a successful `git repack -d`. Keep the existing marker stamp, timing, error wrapping, and `repack` metric behavior byte-identical; on a repack failure return the error before pruning (do not prune after a failed repack):

```go
func (g *git) Repack(ctx context.Context) error {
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

// prune removes unreachable loose objects older than the configured prune
// expiry. It does not take g.mu. A failure is logged and recorded in the prune
// error counter but never returned: the repack itself succeeded and the loop
// must keep running; unreachable objects stay loose until the next tick.
func (g *git) prune(ctx context.Context) {
	arg := pruneExpireArg(g.pruneExpireOrDefault())
	slog.InfoContext(ctx, "git-rest: scheduled repack prune started", "expire", arg)
	start := g.currentDateTimeGetter.Now()
	err := g.runCmd(ctx, g.repoPath, "prune", arg)
	g.metrics.ObserveGitOperation("prune", time.Since(time.Time(start)).Seconds())
	if err != nil {
		g.metrics.IncGitOperationError("prune")
		slog.WarnContext(ctx, "git-rest: scheduled repack prune failed", "error", err)
		return
	}
	slog.InfoContext(ctx, "git-rest: scheduled repack prune finished")
}
```

1.8 `Repack` must still not acquire `g.mu`, and `prune` must not acquire it either. The prune runs in the same call as the repack tick; there is no separate loop.

1.9 In `pkg/git/export_test.go`, add a test-only export so the external test package can assert the rendered argument directly:

```go
// PruneExpireArgForTest exposes pruneExpireArg to the external test package.
// Test builds only.
var PruneExpireArgForTest = pruneExpireArg
```

## 2. Pre-initialise the `prune` error series (`pkg/metrics/metrics.go`)

2.1 In `init()`, add `"prune"` to the operation list that pre-initialises `GitOperationErrors`:

```go
	for _, op := range []string{"write_file", "delete_file", "read_file", "list_files", "pull", "fetch", "push", "rebase", "gc", "repack", "prune"} {
		GitOperationErrors.WithLabelValues(op, "").Add(0)
	}
```

2.2 Do NOT pre-initialise the duration series for `prune`; the existing `gc` and `repack` duration series are not pre-initialised either. Do not change any other metric definition, label, or pre-initialisation.

## 3. Wire the flag, validation, and option (`main.go`)

3.1 Add a field to the `application` struct immediately after `RepackInterval`:

```go
	PruneExpire           libtime.Duration  `required:"false" arg:"prune-expire"            env:"PRUNE_EXPIRE"             usage:"how old unreachable loose objects must be before the scheduled repack prunes them; must be greater than 0 when --repack-interval is enabled." default:"15m"`
```

Keep the existing `RepackInterval` field and tags byte-identical.

3.2 Add a `validate` method on `*application` and call it at the top of `Run`, before `metrics.NewBuildInfoMetrics`:

```go
// validate rejects a configuration that cannot work. A prune expiry of zero or
// less would render as `0.seconds.ago` (prune everything) or a negative
// approxidate, so it is a startup error when the repack loop is enabled rather
// than a silent skip. When the repack loop is disabled the value is irrelevant.
func (a *application) validate(ctx context.Context) error {
	if a.RepackInterval > 0 && a.PruneExpire <= 0 {
		return errors.Errorf(
			ctx,
			"prune-expire must be greater than 0 when repack-interval is enabled, got %s",
			a.PruneExpire.String(),
		)
	}
	return nil
}
```

In `Run`:

```go
func (a *application) Run(ctx context.Context, sentryClient libsentry.Client) error {
	if err := a.validate(ctx); err != nil {
		return err
	}
	metrics.NewBuildInfoMetrics(a.BuildGitVersion, a.BuildGitCommit).SetBuildInfo(a.BuildDate)
	// ... rest unchanged
```

A validation failure returned from `Run` makes `service.Main` log the error and exit non-zero.

3.3 In `createGitClient`, add `git.WithPruneExpire(a.PruneExpire)` to the `factory.CreateGitClient` options list:

```go
	gitClient := factory.CreateGitClient(
		a.Repo,
		m,
		libtime.NewCurrentDateTime(),
		a.GitSSHKey,
		a.selectResolver(m),
		git.WithCoalesce(a.coalesceConfig()),
		git.WithClaimMirrorPullInterval(a.PullInterval),
		git.WithFlushTimeout(a.FlushTimeout),
		git.WithLockEnabled(a.LockEnabled),
		git.WithLockFetchTimeout(a.LockFetchTimeout),
		git.WithCluster(a.Cluster),
		git.WithPruneExpire(a.PruneExpire),
	)
```

The other `factory.CreateGitClient` call sites in `main.go` (`initIfNeeded`, `cloneIfNeeded`, `recloneHeadless`, `configureUserIfSet`) only call `Init`, `Clone`, `ConfigureUser`, and `ConfigurePackMemory`; leave them unchanged.

3.4 Do not change `RepackInterval`, `createRepacker`, `pkg/gc/repack.go`, `pkg/gc/gc.go`, `GCInterval`, `createGarbageCollector`, or any existing flag.

## 4. Tests in `pkg/git/repack_test.go`

Add these specs to the existing `Describe("Repack", ...)` container (so `go test ./pkg/git -ginkgo.focus 'Repack'` selects them). Reuse `runGit`, `captureSlogLogs`, and the existing in-spec helpers. Add package-level helpers mirroring `repackDurationSampleCount` / `repackErrorCounter`:

```go
// pruneDurationSampleCount returns the histogram sample count for
// git_rest_git_operation_duration_seconds with operation="prune".
func pruneDurationSampleCount() float64 { /* mirror repackDurationSampleCount */ }

// pruneErrorCounter returns the value of
// git_rest_git_operation_errors_total{operation="prune",conflict=""}.
func pruneErrorCounter() float64 { /* mirror repackErrorCounter */ }
```

Add in-spec helpers for creating unreachable loose objects with controlled ages and checking object presence:

```go
// hashObjectAt writes content as a loose object and sets its mtime, returning
// the object's sha. The object is unreachable: nothing references it.
hashObjectAt := func(content string, mtime time.Time) string {
	cmd := exec.Command("git", "hash-object", "-w", "--stdin")
	cmd.Dir = repoDir
	cmd.Stdin = strings.NewReader(content)
	out, err := cmd.CombinedOutput()
	Expect(err).NotTo(HaveOccurred(), string(out))
	sha := strings.TrimSpace(string(out))
	path := filepath.Join(repoDir, ".git", "objects", sha[:2], sha[2:])
	Expect(os.Chtimes(path, mtime, mtime)).To(Succeed())
	return sha
}

catFileExists := func(sha string) bool {
	cmd := exec.Command("git", "cat-file", "-e", sha)
	cmd.Dir = repoDir
	return cmd.Run() == nil
}
```

Also add an `inPackObjects` helper parsing the `in-pack:` line of `git count-objects -v` to an int.

4.1 **Rendered argument (AC2).** Add a spec asserting the exact git argument:

- `git.PruneExpireArgForTest(libtime.Duration(15*time.Minute))` equals `--expire=900.seconds.ago`;
- `git.PruneExpireArgForTest(libtime.Duration(30*time.Minute))` equals `--expire=1800.seconds.ago`;
- the `15m` rendering does not contain `15m` or `15m0s`.

4.2 **Cutoff behavior on a real repository (AC2).** Build a client with an explicit expiry:

```go
gPrune := git.New(
	repoDir,
	metrics.NewMetrics(),
	libtime.NewCurrentDateTime(),
	"",
	git.NewMarkerResolver(repoDir),
	git.WithPruneExpire(libtime.Duration(15*time.Minute)),
)
```

In one spec:

- `commitFile("reachable.txt")` so there is a reachable commit;
- `old := hashObjectAt("old", time.Now().Add(-20*time.Minute))`;
- `young := hashObjectAt("young", time.Now().Add(-5*time.Minute))`;
- `Expect(gPrune.Repack(ctx)).To(Succeed())`;
- assert `looseObjects()` equals `"1"` (only the young unreachable object remains loose);
- assert `catFileExists(young)` is true and `catFileExists(old)` is false;
- assert `inPackObjects()` is `>= 1` (the reachable objects were packed);
- then `old2 := hashObjectAt("old2", time.Now().Add(-20*time.Minute))`, build a second client with `git.WithPruneExpire(libtime.Duration(30*time.Minute))`, call `Repack(ctx)`, and assert `catFileExists(old2)` is true (a 20-minute-old object is younger than a 30-minute expiry).

4.3 **Default expiry (AC2 / Desired Behavior 1).** With the `g` constructed in `BeforeEach` (no `WithPruneExpire` option), `commitFile("reachable.txt")`, create an unreachable object with `hashObjectAt("old", time.Now().Add(-20*time.Minute))`, call `Expect(g.Repack(ctx)).To(Succeed())`, and assert `catFileExists(old)` is false. This pins the `15m` default in `pkg/git`.

4.4 **Logs and duration metric on success (AC1, AC4).** With `logs, restore := captureSlogLogs(); defer restore()`, a reachable commit, and `g` (default 15m expiry): record `pruneDurationSampleCount()` and `pruneErrorCounter()`, call `Expect(g.Repack(ctx)).To(Succeed())`, then assert:

- `pruneDurationSampleCount()` increased by at least 1;
- `pruneErrorCounter()` did not change;
- the logs contain `git-rest: scheduled repack prune started` and `git-rest: scheduled repack prune finished`, with the started line before the finished line;
- the logs contain `900.seconds.ago` (the rendered argument).

4.5 **Prune failure (AC1, AC4).** Induce a prune failure while `git repack -d` succeeds. Measured on the container's git 2.39.5, making the object's directory read-only only makes `git prune` print a warning and exit 0, so use a corrupt loose object instead: run `git hash-object -w --stdin` to get a valid 40-hex sha, `os.Chmod` the object file to `0o644`, overwrite it with `garbage`, and leave its mtime at now. `git repack -d` exits 0 with this object present; `git prune` reads its header and exits non-zero (`fatal: unable to get object info`).

In the spec:

- `commitFile("reachable.txt")` so the repack has reachable objects to pack;
- create the corrupt loose object as above;
- capture logs, record `pruneErrorCounter()` and `pruneDurationSampleCount()`;
- `Expect(g.Repack(ctx)).To(Succeed())` — `Repack` returns nil for a prune failure;
- assert `pruneErrorCounter()` increased by 1;
- assert `pruneDurationSampleCount()` increased by at least 1;
- assert the logs contain `git-rest: scheduled repack prune started` and `git-rest: scheduled repack prune failed`, and do NOT contain `git-rest: scheduled repack prune finished`;
- assert the repack marker `.git/git-rest-repack-last-run` still exists.

4.6 Keep all existing `Repack` and `LastRepack` specs passing; do not weaken or remove them. Do not modify `pkg/git/git_test.go` or `pkg/git/export_test.go` beyond the export in 1.9.

## 5. Tests in `pkg/metrics/metrics_test.go`

5.1 Add a block mirroring the existing `Describe("GitOperationErrors repack label", ...)`:

```go
var _ = Describe("GitOperationErrors prune label", func() {
	It("is pre-initialised to 0 with conflict=\"\" at init() time", func() {
		value, found := gatherCounterVecLabelsPresent(
			"git_rest_git_operation_errors_total",
			map[string]string{"operation": "prune", "conflict": ""},
		)
		Expect(found).To(BeTrue(), "operation=prune conflict= must be registered at init() time")
		Expect(value).To(Equal(0.0))
	})
})
```

## 6. Binary-level flag tests (`main_test.go`)

6.1 Add `TestPruneExpireFlags(t *testing.T)` mirroring `TestRepackFlags`, reusing `buildGitRestTestBinary`, `initFlagTestRepo`, `startFlagTestBinary`, `runBinaryFor`, and the `exec.Command(bin, "--repo="+repo, "--listen=127.0.0.1:0", ...)` pattern for startup-rejection cases. Cover:

- **`--help` lists the flag**: `exec.Command(bin, "--help").CombinedOutput()` contains `prune-expire`.
- **Default is 15m and the repack loop is disabled**: `runBinaryFor(t, bin, initFlagTestRepo(t), nil)` returns stderr containing both `PruneExpire '15m'` (the startup argument log) and `git-rest: scheduled repack disabled`.
- **Zero expiry is rejected when the repack loop is enabled**: run the binary with `--repo=<temp repo> --listen=127.0.0.1:0 --repack-interval=30m --prune-expire=0`; assert it exits non-zero and the combined output contains `prune-expire must be greater than 0`.
- **Zero expiry is accepted when the repack loop is disabled**: `runBinaryFor(t, bin, initFlagTestRepo(t), nil, "--prune-expire=0")` keeps running and stderr contains `git-rest: scheduled repack disabled`.
- **Flag is accepted with a positive repack interval**: `runBinaryFor(t, bin, initFlagTestRepo(t), nil, "--repack-interval=30m", "--prune-expire=30m")` returns stderr containing `git-rest: scheduled repack enabled` and `PruneExpire '30m'`.
- **Env is accepted**: `runBinaryFor(t, bin, initFlagTestRepo(t), []string{"PRUNE_EXPIRE=30m"}, "--repack-interval=30m")` returns stderr containing `PruneExpire '30m'`.
- **Invalid env value is rejected at parse time**: run with env `PRUNE_EXPIRE=bogus`; assert non-zero exit and output containing `parse app failed`.
- **No prune runs when the repack interval is 0**: create a temp repo with `initFlagTestRepo(t)`, write an old unreachable loose object in it (run `git -C <repo> hash-object -w --stdin` with `old`, take the sha from stdout, `os.Chtimes` the object file `.git/objects/<sha[:2]>/<sha[2:]>` to 20 minutes ago), then `stderr := runBinaryFor(t, bin, repo, nil, "--prune-expire=15m")`. Assert stderr contains `git-rest: scheduled repack disabled` and that `git -C <repo> cat-file -e <sha>` exits 0 (the old unreachable object survived because no repack tick ran, and `Repack` is the only path that observes `operation="prune"`).

6.2 Do not modify `TestWriteCoalesceFlags`, `TestLockFlags`, `TestRepackFlags`, or their helpers.

## 7. Out of scope

7.1 Do NOT edit `pkg/gc/gc.go` or `pkg/gc/repack.go` (the repack runner already logs `scheduled repack finished` when `Repack` returns nil, which is the desired behavior for a prune failure).

7.2 Do NOT edit `docs/deployment.md`, `README.md`, or `CHANGELOG.md` in this prompt; prompt 2 owns the documentation.

7.3 Do NOT edit any `helm/` file or any `bborbe/nuke` file.

7.4 Before finishing, re-run the commands in `<verification>` and confirm they pass; walk AC1–AC4 against the change.
</requirements>

<constraints>
- No change to the gc loop, the gc marker (`.git/git-rest-gc-last-run`), the repack interval, the repack marker (`.git/git-rest-repack-last-run`), or the repack schedule.
- `Repack` runs `git repack -d` then `git prune --expire=<seconds>.seconds.ago`; each step is timed into its own operation (`repack`, `prune`) and its own error counter.
- The expiry is rendered as `<seconds>.seconds.ago` from the duration's seconds (e.g. `15m` → `900.seconds.ago`), never a Go duration string: git's `--expire` is approxidate (`15m` parses as ~13 days ago, `30m` as now).
- A prune failure increments `git_rest_git_operation_errors_total{conflict="",operation="prune"}`, logs `git-rest: scheduled repack prune failed`, returns nil from `Repack`, and never ends the loop or rolls back the repack.
- The prune runs only inside a repack tick; `--repack-interval=0` means no repack and no prune.
- A value ≤ 0 for `--prune-expire` is rejected at startup when `--repack-interval` > 0 (validation error, no silent skip); the default `15m` applies wherever the repack loop is enabled.
- `Repack` and `prune` run outside the repository mutex.
- Errors are wrapped with `github.com/bborbe/errors`; logging uses `log/slog`; timestamps come from the injected `libtime` getter, not `time.Now()`.
- Interface → Constructor → Struct → Method; `prune` is added to the `init()` pre-initialised operations list.
- New unit tests use Ginkgo v2 / Gomega with Counterfeiter mocks (`docs/dod.md`); do not hand-edit `mocks/`.
- No new runtime dependency; no new HTTP route; no new chart value; no nuke values change.
- The prune path is a fixed git command with a rendered duration argument; no user input reaches it.
- Do NOT commit — dark-factory handles git.
- Existing tests must still pass.
- There is no repo-root `CLAUDE.md` in this worktree (`.gitignore` lists `/CLAUDE.md`); the project conventions are restated in these constraints.
</constraints>

<verification>
Run from the repository root inside the container:

```
go test ./pkg/git -ginkgo.focus 'Repack' -count=1
go test ./pkg/metrics -count=1
go test . -run 'TestPruneExpireFlags' -count=1
make precommit
```

All must exit 0. `go test ./pkg/git -ginkgo.focus 'Repack'` must run the new prune specs; `go test . -run 'TestPruneExpireFlags'` must run the new binary-level flag specs.

Structural checks (all must exit 0):

```
grep -qF 'arg:"prune-expire"' main.go
grep -qF 'env:"PRUNE_EXPIRE"' main.go
grep -qF 'default:"15m"' main.go
grep -qF 'git.WithPruneExpire(a.PruneExpire)' main.go
grep -qF '"prune"' pkg/metrics/metrics.go
grep -qF 'git-rest: scheduled repack prune started' pkg/git/git.go
grep -qF 'git-rest: scheduled repack prune finished' pkg/git/git.go
grep -qF 'git-rest: scheduled repack prune failed' pkg/git/git.go
grep -qF '.seconds.ago' pkg/git/git.go
grep -qF 'WithPruneExpire' pkg/git/git.go
git diff --exit-code HEAD -- pkg/gc/gc.go pkg/gc/repack.go
```

Do not report a pass without having run them in this session.
</verification>
