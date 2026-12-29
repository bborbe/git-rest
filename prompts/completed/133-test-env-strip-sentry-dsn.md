---
status: completed
summary: Added testEnv helper stripping SENTRY_DSN/SENTRY_PROXY from all spawned git-rest binaries in main_test.go, routed every spawn through it, added a regression test with a stub binary, and updated CHANGELOG.md.
execution_id: git-rest-sentry-test-env-exec-133-test-env-strip-sentry-dsn
dark-factory-version: v0.201.8
created: "2026-12-29T09:50:00Z"
queued: "2026-12-29T10:15:12Z"
started: "2026-12-29T11:43:39Z"
completed: "2026-12-29T11:54:28Z"
---

# Strip SENTRY_DSN and SENTRY_PROXY from the git-rest test binary environment

<summary>
- Every git-rest binary spawned by the startup-check tests runs without `SENTRY_DSN` and `SENTRY_PROXY`, so the test suite's expected startup validation errors no longer reach the production Sentry proxy.
- The prune-expire rejection tests stop reporting their expected startup validation errors to Sentry; every other spawned binary is stripped too so no future error can leak through.
- A regression test seeds `SENTRY_DSN` and `SENTRY_PROXY` in the test process, spawns a stub binary through each helper, and asserts the child environment carries neither variable.
- A changelog entry records the fix.
- No production behaviour change — test code only.
</summary>

<objective>
Stop the `bborbe/git-rest` test suite from sending its expected startup validation errors to the production Sentry proxy. `main_test.go` starts the git-rest binary with `os.Environ()` (or with `cmd.Env` unset, which inherits `os.Environ()`), so in the dark-factory agent container the child binary inherits `SENTRY_DSN` and reports its own expected validation errors (`prune-expire must be at least 1s when repack-interval is enabled, got 0s`) to Sentry. The proxy's 72-per-24h cap is filled by these expected errors and real errors are dropped.
</objective>

<context>
Read `docs/dod.md` for project conventions.

`main_test.go` (package `main_test`) starts the compiled git-rest binary in several places. On `origin/master` at `8a0a239` (HEAD in this checkout):

- `startFlagTestBinary` (near the end of the file) sets `cmd.Env = append(os.Environ(), extraEnv...)`.
- `runBinaryFor` delegates to `startFlagTestBinary`.
- `TestWriteCoalesceFlags` subtest "invalid WRITE_COALESCE_DELAY is rejected at parse time" sets `cmd.Env = append(os.Environ(), "WRITE_COALESCE_DELAY=bogus")`.
- `TestLockFlags` subtest "invalid LOCK_FETCH_TIMEOUT is rejected at parse time" sets `cmd.Env = append(os.Environ(), "LOCK_FETCH_TIMEOUT=bogus")`.
- `TestRepackFlags` subtest "invalid REPACK_INTERVAL is rejected at parse time" sets `cmd.Env = append(os.Environ(), "REPACK_INTERVAL=bogus")`.
- `TestRepackFlags` subtest "--help lists the flag" runs `exec.Command(bin, "--help").CombinedOutput()` with `cmd.Env` unset.
- `checkPruneExpireHelp` runs `exec.Command(bin, "--help").CombinedOutput()` with `cmd.Env` unset.
- `checkPruneExpireZeroRejected` and `checkPruneExpireSubSecondRejected` run `exec.Command(bin, ...).CombinedOutput()` with `cmd.Env` unset.
- `checkPruneExpireInvalidEnv` sets `cmd.Env = append(os.Environ(), "PRUNE_EXPIRE=bogus")`.

When `cmd.Env` is nil Go passes `os.Environ()` to the child, so all of these inherit `SENTRY_DSN`/`SENTRY_PROXY` from the test process.

`main_test.go` already imports `os`, `os/exec`, `strings`.

Coding guides (in-container paths):

- `/home/node/.claude/plugins/marketplaces/coding/docs/changelog-guide.md` — the `## Unreleased` changelog format.
- `/home/node/.claude/plugins/marketplaces/coding/docs/go-testing-guide.md` — test conventions. `main_test.go`'s binary-starting tests use the standard `testing` package, not Ginkgo (`TestWriteCoalesceFlags`, `TestLockFlags`, `TestRepackFlags`, `TestPruneExpireFlags` at `main_test.go:1000-1144`); this prompt keeps that precedent, and the verification's `go test -run TestTestBinaryEnvHasNoSentryVars` requires a top-level `testing.T` function. The guide's `go-testing/no-testing-t-direct` rule is intentionally waived here, as in prompts 115/116/124.
</context>

<requirements>

## 1. One test-env helper (`main_test.go`)

1.1 Add:

```go
// testEnv returns the process environment with SENTRY_DSN and SENTRY_PROXY
// removed, followed by extra, so a spawned git-rest binary never reports its
// expected startup validation errors to the production Sentry proxy.
func testEnv(extra ...string) []string
```

Contract:
- Returns a fresh slice: every `os.Environ()` entry whose key is `SENTRY_DSN` or `SENTRY_PROXY` is dropped (compare the key before the first `=`), every other entry is kept in order, then `extra` is appended in order.
- Pure function: no I/O, no `exec`.

1.2 Route every binary start in `main_test.go` through `testEnv`:
- `startFlagTestBinary`: `cmd.Env = testEnv(extraEnv...)`.
- The four `cmd.Env = append(os.Environ(), ...)` sites (`WRITE_COALESCE_DELAY=bogus`, `LOCK_FETCH_TIMEOUT=bogus`, `REPACK_INTERVAL=bogus`, `PRUNE_EXPIRE=bogus`): `cmd.Env = testEnv("<VAR>=bogus")`.
- The four sites that leave `cmd.Env` unset (`TestRepackFlags` `--help`, `checkPruneExpireHelp`, `checkPruneExpireZeroRejected`, `checkPruneExpireSubSecondRejected`): split `exec.Command(...).CombinedOutput()` into `cmd := exec.Command(...)`, `cmd.Env = testEnv()`, `cmd.CombinedOutput()`.

After the change, no `exec.Command(bin, ...)` call in `main_test.go` may leave `cmd.Env` nil, and `os.Environ()` must appear only inside `testEnv`.

## 2. Regression test (`main_test.go`)

2.1 Add `TestTestBinaryEnvHasNoSentryVars(t *testing.T)` that:
- sets `SENTRY_DSN` and `SENTRY_PROXY` in the test process with `t.Setenv` (e.g. `t.Setenv("SENTRY_DSN", "https://public@example.invalid/1")`, `t.Setenv("SENTRY_PROXY", "http://127.0.0.1:9099")`),
- creates a stub `bin` as an executable shell script (`0o755`) in a directory under the package dir — `dir, err := os.MkdirTemp(".", ".gitrest-testbin-")` with `t.Cleanup(func() { _ = os.RemoveAll(dir) })`, mirroring `buildGitRestTestBinary` — NOT in `t.TempDir()`: `os.TempDir` is mounted `noexec` in the container, so an executable created there fails to start with permission denied. The stub writes its own environment to a dump file (e.g. `env > "$0.env"`) and then behaves enough for the helper under test:
  - `--help` in args → prints `prune-expire` and exits 0,
  - `--prune-expire=0` or `--prune-expire=500ms` in args → prints `prune-expire must be at least 1s` to stderr and exits 1,
  - `PRUNE_EXPIRE=bogus` in env → prints `parse app failed` to stderr and exits 1,
  - otherwise sleeps (e.g. 2 s) so the "binary keeps running" helpers pass,
- drives each helper entry point that starts the binary through the stub — `startFlagTestBinary` (then `assertBinaryKeepsRunning`), `runBinaryFor`, `checkPruneExpireHelp`, `checkPruneExpireZeroRejected`, `checkPruneExpireSubSecondRejected`, `checkPruneExpireInvalidEnv` — and reads the dump file after each,
- asserts the dumped child environment contains neither a `SENTRY_DSN=` line nor a `SENTRY_PROXY=` line (line prefixes on the dump, not substrings of the whole dump),
- and (positive control) asserts the dump contains a variable the test sets and no helper strips, e.g. a `GIT_REST_TEST_ENV_MARKER=1` line set with `t.Setenv` before spawning, so an empty dump cannot pass the test.

The three inline invalid-env subtests (`TestWriteCoalesceFlags` `WRITE_COALESCE_DELAY=bogus`, `TestLockFlags` `LOCK_FETCH_TIMEOUT=bogus`, `TestRepackFlags` `REPACK_INTERVAL=bogus`) are not helpers, so the stub test does not drive them; they are covered by the `testEnv(` count and `os.Environ()` assertions in `<verification>`.

2.2 The test must fail on the pre-fix code: with `cmd.Env` inheriting `os.Environ()` (or `append(os.Environ(), ...)`), the stub's dump contains `SENTRY_DSN=` and the assertion fails.

## 3. Changelog (`CHANGELOG.md`)

3.1 Add a `## Unreleased` heading above the first `## v` heading if none exists, then one bullet:

```
- fix: strip `SENTRY_DSN` and `SENTRY_PROXY` from the environment of every git-rest binary the `main_test.go` tests spawn, so the test suite's expected startup validation errors no longer reach the production Sentry proxy
```

## 4. Self-check before finishing

4.1 Re-run `<verification>` and confirm every line passes.
4.2 Walk each `<summary>` bullet against the change.
</requirements>

<constraints>
- Only `main_test.go` and `CHANGELOG.md` change. No production code, no `pkg/`, no `main.go`.
- `pkg/git/lock_race_test.go` (`startGitRestInstance`) spawns the binary with valid args only and emits no expected validation error — leave it unchanged.
- Do not weaken or remove any existing test assertion.
- Tests in `main_test.go` use the standard `testing` package (not Ginkgo).
- Do NOT commit — dark-factory handles git.
- Existing tests must still pass.
</constraints>

<verification>
Run inside the container, from the repository root:

```
GOFLAGS=-buildvcs=false go build ./...
GOFLAGS=-buildvcs=false go test -mod=mod ./ -count=1
make precommit
```

All must exit 0. `make precommit` is the authoritative gate; if it fails, fix the failure and re-run only the failing target until it passes, then run `make precommit` once more.

Then confirm the observable outcomes — every line must print `ok`:

```
test "$(grep -cF 'func testEnv(' main_test.go)" = "1" && echo ok
test "$(grep -c 'os.Environ()' main_test.go)" = "1" && echo ok
! grep -qF 'append(os.Environ()' main_test.go && echo ok
test "$(grep -c 'testEnv(' main_test.go)" -ge 10 && echo ok
test "$(grep -cF 'TestTestBinaryEnvHasNoSentryVars' main_test.go)" = "1" && echo ok
grep -qF 'SENTRY_DSN' main_test.go && echo ok
grep -qF 'SENTRY_PROXY' main_test.go && echo ok
test "$(grep -c '^## Unreleased' CHANGELOG.md)" = "1" && echo ok
```

And confirm the new regression test passes:

```
GOFLAGS=-buildvcs=false go test -mod=mod ./ -count=1 -run TestTestBinaryEnvHasNoSentryVars -v
```

Expected: `--- PASS: TestTestBinaryEnvHasNoSentryVars`, `ok`, exit 0.
</verification>
