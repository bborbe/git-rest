---
status: draft
---

## Summary

- git-rest gains a lock path: one commit on the fetched head carrying the task file's `lock_*` frontmatter fields, pushed fast-forward and **never merged**. The remote ref update picks the winner; a rejected lock commit is dropped and the attempt re-checks from a fresh fetch.
- Three endpoints under `/api/v1/locks/`: take (`POST`), release (`DELETE`, by the holder's `lock_id`), and read (`GET`, a real fetch of the served branch then a read at the fetched head, failing closed on fetch error).
- The lock path is off by default (`--lock-enabled=false`): the lock endpoints answer `404` and no lock code path runs; existing file CRUD and claim-ref endpoints are unchanged. The only change visible without enabling it is additive observability — the four-part push metric records for every push.
- A lock commit is its own commit and goes ahead of the coalesced ordinary-write queue; each lock attempt is cheap — the live-lock check reads only files changed between the last checked head and the fetched head, not the 40,496 files in the live folder.
- Every push is measured in four parts — wait for the repository lock, git run time, bytes sent, GitHub reply — with `cluster` and `branch` labels.

## Problem

Today git-rest merges a rejected push automatically: `pushWithRetry` → `retryPush` fetches and merges, and `pullMergeAndPush` merges upstream before pushing (`pkg/git/git.go`). A lock that lives in the task file's frontmatter cannot use that path: two clusters could each merge their own lock commit and both keep a lock. The approved lock design (2026-12-23, points 1, 2, 4, 5, 6, 7 and 11; its contract is written into this repo as `docs/locks.md` by prompt 1) makes the remote branch tip the referee — only one commit can win the ref update — so git-rest needs a push path that never merges, drops a rejected commit, and answers a conflict to the caller. Existing claim-ref endpoints and the ordinary write path stay unchanged until the migration, because the executors still use them. The `--lock-enabled` flag has a named consumer: the migration (design point 9) deploys the binary with the flag off and enables it only together with the new executors, so shipping the binary changes nothing on its own.

## Goal

With `--lock-enabled=true`, a caller can take a lock on a task file, release it by its own `lock_id`, and read the lock at the fetched remote head over HTTP. A lock commit is one commit whose parent is the fetched remote head, pushed without force; of two racing writers exactly one wins; the loser leaves no lock commit in any history; an ordinary write never changes a lock; a lock request is served ahead of queued ordinary writes; and a live-lock check on a 40,496-file folder reads only what changed since the last check.

## Non-goals

- vault-api, agent-task-controller and agent-task-executor changes (later build tasks of the design).
- The migration from claim refs and removing `refs/claims`.
- Archiving finished pages.
- Changing the claim-ref endpoints (`/api/v1/refs/...`) or the file CRUD endpoints (`/api/v1/files/...`) beyond the lock-field guard.
- Refusing an ordinary `DELETE` of a locked task file (the delete path stays unchanged).
- Any deploy to a cluster.

## Assumptions

- The served repository has a remote `origin` and a served branch. The served branch is the branch git-rest serves and pushes (resolved from the repository's current branch, e.g. `master`; the design text calls it `main`). A repository without a remote keeps today's local-only behaviour for ordinary writes; the lock endpoints answer `503` because there is no remote to fetch or push.
- Task files live directly in their folder: the live folder is the directory of the requested task path, and its direct `*.md` children are the live task files. Archive subfolders hold no live locks.
- git-rest runs at a 2-CPU limit on nuke prod; a lock attempt must be cheap and must not wait behind ordinary writes.
- The skew margin S is 2 minutes (a constant, not a flag). A taker treats a lock as expired only when `lock_valid_until + S < now` on its own clock; a lock is live while `lock_valid_until + S > now`.
- The four-part push metric covers every push (ordinary and lock) because both go through the same push helper.

## Acceptance Criteria

- [ ] **AC1 — Take is one commit on the fetched head, pushed without force; a rejected push is dropped and answered `409`.** Evidence: an integration test against a temp bare remote and a local clone: a `POST /api/v1/locks/<task>` returns `200`, the remote head advances by exactly one commit whose parent is the previously fetched head and which carries the five `lock_*` fields; a repeat of the same request while its lock is live returns `200` with `head_sha` equal to the fetched remote head and advances the remote head by no commit; with a pre-receive hook on the remote rejecting the push, the endpoint returns `409`, the remote head is unchanged, and the local served branch head is unchanged. No code path merges a rejected lock commit.
- [ ] **AC2 — A rejected lock commit appears in no history.** Evidence: after the rejection above, `git -C <clone> rev-parse <branch>` equals the pre-attempt head, `git -C <clone> reflog show <branch>` has no line naming the rejected commit SHA, and `git -C <remote> cat-file -e <sha>` fails; a fresh clone of the remote shows the winner's lock only. (An unreachable local object that no ref or reflog entry names satisfies this — the test asserts ref and reflog absence, not object-store absence.)
- [ ] **AC3 — Two git-rest instances on one remote show exactly one winner in 20 of 20 runs.** Evidence: a Go test (`go test ./pkg/git -run TestLockRace`) builds git-rest and starts two instances, each serving its own clone of one bare remote; for 20 runs it has both `POST /api/v1/locks/<same task>` concurrently with distinct `lock_id`s; every run records exactly one `200` and one `409`, the remote carries the winner's `lock_id`, the loser's `lock_id` is absent from the remote and the loser's branch, and the loser's lock commit is on no ref, reflog or the remote. The test prints one line per run (`run=N winner=<role> loser_status=409 ...`).
- [ ] **AC4 — Two locks with the same pull-request key exclude each other, 20 of 20.** Evidence: same test, two different task files carrying the same `pr/<owner>/<repo>/<number>` key in `lock_keys`; every run yields one `200` and one `409`, and only the winner's lock fields exist on the remote.
- [ ] **AC5 — An ordinary write at the same time does not overwrite a lock.** Evidence: (a) a `POST /api/v1/files/<task>` that sets, changes or removes any `lock_*` field returns `422` and leaves the file unchanged; (b) a write that keeps the existing `lock_*` fields byte-identical succeeds; (c) a merge conflict where both sides changed `lock_*` fields resolves to the remote side's `lock_*` fields verbatim (never a union of `lock_keys`); (d) a 20-run concurrent case: a lock taker and an ordinary write on the same task file race; every run ends with the winner's lock fields intact on the remote.
- [ ] **AC6 — The read endpoint really fetches the remote and fails closed on a fetch error.** Evidence: `GET /api/v1/locks/<task>` runs `git fetch origin <served-branch>` bounded by `--lock-fetch-timeout` (default 5 s) and reads the task file at the fetched remote head (`git show origin/<served-branch>:<path>`), returning `lock_id`, `lock_valid_until` and `head_sha`; a test where another writer pushes a new lock to the remote (not yet pulled locally) shows the read returning the new `lock_id`; a test against an unreachable remote returns `503` with an error and no lock data.
- [ ] **AC7 — Release works by the holder's lock id.** Evidence: `DELETE /api/v1/locks/<task>?lock_id=<id>` with the current lock's id returns `200`, the remote head advances by one commit that removes the five `lock_*` keys (no empty `lock_*` lines remain) and leaves the rest of the file byte-identical; a release with a wrong `lock_id` returns `409` and changes nothing; a release with no `lock_id` returns `400`.
- [ ] **AC8 — A lost push reply is resolved by looking for the own lock id on the remote.** Evidence: with a git shim that lets the push land on the remote and then reports a timeout to git-rest, `POST /api/v1/locks/<task>` fetches the task file and returns `200` when the remote carries its own `lock_id`; when another writer's lock landed instead it returns `409`; when the task file carries no lock fields it re-checks and retries (bounded, at most 5 attempts). The test prints which branch was taken for each of the three cases.
- [ ] **AC9 — Lock commits go before ordinary writes.** Evidence: with `--write-coalesce=true` and a long `--write-coalesce-delay` (e.g. `10m`), queue an ordinary write and then take a lock: the lock commit is on the remote before the ordinary write's flush window elapses; with an ordinary-write flush waiting for the repository mutex and a lock request arriving, the lock commit is pushed before the queued ordinary write. A lock commit is never batched with ordinary writes.
- [ ] **AC10 — Every push is measured in four parts.** Evidence: after one push against the test remote, `/metrics` carries four separate series — wait for the repository lock (seconds), git run time (seconds), bytes sent (pack size), GitHub reply (seconds) — each with `cluster` and `branch` labels, all non-zero; lock-wait plus git-run equals the observed total push duration (measured from the moment the push asks for the repository lock to the moment the `git push` subprocess returns); the reply series is the sub-interval of git run from the request reaching GitHub to the ref-update answer; a test that holds the repository mutex while a push runs shows the lock-wait series rising while the other three stay unchanged. The four values for one push are printed by the test and quoted in the PR body and the task's `# Results`.
- [ ] **AC11 — The live-lock check reads only what changed since the last check.** Evidence: a test on a fixture folder of 40,496 files asserts the index-maintenance files read per check are at most the files changed between the last checked head and the fetched head (not 40,496; the requested task file itself may be read once in addition), and that a full read happens only at the first check or when the old head is gone; a test shows a lock pushed by another instance is seen at the next check; the measured files read and duration of one check on the 40,496-file folder are printed by the test and quoted in the PR body and the task's `# Results`.
- [ ] **AC12 — Existing endpoints and claim refs keep working; the new path is off by default.** Evidence: with default flags (`--lock-enabled=false`) `/api/v1/locks/...` returns `404` and no lock handler is registered, and the existing claim-ref and file CRUD test suites pass unchanged; no ordinary write without `lock_*` fields changes behaviour (the four-part push metric records for every push — additive observability only); `for t in lock_cluster lock_job lock_id lock_valid_until lock_keys LOCK_HELD LOCK_CONFLICT LOCK_ID_MISMATCH LOCK_FIELDS_READONLY /api/v1/locks; do grep -q "$t" docs/locks.md || exit 1; done` exits 0; `grep -c '/api/v1/locks' docs/api.md` returns ≥ 3.
- [ ] **AC13 — `make precommit` exits 0.**
- [ ] **AC14 — `CHANGELOG.md` gains a `## Unreleased` section carrying the entry.** `origin/master` carries no `## Unreleased` heading — the release bot renames it to `## vX.Y.Z` and does not re-add it — so the heading must be created, not merely appended to. Evidence: `awk '/^## Unreleased/{f=1;next} /^## v/{f=0} f && /lock commit|lock path|lock endpoint/' CHANGELOG.md` returns ≥ 1 line.

## Verification

### Container-executable (runs inside the YOLO container at prompt time)

- `make precommit`
- `go test ./pkg/git -run 'TestLock'` (the plain top-level lock tests, including `TestLockRace`)
- `go test ./pkg/git -ginkgo.focus 'Lock'`
- `go test ./pkg/handler -ginkgo.focus 'Lock'`

### Operator-executable (host, after merge — rung 1 per `docs/verifying-specs.md`)

- Build a fresh binary (`go build -o /tmp/git-rest-verify .`), init a temp bare remote + clone, start the binary with `-lock-enabled=true` (single-dash flag style), and `curl` the take, read and release endpoints against the temp repo; assert the remote `git log` shows one commit per lock action and the status codes in Desired Behavior.
- Rung 2 (dev) and rung 3 (prod) are **out of scope for this task** — no cluster deploy (see Non-goals); the new path is off by default so no deploy is needed to ship it safely.

## Desired Behavior

1. **Lock fields.** The lock fields in the task file's frontmatter are `lock_cluster`, `lock_job`, `lock_id`, `lock_valid_until` (quoted RFC3339) and `lock_keys` (list of strings). A lock commit changes only these five fields; the rest of the file (body, other frontmatter keys and their order) stays byte-identical. The lock commit is one commit whose parent is the fetched remote head.
2. **Take — `POST /api/v1/locks/{path}`.** Body JSON: `{"lock_cluster": "...", "lock_job": "...", "lock_id": "...", "lock_valid_until": "<RFC3339>", "lock_keys": ["task/...", ...]}`; all five required (`lock_id` non-empty, `lock_valid_until` valid RFC3339 in the future, `lock_keys` non-empty). One attempt: fetch the served branch from `origin` (bounded by `--lock-fetch-timeout`), check the fetched snapshot, commit the five fields on the fetched head, push without force. The check: the task file has no live lock — or its live lock carries this request's `lock_id`, in which case return `200` with `head_sha` = the fetched remote head and write no new commit (idempotent retry) — and no other live task file in the live folder holds a live lock with any key in the requested `lock_keys`. A live lock is `lock_id` present and `lock_valid_until + S > now` on git-rest's clock, S = 2 minutes. A rejected push (`non-fast-forward`, `cannot lock ref`) drops the commit and starts the attempt again with a fresh fetch; at most 5 attempts with the existing `pushBackoff` jitter (100 ms base doubling, 0–100% jitter). Status: `200` with `{"lock_id","lock_valid_until","head_sha"}` (head = the lock commit on the remote, or the fetched remote head on the idempotent path); `409` when a live lock blocks — body `{"error":{"code":"LOCK_HELD","message":"..."},"lock_id":"...","lock_valid_until":"...","lock_keys":["..."]}` — or the attempts are exhausted (`error.code` `LOCK_CONFLICT`); `400` invalid body or path; `404` task file absent at the fetched head; `503` fetch or push failed for a non-rejection reason and the outcome could not be resolved.
3. **Lost push reply.** When a push fails with anything that is not a definite rejection (timeout, connection reset, EOF, killed), the client does not know whether the commit landed: it fetches the served branch from `origin`, reads the task file at `origin/<served-branch>:<path>` and looks for its own `lock_id` — own id present → the lock was taken, `200`; another `lock_id` present → lost, drop the commit and re-check (the other lock may block → `409`); no lock fields → the commit did not land, drop and retry within the attempt bound. It never assumes success and never assumes failure.
4. **Release — `DELETE /api/v1/locks/{path}?lock_id=<id>`.** Requires the fetched task file's `lock_id` to equal the query `lock_id`; removes the five `lock_*` keys (no empty `lock_*` lines remain); one commit on the fetched head, pushed without force, with the same drop-on-rejection, lost-reply and bounded-retry rule as take. Status: `200` with `{"head_sha"}`; `409` when the `lock_id` does not match (`error.code` `LOCK_ID_MISMATCH`) or the attempts are exhausted (`LOCK_CONFLICT`); `400` when `lock_id` is missing or the path is invalid; `404` file absent; `503` fetch/push failure.
5. **Read — `GET /api/v1/locks/{path}`.** Runs `git fetch origin <served-branch>` bounded by `--lock-fetch-timeout` (default 5 s), reads the task file at the fetched remote head with `git show origin/<served-branch>:<path>`, and returns `200` with `{"lock_id","lock_valid_until","head_sha"}` — empty `lock_id` and `lock_valid_until` when the file has no lock fields; `head_sha` is the fetched remote head. A fetch error returns `503` with an error and no lock data (fail closed). `404` when the file is absent at the fetched head; `400` invalid path. The read returns only the three fields — never file contents.
6. **Other writers must not change a lock.** The ordinary file write path refuses (`422`, `error.code` `LOCK_FIELDS_READONLY`) a write that sets, changes or removes any `lock_*` field relative to the file on disk, and allows a write that keeps the existing `lock_*` fields byte-identical. The merge conflict resolver keeps the remote side's `lock_*` fields verbatim in the merged task file — never a union of `lock_keys`, never a merge of two lock states — whichever resolver ran: for the vault-api merge resolver, git-rest post-processes the returned merged content to restore the remote side's `lock_*` fields verbatim. The ordinary `DELETE` path is unchanged.
7. **Fairness.** A lock commit is its own commit and is never batched into the coalesced pending-write flush. A lock request does not wait for the coalesce window. When a lock request and an ordinary-write flush are both waiting for the repository mutex, the lock request is served first.
8. **Cost and live-lock index.** git-rest keeps live locks in memory per live folder. The index is built by a full read of the live folder at the first check or when the old checked head is gone (unknown to the repo, or not an ancestor of the fetched head); every other check updates it from the files changed between the last checked head and the fetched head (`git diff --name-only <last> <fetched>`), reading only those files. Index-maintenance files read per check ≤ files changed between the two heads (the requested task file itself may be read once in addition). A lock pushed by another instance is seen at the next check.
9. **Off by default and configuration.** `--lock-enabled` (env `LOCK_ENABLED`, default `false`): when false, `/api/v1/locks/*` returns `404` and no lock code path runs; its consumer is the migration (design point 9), which deploys with the flag off and enables it with the new executors. New flags: `--lock-fetch-timeout` (`LOCK_FETCH_TIMEOUT`, default `5s`, the bounded fetch of design point 4) and `--cluster` (`CLUSTER`, default `unknown`, the `cluster` label of design point 11). The lock endpoints sit behind the same gateway-secret middleware as `/api/v1/*`. Prompt 1 writes `docs/locks.md` (lock fields, endpoint contract with request/response bodies and status codes, S = 2 minutes, four-part push metric names), lists the three endpoints in `docs/api.md`, adds the new flags to the `README.md` configuration table, and adds the four push-metric series to the `docs/deployment.md` metrics table.
10. **Push measurement.** Every push records four separate series with labels `cluster` (from `--cluster`) and `branch` (the branch being pushed): wait for the repository lock (time blocked on the repository mutex before the push starts, seconds), git run time (duration of the `git push` subprocess, seconds), bytes sent (size of the pushed pack, bytes), and GitHub reply (time from the request reaching GitHub to the ref-update answer, seconds — a sub-interval of git run, observed from git's push trace/progress output). Lock-wait plus git-run equals the observed total push duration (measured from the moment the push asks for the repository lock to the moment the `git push` subprocess returns); the four per-part values name the slow part.

## Constraints

- Existing endpoints `/api/v1/files/*` and `/api/v1/refs/*` behave exactly as today; the claim-ref endpoints are untouched.
- The lock push never uses `--force` and never merges; the pushed ref is the served branch only.
- A rejected or dropped lock attempt leaves the served branch head, the reflog and the working tree unchanged — the rejected commit is unreachable from any ref.
- Errors are the repo's structured JSON `{"error":{"code":"...","message":"..."}}` via `libhttp` (`SendJSONResponse`, `WrapWithCode`, `WrapWithStatusCode`); errors are wrapped with `github.com/bborbe/errors`; logging uses `log/slog`; timestamps come from the injected `libtime` getter; new Prometheus series are pre-initialised in `init()`; Interface → Constructor → Struct → Method.
- Path validation matches the files endpoints (reject empty, absolute, `..`, `.git`).
- New unit and integration tests use Ginkgo v2 / Gomega with Counterfeiter mocks (`docs/dod.md`); the two-instance race test is a plain top-level `TestLockRace` in `pkg/git` (an accepted exception, like `coalesce_durability_test.go`) so `go test ./pkg/git -run TestLockRace` selects it.
- No new runtime dependency.

## Failure Modes

| Trigger | Expected behaviour | Detection | Concurrency | Recovery | Reversibility |
|---|---|---|---|---|---|
| Push rejected (`non-fast-forward`, `cannot lock ref`) | lock commit dropped; re-fetch, re-check; ≤ 5 attempts | WARN log per rejected attempt; `409` at the caller | another writer moved the branch first | after attempts exhausted → `409`; caller returns to the pool and the next attempt starts at fetch | reversible — no ref or reflog changed |
| Push reply lost (timeout, reset, EOF, killed) | fetch and inspect own `lock_id`: own → `200`, other → lost, none → retry | WARN log naming the lost-reply branch taken | a concurrent writer may have won the same ref | never assumes success or failure; retry bounded | reversible — commit dropped unless it landed |
| Process killed after the local commit, before the push | no ref or reflog names the commit; lock not on the remote; the caller retries | log ends mid-attempt; no lock on remote | n/a | retry; lock expires at `lock_valid_until` | reversible |
| Process killed after the push landed, before the reply | next attempt finds its own `lock_id` on the remote → `200` | own `lock_id` present at the fetched head | n/a | idempotent `200`, no new commit | n/a |
| Two lock requests in the same instance | both serialize on the repository mutex; the first commits, the second re-checks and sees the first's live lock → `409` | response body (`LOCK_HELD`) | same-instance race | loser returns to the pool | reversible |
| Lock request while a pull/merge runs | the lock waits for the repository mutex, then re-fetches and checks; an ordinary merge never combines two lock states | WARN log if the lock re-checks after a merge | lock vs pull/merge | next attempt starts at fetch | reversible |
| GitHub rate limiting / throttling on push | push fails; treated as a non-rejection (lost reply) unless git reports a definite rejection | WARN log with git's error text | n/a | fetch and inspect own `lock_id`; bounded retries | reversible |
| Two instances race for the same task or PR key | remote ref update picks one; winner `200`, loser `409` | loser's `409`; race test prints per-run line | cross-instance race | loser drops its commit, leaves no lock | reversible |
| Another writer holds a live lock | `409` with `error.code=LOCK_HELD` naming blocking `lock_id`, `lock_valid_until`, `lock_keys` | response body | n/a | caller returns to the pool | n/a |
| Fetch fails (timeout, unreachable remote) | `503`, no lock data; take/release fails closed | `503` response; WARN log | n/a | retry later; nothing written | n/a |
| Task file absent at the fetched head | `404` | response | n/a | caller handles the missing file | n/a |
| Ordinary write changes `lock_*` fields | `422` with `error.code=LOCK_FIELDS_READONLY`, file unchanged | response | n/a | caller uses the lock endpoint | file untouched |
| Merge conflict over lock fields | remote side's `lock_*` kept verbatim | merged file content | ordinary write vs lock | no union; lock survives the ordinary write | reversible |
| Lock expired (`lock_valid_until + S < now`) | next taker wins | next take returns `200` | clock skew absorbed by S | after expiry the lock is free | n/a |
| Clock skew between clusters | holder acts only while `lock_valid_until > now + S`; taker takes only when `lock_valid_until + S < now` | lock expiry disagreement; cluster clock-offset alert above S/2 | cross-cluster | NTP corrects the offset; the cluster clock-offset alert clears; S = 2 minutes absorbs skew up to S | n/a |
| Old checked head gone or history rewritten | full read of the live folder on the next check | log line naming the full read | n/a | INFO log `lock index rebuilt`; the next check reads the full live folder | n/a |
| Memory growth of the in-memory index | bounded by the number of live task files carrying lock fields; full read only at start / old head gone | process memory metric; the 40,496-file full-read cost quoted | n/a | restart rebuilds the index (INFO log `lock index rebuilt`) | n/a |
| Lock field format drift (unknown `lock_*` key) | the check ignores unknown keys and treats the file's lock as live if `lock_id` + `lock_valid_until` are present | WARN log naming the unknown key | n/a | fix the reader; fields stay remote-authoritative | reversible |
| Repository has no remote | lock endpoints `503` | response | n/a | ordinary local-only behaviour unchanged | n/a |
| Lock disabled (default) | `/api/v1/locks/*` → `404` | response | n/a | production unchanged | n/a |
| Live folder has 40,496 files | files read per check ≤ files changed; full read only at first check / old head gone | measured files read and duration printed by the test | n/a | cost quoted in the PR body | n/a |

## Security / Abuse Cases

- The path is validated like the files endpoints; no path traversal and no `.git` access.
- Only the lock path writes `lock_*`: the ordinary write path refuses changes (`422`) and the conflict resolver keeps the remote side's fields.
- `lock_id` is the fence: release requires the matching `lock_id`; a wrong or missing id is refused.
- The lock push never forces and never writes any ref other than the served branch.
- The read endpoint returns only `lock_id`, `lock_valid_until` and `head_sha` — never file contents.
- The gateway-secret middleware applies to `/api/v1/locks/*`; the request body is a small JSON object with the same body-size limit as the files endpoints.

## Suggested Decomposition

| # | Prompt focus | Covers DBs | Covers ACs | Depends on |
|---|---|---|---|---|
| 1 | Config flags (off by default), lock-field model, take/release/read endpoints with drop-on-rejection, lost-reply resolution, bounded retries, `docs/locks.md`, `docs/api.md`, `README.md` flags table, `docs/deployment.md` metrics table, CHANGELOG `## Unreleased` entry | 1, 2, 3, 4, 5, 9 | 1, 6, 7, 8, 12, 14 | — |
| 2 | Ordinary-write lock-field guard (`422`) and conflict-resolver remote-wins | 6 | 5 (a–c) | — |
| 3 | Incremental live-lock index (files read ≤ files changed; full read at start / old head gone) | 8 | 11 (count assertion) | 1 |
| 4 | Priority lane: lock ahead of the ordinary-write queue and repository mutex; lock never batched | 7 | 9 | 1 |
| 5 | Four-part push metric with `cluster` and `branch` labels | 10 | 10 | 1 |
| 6 | Race harness Go test (same task, same PR key, lost reply, concurrent ordinary write, paused) 20 runs each, plus the 40,496-file cost measurement | — | 2, 3, 4, 5 (d), 11 (measurement) | 1–5 |

AC 13 (`make precommit` exits 0) is the verification of every prompt. Each AC appears in at least one row; sub-parts of an AC live in the row that owns that sub-part.

## Alternatives Considered

The design assessed and rejected one elected Git writer with a queue: it makes prod and sun depend on each other (each must work while the other is off) and adds a network hop to every lock. The remote ref update is the arbiter instead, with git-rest's own repository mutex serialising pushes inside a cluster.

## Do-Nothing Option

Every rejected push keeps being merged automatically, so a lock commit cannot go through git-rest without a second cluster's lock commit surviving; the task-file lock design cannot start, the claim-ref storage stays, and the slow-push/lease-loss problem (goal "PR Reviews Start Within Minutes Because Each Task File Carries Its Own Lock", SC2) remains. No push is measured in parts, so the slow part stays unnamed.
