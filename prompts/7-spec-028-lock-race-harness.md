---
spec: ["028-lock-commit-path"]
status: draft
created: "2026-12-23T16:54:53Z"
---

# Lock race harness and 40,496-file cost measurement

<summary>
- A plain `TestLockRace` builds the git-rest binary and runs two instances, each serving its own clone of one bare remote, for 20 runs per scenario.
- Same-task and same-PR-key races yield exactly one 200 and one 409 every run; the loser's lock commit is on no ref, reflog or remote.
- A lost push reply is resolved by inspecting the remote (own id → 200, competing lock → 409, no lock fields → bounded retries); the test prints which branch was taken.
- A lock taker and an ordinary write racing on the same task file both land: the winner's lock fields stay intact and the ordinary change reaches the remote.
- A paused coalesce instance lets the lock commit land first and the queued ordinary write still reaches the remote afterwards.
- The race test reads the lock-attempt counter before and after a run and asserts it increased by exactly the number of outcomes observed.
- The 40,496-file live folder is measured and the files read and duration of one check are printed.
</summary>

<objective>
Implement the race harness and cost measurement of spec `028-lock-commit-path` (Suggested Decomposition row 7), covering AC2, AC3, AC4, AC5(d), AC8, AC11 measurement and AC16's race-run counter assertion. Test code only — no production changes.
</objective>

<context>
Read `docs/dod.md` for the project Definition of Done. There is no repo-root `CLAUDE.md` — conventions are restated in `<constraints>`.

Read before changing anything:

- `specs/in-progress/028-lock-commit-path.md` — AC2, AC3, AC4, AC5(d), AC8, AC11, AC16; Verification (container-executable `go test ./pkg/git -run 'TestLock'`, including `TestLockRace`); Suggested Decomposition row 7.
- `prompts/1-spec-028-lock-config-and-endpoints.md` — endpoints, status codes, error codes, the lost-reply git shim pattern, commit messages `git-rest: lock <path>` / `git-rest: release <path>`.
- `prompts/3-spec-028-lock-incremental-index.md` — `newLargeLiveFolderFixture` and `NewLockIndexTestHandle` (both in `package git_test`), reusable here.
- `prompts/5-spec-028-lock-push-metrics.md` — metric names and labels for the counter assertion.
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

1.2 Build the git-rest binary once per test binary (`sync.Once` or `TestMain`-style helper): `exec.Command("go", "build", "-o", <tmp>/git-rest, ".")` with `cmd.Dir` set to the repository root (`filepath.Abs("../..")` from the package directory; verify `go.mod` exists there). Fail the test if the build fails.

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
```

Pick a free port by listening on `127.0.0.1:0`, recording the port and closing the listener. Capture stdout/stderr to a buffer/file for diagnostics on failure. Poll `GET /healthz` until 200 (bounded, e.g. 10 s); on timeout fail and print the captured logs. Stop each instance with `cmd.Process.Kill()` and `cmd.Wait()` in a cleanup (`t.Cleanup`), so no process leaks.

1.4 Fixture helper: one bare remote (`git init --bare`), a seed clone with a `25 Tasks` folder and at least two task files (each with a `---` frontmatter block and a body), and two clones (one per instance) configured with `user.name`/`user.email`. The served branch is the branch the clones are on (e.g. `main`); the bare remote's HEAD points at it.

1.5 HTTP helper: `POST`/`DELETE`/`GET` against `http://127.0.0.1:<port>/api/v1/locks/<url-escaped path>` with a JSON body for take; decode the status code and body fields (`lock_id`, `lock_valid_until`, `head_sha`, `error.code`). Use `(&url.URL{Path: "/api/v1/locks/25 Tasks/<file>.md"}).String()` for paths with spaces.

1.6 Remote inspection helpers: `git -C <bare> rev-parse refs/heads/<branch>`, `git -C <bare> log --oneline <branch>`, `git -C <bare> show <branch>:<path>` (to read lock fields), `git -C <clone> rev-parse <branch>`, `git -C <clone> reflog show <branch>`, `git -C <clone> log <branch> --grep 'git-rest: lock'`. To find a rejected/loser commit SHA where needed, install a pre-receive hook that appends the proposed `<new>` SHA to a log file in the bare remote (paired with `git -C <bare> config core.hooksPath hooks`).

## 2. Subtests

2.1 `TestLockRace/SameTask` (AC3): for each of 20 runs, create a fresh task file in the bare remote (e.g. push `25 Tasks/race-<run>.md` from the seed clone so both instances fetch it) and send two concurrent `POST /api/v1/locks/25 Tasks/race-<run>.md` requests — one to instance A with `lock_id` `lock-a-<run>`, one to instance B with `lock_id` `lock-b-<run>`, both with a distinct `lock_keys` entry for that run (`task/race-<run>`) and a `lock_valid_until` in the future (e.g. `now + 10m` UTC RFC3339). Assert every run records exactly one `200` and one `409` (`LOCK_HELD` or `LOCK_CONFLICT`); the remote's task file carries the winner's `lock_id`; the loser's `lock_id` is absent from the remote and from the loser's branch; the loser's branch head equals its pre-run head, its reflog has no line naming a `git-rest: lock` commit, and the loser's `git log --grep 'git-rest: lock'` is empty. Print `run=N winner=A|B loser_status=409 ...`.

2.2 `TestLockRace/SamePRKey` (AC4): 20 runs; each run creates two different task files in the same live folder (`25 Tasks/pr-a-<run>.md`, `25 Tasks/pr-b-<run>.md`) both carrying the same `lock_keys` entry `["pr/owner/repo/<run>"]` (pushed to the remote by the seed clone before the requests); instance A takes the first file and instance B takes the second concurrently with distinct `lock_id`s. Every run yields one `200` and one `409`; only the winner's lock fields exist on the remote (the loser's task file has no lock fields). Print one line per run.

2.3 `TestLockRace/LostReply` (AC8): 20 runs, cycling the three cases (e.g. `run % 3`: own-landed, competing-lock-landed, no-lock-fields). Put a `git` shim script first on the instance's `PATH` (set the instance's `cmd.Env` to include `PATH=<shimDir>:<existing PATH>`): the shim passes every non-`push` invocation through to the real git (`exec <real git> "$@"`), and for a `push` invocation it runs a mode-specific action, then prints a timeout message (e.g. `fatal: the remote end hung up unexpectedly` / `connection timed out`) and exits non-zero, so git-rest sees a lost reply:
- own-landed: the shim runs the real push (so the commit lands), then reports the timeout; the endpoint must fetch, find its own `lock_id`, and return `200`.
- competing-lock-landed: the shim does not push the instance's commit; instead it triggers a competing lock push to the same task file from another writer (e.g. a third instance/clone, or a prebuilt commit pushed via `git -C <competingClone> push origin <commit>:refs/heads/<branch>`), then reports the timeout; the endpoint must fetch, see the other `lock_id`, and return `409` (`LOCK_HELD`).
- no-lock-fields: the shim performs no push and reports the timeout; the endpoint must fetch, see no lock fields, drop the commit and retry, bounded at 5 attempts (the shim logs each push invocation; assert the count ≤ 5 and the final status is `409` with `error.code` `LOCK_CONFLICT`).
Print which branch was taken for each run (`run=N branch=<own|competing|retry> status=<code>`).

2.4 `TestLockRace/ConcurrentOrdinaryWrite` (AC5(d)): 20 runs; each run creates a task file in the remote with a `---` frontmatter block and a body; concurrently run a `POST /api/v1/locks/25 Tasks/race-<run>.md` (lock taker, future `lock_valid_until`, `lock_keys` `["task/race-<run>"]`) and an ordinary `POST /api/v1/files/25 Tasks/race-<run>.md` whose body carries a unique change marker and whose `lock_*` fields equal the disk/fetched copy (no lock fields). Assert the run ends with the winner's lock fields intact on the remote and the ordinary write's marker present in the remote file (if the ordinary write got `422` `LOCK_FIELDS_READONLY` because it carried changed lock fields, that is a test bug — the ordinary body must not change lock fields). Print one line per run.

2.5 `TestLockRace/Paused` — open question: the spec's decomposition names a `paused` scenario without defining it. This prompt interprets it as the coalesce pause: one instance runs with `-write-coalesce=true -write-coalesce-delay 10m`; each of 20 runs queues an ordinary `POST /api/v1/files/<file>` (staged, not flushed), then takes and releases a lock on another task file through the lock endpoint; assert the lock take commit and the release commit are on the remote while the ordinary write is still absent; then send `SIGTERM` to the instance and wait for it to exit (its shutdown flusher flushes pending writes within 10s) and assert the remote now carries the ordinary write's marker and no lock fields remain on the released file. Print one line per run. If a reviewer reads "paused" differently, the open question is noted in the PR description.

2.6 Counter assertion (AC16, in `SameTask` or a dedicated check inside the race test): read instance A's `/metrics` (HTTP) before and after one race run; parse `git_rest_lock_attempts_total{cluster="<cluster>",branch="<served>",result="<r>"}` for the five results; assert the total increase equals the number of outcomes the run produced (one `won` for the `200` response, one `held` or `exhausted` for the `409`, plus one `rejected` per rejected push attempt recorded by the pre-receive hook log and one `lost_reply` per lost-reply resolution observed). Print the per-result deltas.

## 3. Cost measurement (`TestLockCostMeasurement` in `pkg/git/lock_race_test.go` or `pkg/git/lock_cost_test.go`, plain `testing`)

3.1 Reuse `newLargeLiveFolderFixture` and `NewLockIndexTestHandle` from prompt 3's `lock_index_test.go` (same package `git_test`). Run the first check (full read) and one incremental check after changing k files; print the files read and duration for both checks, e.g. `lock cost: full_read files=40496 duration=...; incremental files=k duration=...`. Assert the incremental files read ≤ files changed (plus at most one for the requested file) and never 40,496.

3.2 Keep the 40,496-file fixture build fast (`git fast-import` or equivalent) so the test suite stays within the precommit time budget; if the fixture is shared via a `sync.Once` package-level cache, make sure the tests remain independent.

</requirements>

<constraints>
- This prompt adds tests only; no production behaviour changes. Test-only seams go in `pkg/git/export_test.go`.
- `TestLockRace` is a plain top-level `testing.T` test in `pkg/git` (the documented exception, like `coalesce_durability_test.go`) so `go test ./pkg/git -run TestLockRace` selects it; subtests are selectable with `-run 'TestLockRace/<Name>'`.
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
grep -rq 'TestLockCostMeasurement\|lock cost:' pkg/git && echo ok
```
</verification>
