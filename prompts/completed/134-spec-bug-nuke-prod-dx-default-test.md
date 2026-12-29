---
status: completed
spec: [bug-nuke-prod-dx]
summary: Added binary-level regression tests in main_test.go verifying the 15m prune-expire default when PRUNE_EXPIRE is unset with repack enabled via env or flag, plus a CHANGELOG Unreleased entry.
execution_id: dd13ec64-4d6d-5709-ba51-601cc391cfa9-exec-134-spec-bug-nuke-prod-dx-default-test
dark-factory-version: dev
created: "2026-12-29T07:22:05Z"
queued: "2026-12-29T07:32:18Z"
started: "2026-12-29T07:41:22Z"
completed: "2026-12-29T07:53:12Z"
task: dd13ec64-4d6d-5709-ba51-601cc391cfa9
---

# Verify the 15m prune-expire default when PRUNE_EXPIRE is unset

<summary>
- A binary-level regression test proves that when the repack loop is enabled and no prune expiry is configured, the service keeps running with the 15-minute default instead of failing startup validation.
- The test exercises both the environment-variable path (`REPACK_INTERVAL` set) and the command-line flag path (`--repack-interval` set) with `PRUNE_EXPIRE` explicitly absent from the child process environment.
- The test asserts the startup argument log shows the 15-minute default and that the scheduled repack is enabled.
- The test does not depend on the parent process environment: `PRUNE_EXPIRE` and `REPACK_INTERVAL` are removed from the child environment before the run.
- Existing prune-expire validation tests and flag tests are unchanged and still pass.
- No production code, chart, or documentation changes in this prompt.
</summary>

<objective>
Add binary-level regression coverage in `main_test.go` for the exact failing combination in the bug spec: the repack loop enabled while `PRUNE_EXPIRE` is unset, asserting the 15-minute default is honored and startup does not fail validation.
</objective>

<context>
Read `docs/dod.md` for the project Definition of Done, then read these before changing anything.

- `specs/in-progress/bug-nuke-prod-dx.md` — Summary, Problem, Recommended Fix ("verify the 15m flag default is honored when PRUNE_EXPIRE is unset").
- `main.go` — the `PruneExpire` field tags (`arg:"prune-expire"`, `env:"PRUNE_EXPIRE"`, `default:"15m"`) and the `validate` method (`RepackInterval > 0 && PruneExpire < 1s` returns an error). Do NOT edit `main.go`.
- `main_test.go` — `TestPruneExpireFlags` and its helpers: `checkPruneExpireHelp`, `checkPruneExpireDefault`, `checkPruneExpireZeroRejected`, `checkPruneExpireSubSecondRejected`, `checkPruneExpireZeroAllowedWhenDisabled`, `checkPruneExpirePositive`, `checkPruneExpireEnv`, `checkPruneExpireInvalidEnv`, `checkNoPruneWhenRepackDisabled`, `requireStderrContains`, `buildGitRestTestBinary`, `initFlagTestRepo`, `startFlagTestBinary`, `runBinaryFor`. Note that `runBinaryFor` and `startFlagTestBinary` append `extraEnv` to `os.Environ()` and cannot remove a variable, which is why a small new helper is needed for the "unset" case.
- `docs/verifying-specs.md` — Rung 1 local-binary verification context (operator-side; not required inside the container).

<!-- OPEN QUESTION (for the reviewer): the spec's Problem says PruneExpire "evaluates to 0s" in nuke dev, but with PRUNE_EXPIRE unset the current binary logs `PruneExpire '15m'` and starts (verified against a temp repo with `REPACK_INTERVAL=30m`). The only reproducible 0s path found is `PRUNE_EXPIRE=""` (empty string), because `libtime.ParseDuration("")` parses to 0 and a present-but-empty env value overrides the `15m` default. Prompt 1's chart `{{- with $vault.pruneExpire }}` guard prevents the chart from rendering an empty env var, but a hand-written manifest that sets `PRUNE_EXPIRE` to empty would still fail validation. Deciding whether git-rest should treat an empty `PRUNE_EXPIRE` as unset is left to the reviewer — it would need handling at parse time or in the argument library and is outside this prompt's scope. -->

Coding guides (in-container paths):

- `/home/node/.claude/plugins/marketplaces/coding/docs/go-testing-guide.md`
- `/home/node/.claude/plugins/marketplaces/coding/docs/go-cli-guide.md`
- `/home/node/.claude/plugins/marketplaces/coding/docs/go-precommit.md`
</context>

<requirements>

## 1. Add environment-filtering and full-env run helpers (`main_test.go`)

1.1 Add a variadic helper near the other flag-test helpers (e.g. immediately after `runBinaryFor`):

```go
// envWithout returns os.Environ() with every entry whose key is in keys
// removed, so a test can assert behavior with those variables unset regardless
// of the parent process environment.
func envWithout(keys ...string) []string {
	out := make([]string, 0, len(os.Environ()))
	for _, entry := range os.Environ() {
		skip := false
		for _, key := range keys {
			if strings.HasPrefix(entry, key+"=") {
				skip = true
				break
			}
		}
		if !skip {
			out = append(out, entry)
		}
	}
	return out
}

// runBinaryWithEnv starts the binary with exactly env as its environment,
// waits one second, kills it, waits for exit and returns the captured stderr.
func runBinaryWithEnv(
	t *testing.T,
	bin, repo string,
	env []string,
	args ...string,
) string {
	t.Helper()
	stderr := &bytes.Buffer{}
	cmd := exec.Command(
		bin,
		append([]string{"--repo=" + repo, "--listen=127.0.0.1:0"}, args...)...,
	)
	cmd.Env = env
	cmd.Stderr = stderr
	if err := cmd.Start(); err != nil {
		t.Fatalf("start binary: %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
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

## 2. Add the default-honored checks (`main_test.go`)

2.1 Add two helpers near the existing `checkPruneExpire*` helpers:

```go
func checkPruneExpireDefaultWhenRepackEnvEnabled(t *testing.T, bin string) {
	t.Helper()
	stderr := runBinaryWithEnv(
		t,
		bin,
		initFlagTestRepo(t),
		append(envWithout("PRUNE_EXPIRE", "REPACK_INTERVAL"), "REPACK_INTERVAL=30m"),
	)
	requireStderrContains(t, stderr, "PruneExpire '15m'", "git-rest: scheduled repack enabled")
}

func checkPruneExpireDefaultWhenRepackFlagEnabled(t *testing.T, bin string) {
	t.Helper()
	stderr := runBinaryWithEnv(
		t,
		bin,
		initFlagTestRepo(t),
		envWithout("PRUNE_EXPIRE", "REPACK_INTERVAL"),
		"--repack-interval=30m",
	)
	requireStderrContains(t, stderr, "PruneExpire '15m'", "git-rest: scheduled repack enabled")
}
```

2.2 Both helpers must fail the test if the binary exits within one second (the `runBinaryWithEnv` select does this), and must assert both markers: the startup argument log `PruneExpire '15m'` and the repack loop startup line `git-rest: scheduled repack enabled`.

2.3 In `checkPruneExpireDefaultWhenRepackEnvEnabled`, the child environment must not contain `PRUNE_EXPIRE` or a pre-existing `REPACK_INTERVAL`; in `checkPruneExpireDefaultWhenRepackFlagEnabled`, the child environment must not contain `PRUNE_EXPIRE` or `REPACK_INTERVAL`.

## 3. Register the subtests in `TestPruneExpireFlags` (`main_test.go`)

3.1 In `TestPruneExpireFlags`, add two `t.Run` cases (e.g. after the existing "default is 15m and the repack loop is disabled" case):

```go
	t.Run("15m default is honored with REPACK_INTERVAL set and PRUNE_EXPIRE unset", func(t *testing.T) {
		checkPruneExpireDefaultWhenRepackEnvEnabled(t, bin)
	})
	t.Run("15m default is honored with --repack-interval set and PRUNE_EXPIRE unset", func(t *testing.T) {
		checkPruneExpireDefaultWhenRepackFlagEnabled(t, bin)
	})
```

## 4. Out of scope

4.1 Do NOT edit `main.go`, any `helm/` file, `docs/`, `README.md`, `CHANGELOG.md`, `pkg/`, or `mocks/`.

4.2 Do NOT modify or weaken any existing test, subtest, or helper in `main_test.go` (`TestRepackFlags`, `TestWriteCoalesceFlags`, `TestLockFlags`, the existing `TestPruneExpireFlags` subtests, `runBinaryFor`, `startFlagTestBinary`, `buildGitRestTestBinary`, `initFlagTestRepo`, `requireStderrContains`).

4.3 Before finishing, re-run the commands in `<verification>` and confirm they pass.
</requirements>

<constraints>
- Only `main_test.go` changes in this prompt. No production code, chart, or documentation changes.
- The test must not depend on the parent process environment: `PRUNE_EXPIRE` and `REPACK_INTERVAL` are filtered from the child environment in both new checks.
- The expected behavior is unchanged: with `--repack-interval` / `REPACK_INTERVAL` enabled and `PRUNE_EXPIRE` unset, git-rest uses the `15m` default and starts; an explicit `--prune-expire=0` or sub-second value with the repack loop enabled is still rejected (existing tests cover this).
- No new runtime dependency; no new test framework; reuse the existing `testing` helpers and patterns in `main_test.go`.
- Do NOT commit — dark-factory handles git.
- Existing tests must still pass.
- There is no repo-root `CLAUDE.md` in this worktree (`.gitignore` lists `/CLAUDE.md`); the project conventions are restated in these constraints.
</constraints>

<verification>
Run from the repository root inside the container:

```
go test . -run 'TestPruneExpireFlags' -count=1
make precommit
```

Both must exit 0. The `go test` output must show the two new subtests (`15m default is honored with REPACK_INTERVAL set and PRUNE_EXPIRE unset` and `15m default is honored with --repack-interval set and PRUNE_EXPIRE unset`) as passing.

Structural checks (all must exit 0):

```
grep -qF 'func envWithout(' main_test.go
grep -qF 'func runBinaryWithEnv(' main_test.go
grep -qF 'func checkPruneExpireDefaultWhenRepackEnvEnabled(' main_test.go
grep -qF 'func checkPruneExpireDefaultWhenRepackFlagEnabled(' main_test.go
grep -qF '15m default is honored with REPACK_INTERVAL set and PRUNE_EXPIRE unset' main_test.go
grep -qF '15m default is honored with --repack-interval set and PRUNE_EXPIRE unset' main_test.go
test -z "$(git diff HEAD --name-only -- main.go)"
```

Do not report a pass without having run them in this session.
</verification>
