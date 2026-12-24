---
status: completed
spec: [028-lock-commit-path]
summary: Added TestLockRace (SameTask, SamePRKey, LostReply, ConcurrentOrdinaryWrite, Paused with counter assertion) and TestLockCostMeasurement for the 40,496-file live folder; make precommit exits 0.
execution_id: b5f2f870-0790-5264-b144-f2861abe3a6e-exec-124-spec-028-lock-race-harness
dark-factory-version: dev
created: "2026-12-23T16:54:53Z"
queued: "2026-12-24T08:14:17Z"
started: "2026-12-24T12:36:53Z"
completed: "2026-12-24T13:08:40Z"
---

# Lock race harness and 40,496-file cost measurement

<summary>
- A plain race test builds the git-rest binary and runs two instances, each serving its own clone of one bare remote, for 20 runs per scenario.
- Same-task and same-PR-key races yield exactly one 200 and one 409 every run; the loser's lock commit is on no ref, reflog or remote.
- A lost push reply is resolved by inspecting the remote (own id → 200, competing lock → 409, no lock fields → bounded retries); the test prints which branch was taken.
- A lock taker and an ordinary write racing on the same task file both land: the winner's lock fields stay intact and the ordinary change reaches the remote.
- A paused coalesce instance lets the lock commit land first and the queued ordinary write still reaches the remote afterwards.
- The race test reads the lock-attempt counter before and after a run and asserts it increased by exactly the number of outcomes observed.
- The 40,496-file live folder is measured and the files read and duration of one check are printed.
</summary>

<objective>
Implement the race harness and cost measurement of spec `028-lock-commit-path` (Suggested Decomposition row 7), covering AC2, AC3, AC4, AC5(d), AC8, AC11 measurement and AC16's race-run counter assertion, including the paused-coalesce scenario. Test code only — no production changes.
</objective>

<context>
Read `docs/dod.md` for the project Definition of Done. There is no repo-root `CLAUDE.md` — conventions are restated in `<constraints>`.

Read before changing anything:

- `specs/in-progress/028-lock-commit-path.md` — AC2, AC3, AC4, AC5(d), AC8, AC11, AC16; Verification (container-executable `go test ./pkg/git -run 'TestLock'`, including `TestLockRace`); Suggested Decomposition row 7.
- `prompts/completed/117-spec-028-lock-config-and-endpoints.md` — endpoints, status codes, error codes, the lost-reply git shim pattern, commit messages `git-rest: lock <path>` / `git-rest: release <path>`.
- `prompts/completed/120-spec-028-lock-incremental-index.md` — `newLargeLiveFolderFixture` (`package git_test`, `lock_index_test.go`) and `NewLockIndexTestHandle` (`pkg/git/export_test.go`, `package git`), both reusable here.
- `prompts/completed/119-spec-028-lock-write-guard-and-resolver.md` — `ErrLockFieldsReadonly` / `LOCK_FIELDS_READONLY` (422) mapping referenced in 2.4.
- `docs/api.md` — raw-body `POST /api/v1/files/{path}` semantics used in 2.4.
- `prompts/completed/122-spec-028-lock-push-metrics.md` — metric names and labels for the counter assertion.
- `pkg/git/claim_refs_test.go` — `mustGit`, fixture and hook patterns; `pkg/git/coalesce_durability_test.go` — plain top-level `Test...` exception precedent.
- `main_test.go` — `gexec.Build(".", "-mod=mod")` / `exec.Command("git", ...)` style, readiness polling patterns.
- `pkg/git/export_test.go` — test-only exports.

Coding guides (in-container paths):

- `/home/node/.claude/plugins/marketplaces/coding/docs/go-testing-guide.md`
- `/home/node/.claude/plugins/marketplaces/coding/docs/go-concurrency-patterns.md`
</context>

<requirements>

## 1. Harness (`pkg/git/lock_race_test.go`, package `git_test`, plain `testing`)

1.1 `TestLockRace` is a plain top-level `testing.T` test (accepted exception like `coalesce_durability_test.go`) so `go test ./pkg/git -run TestLockRace` selects it, with subtests selected by `-run 'TestLockRace/<Name>'`:

- `SameTask` (AC3)
- `SamePRKey` (AC4)
- `LostReply` (AC8)
- `ConcurrentOrdinaryWrite` (AC5(d))
- `Paused` (AC9/AC15 overlap — see the open question below)

Each subtest runs 20 iterations (`for run := 1; run <= 20; run++`) and prints one line per run, e.g. `run=N winner=<role> loser_status=409 ...` for the race subtests and `run=N branch=<own|competing|retry> status=<code> ...` for `LostReply`.

1.2 Build the git-rest binary once per test binary (a `TestMain`-style helper is preferred so one cleanup owns the build dir): `exec.Command("go", "build", "-mod=mod", "-o", <binDir>/git-rest, ".")` with `cmd.Dir` set to the repository root (`filepath.Abs("../..")` from the package directory; verify `go.mod` exists there). Build into a directory under the package dir (`os.MkdirTemp(".", ".gitrest-testbin-")`, removed on cleanup) — **not** `t.TempDir()`: `os.TempDir` is mounted `noexec` in the container, so a binary built there fails to start with permission denied (see `buildGitRestTestBinary` in `main_test.go`). Do not use `sync.Once` + `t.TempDir()`: the first test's cleanup removes the binary the later subtests need. Fail the test if the build fails.

1.3 Instance helper: start the binary with:

```
-repo <clone>
-listen 127.0.0.1:<port>
-lock-enabled=true
-cluster <clusterName>
-pull-interval 1h
-pull-timeout 10s
-write-coalesce=<true|false>
-write-coalesce-delay <delay>
-write-coalesce-max-delay <delay>
```

Pick a free port by listening on `127.0.0.1:0`, recording the port and closing the listener. Use an `http.Client{Timeout: 30 * time.Second}` for all API and `/metrics` calls, and bound the `SIGTERM` wait for exit at 15 s (fail the test on timeout). Capture stdout/stderr to a buffer/file for diagnostics on failure. Poll `GET /healthz` until 200 (bounded, e.g. 10 s); on timeout fail and print the captured logs. Stop each instance with `cmd.Process.Kill()` and `cmd.Wait()` in a cleanup (`t.Cleanup`), so no process leaks; make the cleanup idempotent so the `Paused` subtest's `SIGTERM` wait and the cleanup never call `Wait` twice.

1.4 Fixture helper: one bare remote (`git init --bare`), a seed clone with a `25 Tasks` folder and at least two task files (each with a `---` frontmatter block and a body), and two clones (one per instance) configured with `user.name`/`user.email`. The served branch is the branch the clones are on (e.g. `main`); the bare remote's HEAD points at it. Add a helper `pushRemoteFile(t, seed, bare, path, content)` that first syncs the seed clone to the remote (`git -C <seed> fetch origin && git -C <seed> reset --hard origin/<branch>`) before writing, committing and pushing — every lock take advances the remote branch with its own commit, so a seed clone left behind pushes non-fast-forward and is rejected from run 2 onward. Use it in 2.1, 2.2, 2.3 and 2.4; every per-run task file it writes carries a `---` frontmatter block (`TakeLock` answers 422 `MISSING_FRONTMATTER` otherwise).

1.5 HTTP helper: `POST`/`DELETE`/`GET` against `http://127.0.0.1:<port>/api/v1/locks/<url-escaped path>` with a JSON body for take; decode the status code and body fields (`lock_id`, `lock_valid_until`, `head_sha`, `error.code`). Use `(&url.URL{Path: "/api/v1/locks/25 Tasks/<file>.md"}).String()` for paths with spaces.

1.6 Remote inspection helpers: `git -C <bare> rev-parse refs/heads/<branch>`, `git -C <bare> log --oneline <branch>`, `git -C <bare> show <branch>:<path>` (to read lock fields), `git -C <clone> rev-parse <branch>`, `git -C <clone> reflog show <branch>`, `git -C <clone> log <branch> --grep 'git-rest: lock'`. To find a rejected/loser commit SHA where needed, do not use a pre-receive hook: git rejects a push whose expected old value is stale before running pre-receive, so the hook may never see the loser's push. Instead either run the loser instance with a `git` shim on `PATH` that appends each `push` invocation's argv (the refspec `<commit>:refs/heads/<branch>` carries the commit SHA) to a log file and passes through to the real git, or scan the loser clone's unreachable commits (`git -C <clone> fsck --unreachable --no-reflogs`, then `git -C <clone> cat-file -p <sha>` for the commit whose message is `git-rest: lock <path>`). A pre-receive hook paired with `git -C <bare> config core.hooksPath hooks` is still right when the hook itself rejects the push (prompt 1's AC2 pattern).

## 2. Subtests

2.1 `TestLockRace/SameTask` (AC3, AC2): for each of 20 runs, create a fresh task file in the bare remote (e.g. push `25 Tasks/race-<run>.md` from the seed clone so both instances fetch it) and send two concurrent `POST /api/v1/locks/25 Tasks/race-<run>.md` requests — one to instance A with `lock_id` `lock-a-<run>`, one to instance B with `lock_id` `lock-b-<run>`, both carrying all five required take-body fields — `lock_cluster`, `lock_job`, `lock_id` as above, `lock_valid_until` in the future (e.g. `now + 10m` UTC RFC3339), and the same `lock_keys` entry for the run (`["task/race-<run>"]`); build every take body through one helper so 2.2–2.5 carry all five fields too (`TakeLock` answers 400 without `lock_cluster` and `lock_job`). Assert every run records exactly one `200` and one `409` (`LOCK_HELD` or `LOCK_CONFLICT`); the remote's task file carries the winner's `lock_id`; the loser's `lock_id` is absent from the remote and from the loser's branch; the loser's branch head equals its pre-run head, its reflog has no line naming a `git-rest: lock` commit, and the loser's `git log --grep 'git-rest: lock'` is empty; for the loser's rejected commit SHA (obtained from the push-logging shim or the loser clone's unreachable `git-rest: lock <path>` commit — a pre-receive hook is not reliably invoked for a push rejected on a stale old value), `git -C <bare> cat-file -e <sha>` fails and `git -C <loserClone> reflog show <branch>` does not name that SHA. Print `run=N winner=A|B loser_status=409 ...`.

2.2 `TestLockRace/SamePRKey` (AC4): 20 runs; each run creates two different task files in the same live folder (`25 Tasks/pr-a-<run>.md`, `25 Tasks/pr-b-<run>.md`) with no lock fields (pushed to the remote by the seed clone before the requests); the two take requests both carry the same `lock_keys` entry `["pr/owner/repo/<run>"]` in their POST bodies (TakeLock rejects an empty `lock_keys` with 400), a future `lock_valid_until`, and distinct `lock_id`s; instance A takes the first file and instance B takes the second concurrently. Every run yields one `200` and one `409`; only the winner's lock fields exist on the remote (the loser's task file has no lock fields). Print one line per run.

2.3 `TestLockRace/LostReply` (AC8): 20 runs, cycling the three cases (e.g. `run % 3`: own-landed, competing-lock-landed, no-lock-fields). Put a `git` shim script first on the instance's `PATH` (set the instance's `cmd.Env` to include `PATH=<shimDir>:<existing PATH>`): the shim passes every non-`push` invocation through to the real git, and for a `push` invocation it runs a mode-specific action, then prints a timeout message (e.g. `fatal: the remote end hung up unexpectedly` / `connection timed out`) and exits non-zero, so git-rest sees a lost reply. Resolve the real git binary in the test with `exec.LookPath("git")` and embed its absolute path in the shim (a bare `exec git` inside the shim re-enters the shim via `PATH`). The shim reads its mode (and for the competing case the competing clone path and commit SHA) from a mode file in `<shimDir>` that the test rewrites before each run. Each run pushes a fresh task file `25 Tasks/reply-<run>.md` and sends the same request-body shape as 2.1:
- own-landed: the shim runs the real push (so the commit lands), then reports the timeout; the endpoint must fetch, find its own `lock_id`, and return `200`.
- competing-lock-landed: the shim does not push the instance's commit; instead it triggers a competing lock push to the same task file from another writer (e.g. a third instance/clone, or a prebuilt commit pushed via `git -C <competingClone> push origin <commit>:refs/heads/<branch>`), then reports the timeout; the endpoint must fetch, see the other `lock_id`, and return `409` (`LOCK_HELD`).
- no-lock-fields: the shim performs no push and reports the timeout; the endpoint must fetch, see no lock fields, drop the commit and retry, bounded at 5 attempts (the shim logs each push invocation (reset the log before each run); assert the per-run count ≤ 5 and the final status is `409` with `error.code` `LOCK_CONFLICT`).
Print which branch was taken for each run (`run=N branch=<own|competing|retry> status=<code>`).

2.4 `TestLockRace/ConcurrentOrdinaryWrite` (AC5(d)): 20 runs; each run creates a task file in the remote with a `---` frontmatter block and a body, then syncs both instance clones to the remote head (`git -C <clone> fetch origin && git -C <clone> reset --hard origin/<branch>`) before the race so instance B's local branch is at the remote head and the task file exists on its disk (without that sync B's push is a stale add/add against the seed clone's commit, and `writeFileLocked` → `pushWithRetry` → `retryPush` aborts the conflicting merge with `git merge --abort` and returns an error without invoking the configured resolver — the resolver runs only on `Pull`'s `pullMergeAndPush` path — so the ordinary write fails and its marker never reaches the remote); run the instances serving this subtest with `-write-coalesce=false` (the binary default is `true` — with coalesce on the ordinary `POST` returns after staging and its marker is not on the remote yet); concurrently run a `POST /api/v1/locks/25 Tasks/race-<run>.md` (lock taker, future `lock_valid_until`, `lock_keys` `["task/race-<run>"]`) to instance A and an ordinary `POST /api/v1/files/25 Tasks/race-<run>.md` to instance B whose body carries a unique change marker and whose `lock_*` fields equal the disk/fetched copy (no lock fields). Assert the run ends with the lock taker's lock fields intact on the remote and the ordinary write's marker present in the remote file (if the ordinary write got `422` `LOCK_FIELDS_READONLY` because it carried changed lock fields, that is a test bug — the ordinary body must not change lock fields). Prove the test discriminates: temporarily remove the pre-race clone sync (the stale add/add variant) and observe the test fail with the marker absent from the remote; restore the sync and observe it pass. Record both runs in a comment above the test. Print one line per run.

2.5 `TestLockRace/Paused` — open question: the spec's decomposition names a `paused` scenario without defining it. This prompt interprets it as the coalesce pause: one instance runs with `-write-coalesce=true -write-coalesce-delay 10m -write-coalesce-max-delay 10m` (set max-delay too — the binary default is `120s`, which would flush the queued write before the 10-minute window); each of 20 runs queues an ordinary `POST /api/v1/files/25 Tasks/paused-<run>.md` (a `---` frontmatter block and a body carrying a unique `paused-<run>` marker; staged, not flushed), then takes and releases a lock on another task file through the lock endpoint; assert after each run that the lock take commit and the release commit are on the remote while that run's ordinary write is still absent. After the 20-run loop (not inside it — `SIGTERM` stops the instance), send `SIGTERM` once and wait for exit with a bounded deadline (e.g. 15 s; its shutdown flusher flushes pending writes within 10 s), then assert the remote carries all 20 ordinary-write markers and no lock fields remain on any released file. Print one line per run. Record the "paused" interpretation as a comment in `pkg/git/lock_race_test.go`, not in a PR description (the container cannot write PRs).

2.6 Counter assertion (AC16, in `SameTask` or a dedicated check inside the race test): read **both** instances' `/metrics` (HTTP) before and after one race run and sum the per-result deltas — reading instance A alone cannot see the winner's `won` when B won the race; parse the `git_rest_lock_attempts_total` series matching `cluster="<cluster>"` and `branch="<served>"` for the five `result` values (Prometheus text exposition orders labels alphabetically: `branch`, `cluster`, `result`; match by label name, not literal order); assert the summed increase equals the number of outcomes the run produced (one `won` for the `200` response, one `held` or `exhausted` for the `409`, plus one `rejected` per rejected push attempt and one `lost_reply` per lost-reply resolution observed). Count rejected push attempts independently of the metrics and without the pre-receive hook: the hook does not run for a push rejected on a stale old value, and its log also records accepted pushes from the seed clone and earlier runs. Use a `git` shim on both instances' `PATH` that logs every `push` invocation and its exit status (reset the log before the measured run), or count the loser clone's unreachable `git-rest: lock <path>` commits; `rejected` equals the failed push invocations and `lost_reply` equals the lost-reply resolutions observed (0 in `SameTask`). Print the per-result deltas.

## 3. Cost measurement (`TestLockCostMeasurement` in `pkg/git/lock_race_test.go` or `pkg/git/lock_cost_test.go`, plain `testing`)

3.1 Reuse `newLargeLiveFolderFixture` (prompt 3's `lock_index_test.go`, same package `git_test`) and `NewLockIndexTestHandle` (prompt 3's `pkg/git/export_test.go`). Run the first check (full read) and one incremental check after changing k files (create a second commit changing exactly 3 files and deleting 1, as in prompt 3 §5.2; define k as the changed-file count); print the files read and duration for both checks, e.g. `lock cost: full_read files=40496 duration=...; incremental files=k duration=...`. Assert the incremental files read ≤ files changed (plus at most one for the requested file) and never 40,496.

3.2 Build the 40,496-file fixture with `git fast-import` so each test that needs it builds its own copy in seconds; do not share it through a `sync.Once` package-level cache (a `t.TempDir()` fixture is removed by the first test's cleanup, and a package-level cache is test-only mutable state).

</requirements>

<constraints>
- This prompt adds tests only; no production behaviour changes. Test-only seams go in `pkg/git/export_test.go`. Do NOT edit `CHANGELOG.md`, `docs/`, `README.md`, `specs/` or any non-test file — the branch must merge into master without touching files the lock release changes.
- `TestLockRace` is a plain top-level `testing.T` test in `pkg/git` (the documented exception, like `coalesce_durability_test.go`) so `go test ./pkg/git -run TestLockRace` selects it; subtests are selectable with `-run 'TestLockRace/<Name>'`. The coding guide's `go-testing/no-testing-t-direct` rule is intentionally waived for this test and for `TestLockCostMeasurement` (selected by the verification's `-run 'TestLock'`) by the spec's Constraints; do not convert them to Ginkgo.
- Per-run and measurement lines are printed with `fmt.Printf` (required visible in non-`-v` `go test` output); this is a spec-mandated exception to `docs/dod.md`'s no-print rule.
- Keep every test/helper function within the linter budgets (`funlen` 80 lines / 50 statements, `gocognit` 20, `maintidx` 20) by extracting helpers (fixture, instance start, runOnce, assertLoser), as `claim_refs_test.go` does (its longest function is 60 lines).
- Each race subtest runs 20 iterations and prints one line per run.
- Every run of a race must record exactly one `200` and one `409`; the loser's lock commit is on no ref, reflog or remote.
- No new runtime dependency; tests may use only the standard library plus the existing Ginkgo/Gomega/Counterfeiter/Prometheus modules.
- Errors wrapped with `github.com/bborbe/errors`; logging with `log/slog` where tests log.
- Do NOT commit — dark-factory handles git.
- Existing tests must still pass; `make precommit` exits 0.
</constraints>

<verification>
Run from the repository root inside the container:

```
GOFLAGS=-buildvcs=false go test ./pkg/git -count=1 -run 'TestLockRace/SamePRKey'
GOFLAGS=-buildvcs=false go test ./pkg/git -count=1 -run 'TestLockRace'
GOFLAGS=-buildvcs=false go test ./pkg/git -count=1 -run 'TestLock'
make precommit
```

All must exit 0. Then every line must print `ok`:

```
grep -q 'func TestLockRace' pkg/git/lock_race_test.go && echo ok
grep -q 't.Run("SamePRKey"' pkg/git/lock_race_test.go && echo ok
grep -q 't.Run("SameTask"' pkg/git/lock_race_test.go && echo ok
grep -q 't.Run("LostReply"' pkg/git/lock_race_test.go && echo ok
grep -q 't.Run("ConcurrentOrdinaryWrite"' pkg/git/lock_race_test.go && echo ok
grep -q 't.Run("Paused"' pkg/git/lock_race_test.go && echo ok
grep -rq 'TestLockCostMeasurement\|lock cost:' pkg/git && echo ok
```
</verification>
