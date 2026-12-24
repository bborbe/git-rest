---
status: completed
spec: [028-lock-commit-path]
summary: Implemented tolerant sibling lock scan, mutex-free per-request ReadLock refs, per-attempt repository mutex/backoff/clock handling, and lock response status/phase/lock_job fields with tests and CHANGELOG entry.
execution_id: 157bed2e-a848-5d87-b16b-181fbb7b742c-exec-118-spec-028-lock-fixes
dark-factory-version: dev
created: "2026-12-23T21:21:00Z"
queued: "2026-12-24T08:14:01Z"
started: "2026-12-24T08:26:11Z"
completed: "2026-12-24T09:02:22Z"
---

# Lock path fixes: tolerant sibling scan, mutex-free read, per-attempt backoff release

<summary>
- A sibling task page whose frontmatter cannot be parsed no longer blocks every lock in the folder: pages without lock lines are skipped, a page with a lock id counts as a live lock for its own keys.
- The lock read endpoint answers while a push or pull holds the repository lock: it fetches the branch into a private ref and reads the file at the fetched commit.
- A lock take or release holds the repository lock only for one attempt; the wait between attempts happens outside it, so ordinary writes are not stopped across the retry window.
- Each attempt re-reads the clock; a lock whose validity has passed during retries ends with a conflict.
- The lock read never writes shared git refs or the working tree.
- Take answers carry the task file's `status` and `phase` at the fetched head; read answers add `lock_job`, `status` and `phase` from the same fetched commit.
</summary>

<objective>
Fix the prompt-1 lock path (commit 31d8a5e) per the spec changes in Desired Behaviour 2, 5, 7 and 8 of spec `028-lock-commit-path`: tolerant live-lock scan of unreadable sibling pages, a mutex-free ReadLock, per-attempt repository-mutex release, and a per-attempt clock with a 409 when the wanted `lock_valid_until` has passed.
</objective>

<context>
Read `docs/dod.md` for the project Definition of Done. There is no repo-root `CLAUDE.md` — conventions are restated in `<constraints>`.

Read before changing anything:

- `specs/in-progress/028-lock-commit-path.md` — Desired Behaviour 2, 5, 7, 8; Failure Modes rows "Read while a push or pull holds the repository mutex", "Sibling task page with unreadable frontmatter", "Lock field format drift (unknown `lock_*` key)"; Constraints.
- `pkg/git/locks.go` — `parseLockFields`, `frontmatterLineBounds`, `lockFieldKeyOf`, `isLockFieldContinuation`, `isLockLive`, `liveLocksInFolder`, `checkTakeBlockers`, `TakeLock`, `takeLockAttempts`, `takeLockAttempt`, `ReleaseLock`, `releaseLockAttempts`, `releaseLockAttempt`, `ReadLock`, `fetchServedBranch`, `showFileAt`, `validateLockRequest`, `now`, `lockWithContextContended`.
- `pkg/git/git.go` — `lockWithContext`, `runCmdOutput`, `runCmdOutputEnv`, `runCmdRaw`, `currentDateTimeGetter`, `repoPath`.
- `pkg/git/locks_test.go`, `pkg/git/locks_internal_test.go` — existing lock tests.
- `pkg/git/claim_refs_test.go` — `installClaimPreReceiveHook`, `installSlowClaimPreReceiveHook`, `newClaimFixture`, `mustGit`.
- `pkg/git/export_test.go` — test-only export precedent.
- `prompts/1-spec-028-lock-config-and-endpoints.md` (now `prompts/completed/117-spec-028-lock-config-and-endpoints.md`) — the lock contract this fixes.

Coding guides (in-container paths):

- `/home/node/.claude/plugins/marketplaces/coding/docs/go-error-wrapping-guide.md`
- `/home/node/.claude/plugins/marketplaces/coding/docs/go-testing-guide.md`
- `/home/node/.claude/plugins/marketplaces/coding/docs/go-concurrency-patterns.md`
- `/home/node/.claude/plugins/marketplaces/coding/docs/go-time-injection.md`
</context>

<requirements>

## 1. Tolerant sibling scan (`pkg/git/locks.go`)

1.1 Add a line-by-line fallback parser for a task page whose frontmatter YAML cannot be parsed: `parseLockFieldsLenient(content []byte) (fields LockFields, hasFrontmatter, hasLockIDLine bool)` that reads the five lock fields and `status`/`phase` (§4.3) from the frontmatter lines using the existing line helpers (`frontmatterLineBounds`, `lockFieldKeyOf`, `isLockFieldContinuation`):

- `lock_cluster`, `lock_job`, `lock_id`, `lock_valid_until`: the scalar value on the `key: value` line, YAML-unquoted (strip surrounding single/double quotes; unescape via `yaml.Unmarshal` on the scalar value or a small unquote helper).
- `lock_keys`: both a flow sequence (`lock_keys: ["a", "b"]`) and a block list (`lock_keys:` followed by `- item` continuation lines) parsed into strings; empty when neither is readable.
- Returns whether the frontmatter block exists (`frontmatterLineBounds`) and whether a `lock_id:` line is present at all (`hasLockIDLine`), independent of whether its value is readable — an empty or garbled `lock_id:` value still sets `hasLockIDLine = true` (fail closed).

1.2 `liveLocksInFolder` must not fail on a sibling whose `parseLockFields` returns an error. On a parse error, use the lenient parser and apply the rule:

- `hasLockIDLine == false` (including a page with no `lock_` line at all, or one carrying only `lock_cluster`/`lock_job`) → the sibling holds no lock; skip it; count it in a per-check skipped count and log ONE `slog.WarnContext` per head — message `git-rest: unreadable task pages without lock fields skipped`, fields `folder`, `head`, `count` — never one log per take. Keep the last logged head on the `git` struct (mutex-guarded, e.g. `lastSkipWarnHead`) so repeated takes at the same head log once and a new head logs again.
- `hasLockIDLine == true` (branch on the flag, never on `fields.LockID != ""`) → treat the page as holding a live lock (fail closed: `isLockLive` semantics with its leniently parsed `lock_valid_until`; unparseable or missing validity → live) with its leniently parsed `lock_keys`. It blocks a take only when the requested `lock_keys` intersect its `lock_keys`.
- When the `lock_id` page's `lock_keys` could not be read (empty) → it never blocks a take of any other page; a take whose path equals that sibling's path is refused by the requested-page parse (422 `MISSING_FRONTMATTER`, next bullet) before the folder scan runs. When the folder scan encounters such a sibling, log a `slog.WarnContext` naming the sibling path (message `git-rest: sibling page with unreadable lock keys blocks only itself`, field `path`) — same dedup as the skip warning.
- The requested page itself: `TakeLock`, `ReleaseLock` and `ReadLock` keep using `parseLockFields` directly; an unreadable requested page still returns `ErrMissingFrontmatter` → 422 `MISSING_FRONTMATTER` (unchanged).

1.3 Tests (`pkg/git/locks_test.go`, plain `testing`, names `TestLock...`):

- A folder with 3 broken sibling pages (invalid YAML frontmatter) without `lock_` lines does not stop a take (the take succeeds).
- A broken sibling with a readable live lock (a `lock_id` line and `lock_keys` lines) on the same PR key blocks a colliding take (`*LockHeldError`).
- A broken sibling with a `lock_id` line but unreadable keys does not block a take of another page (that take succeeds and its WARN log names the sibling path); a take of that broken page itself returns `ErrMissingFrontmatter` (422), not a lock-held error.
- `parseLockFieldsLenient` table test (in `pkg/git/locks_internal_test.go` or via an `export_test.go` alias): quoted and unquoted scalars, flow sequence, block list, CRLF lines, an unknown `lock_*` key ignored, `status`/`phase` read, no `lock_` line → empty fields with `hasLockIDLine == false`, `lock_id: ""`, a bare `lock_id:` line and `lock_id:` with a garbled value → `hasLockIDLine == true`, no frontmatter → `hasFrontmatter == false`.
- The skip warning is logged once per head, not once per take: capture `slog` output (e.g. `slog.SetDefault` with a handler writing to a buffer, restore in `t.Cleanup`); use a pre-receive hook that rejects the pushes (or takes blocked by a live sibling lock) so both takes observe the same fetched head, and assert exactly one skip log line.

## 2. Mutex-free ReadLock (`pkg/git/locks.go`)

2.1 `ReadLock` must not call `g.lockWithContext`, `g.mu.Lock`, `g.lockWithContextContended` or any other repository-mutex acquisition, and must not serialize reads against each other. It fetches the served branch into a ref unique to this call and reads at that commit:

- Pick a per-call id (`<id>`, e.g. 16 random hex chars from `crypto/rand`, or pid + an atomic counter) and use the ref `refs/git-rest/lock-read/<id>`: `git fetch --no-write-fetch-head origin +<served-branch>:refs/git-rest/lock-read/<id>` (the `+` force-updates the private ref after a force-push; run via `runCmdOutput` on `context.WithTimeout(ctx, g.lockFetchTimeoutOrDefault().Duration())`); a fetch error logs `slog.WarnContext(ctx, "git-rest: lock fetch failed", "branch", branch, "error", err.Error())` and wraps `ErrLockUnavailable` (503). Parallel reads use different refs, so none fails with `cannot lock ref`.
- `head` = `git rev-parse refs/git-rest/lock-read/<id>` (a rev-parse failure wraps `ErrLockUnavailable`); call `g.recordRemoteHead(head)` after the fetch succeeds so `lastKnownRemoteHead` advances (spec Assumption "Last fetched remote head" and the existing `TestLockLastKnownRemoteHeadFollowsFetchAndPush` assert this — do NOT keep the old `fetchServedBranch` call, which writes `refs/remotes/origin/*`); content = `git show <head>:<path>` using the rev-parse'd `head` SHA (not the ref name) — the ref is private to this call, so no mutex is needed and `head_sha` and the content always come from the same commit; absent → `ErrNotFound` (404); other show failure wraps `ErrLockUnavailable`.
- It does not write `refs/remotes/origin/*`, `FETCH_HEAD`, `refs/heads/*`, the working tree or the local branch. A lock pushed by another clone is visible at the next read.
- After `show` returns (success or failure) delete the ref: `git update-ref -d refs/git-rest/lock-read/<id>` (via `runCmdOutput`, best effort — a failed delete logs `slog.WarnContext` and never changes the response). A killed process may leave a `refs/git-rest/lock-read/<id>` ref behind; it is never read by another request and is harmless.
- No `lockReadMu` and no other read mutex: each call has its own ref, so parallel reads run independently.
- Response fields are those in §4.2 (`head_sha` = the fetched commit).

2.2 Tests (`pkg/git/locks_test.go`):

- `TestLockReadAnswersWhileRepositoryMutexHeld`: hold the repository mutex by starting a slow operation — a synchronous `WriteFile` whose push is slowed by a pre-receive hook sleeping 30 s (reuse `installClaimPreReceiveHook(t, bare, 30)` from `claim_refs_test.go`; wait for the hook marker file to appear so the mutex is known to be held). `installClaimPreReceiveHook` sleeps on every push, so disable the hook for the second push before pushing — `mustGit(t, bare, "config", "core.hooksPath", "")` (or install a hook that sleeps only when the marker did not already exist) — then push a lock commit from a second clone to the remote, and immediately call `ReadLock` while the first push is still sleeping; assert it returns within 10 s and sees the lock the other clone pushed (`LockID` equals the pushed id); also assert the read wrote no shared ref: `refs/remotes/origin/<branch>`, `refs/heads/<branch>` and `FETCH_HEAD` are unchanged (or absent) and no ref under `refs/git-rest/lock-read/` remains after the read (`git for-each-ref refs/git-rest/lock-read` prints nothing). Clean up by cancelling the slow operation's context (the process-group kill ends the hook).
- `TestLockReadConcurrent`: 8 concurrent `ReadLock` calls while a `WriteFile` push runs; all return a valid `LockState` with no data race (run with `-race` in verification).
- `TestLockReadParallelWhileRemoteAdvances`: 8 concurrent `ReadLock` calls while a second clone pushes a sequence of lock commits to the remote (the pusher records the remote head before each read starts via `git rev-parse` on the bare remote); every call returns a `LockState` with nil error — no `503`/`ErrLockUnavailable`/`cannot lock ref` — and each returned `head_sha` is equal to or a descendant of the remote head at that call's start (`git merge-base --is-ancestor <head-at-start> <returned-head-sha>`); after all calls return, `git for-each-ref refs/git-rest/lock-read` is empty.

## 3. Per-attempt repository mutex and per-attempt clock (`pkg/git/locks.go`)

3.1 `TakeLock` and `ReleaseLock` must hold the repository mutex only for one attempt:

- Acquire `g.mu` with `g.lockWithContextContended(ctx)` (defined in `pkg/git/locks.go`) at the start of each attempt inside `takeLockAttempts`'s and `releaseLockAttempts`'s loops, release it at the end of that attempt before the backoff sleep, and re-acquire it for the next attempt. Prompt 4 later swaps these call sites to the priority lane's contended acquire (`g.lockPriorityWithContextContended(ctx)`).
- Resolve `servedBranch(ctx)` once before the loop without the mutex (`git symbolic-ref --short HEAD` is a read-only call) and say so in a comment.
- The backoff sleep (`sleepPushBackoff`) happens with the mutex released.
- The contended `lock re-check after merge` log stays per contended acquisition.
- `ReleaseLock`'s attempt loop gets the same per-attempt acquire/release.

3.2 `now` is re-read at the start of each attempt (`now := g.now()` inside the loop, passed to the attempt). At each attempt, before fetching or checking, if `request.LockValidUntil` is not in the future on that `now` (`!validUntil.After(now)`) → stop with `ErrLockConflict` (409 `LOCK_CONFLICT`) and no push. The initial request validation (`validateLockRequest` with a past `lock_valid_until` → `ErrInvalidLockRequest` 400) stays unchanged.

3.3 Tests:

- `TestLockTakeReleasesRepositoryMutexDuringBackoff`: add a `lockBackoff func(attempt int) time.Duration` field on the `git` struct (nil → `pushBackoff`) used for the backoff sleep in `takeLockAttempts`/`releaseLockAttempts`, and expose a test-only `GitOption` in `pkg/git/export_test.go` (`WithLockBackoffForTest(fn func(int) time.Duration) GitOption`) so the test sets a 2 s backoff — `pushBackoff(1)` is 100–200 ms, too short to fit a `WriteFile`. With a pre-receive hook that rejects the first lock push and accepts the second (reject when a marker file is absent and create the marker), start `TakeLock` in a goroutine; after the first-rejection marker appears, run an ordinary `WriteFile` (or `FlushPending`) and assert it completes before `TakeLock` returns (the mutex is free during the backoff window); prefer an observable ordering assertion (the hook log shows the `WriteFile` push before the second lock push) over wall-clock timing. Assert `TakeLock` then succeeds on the retry.
- `TestLockTakeStopsWhenValidityExpiresDuringRetries`: inject a clock via `libtime.CurrentDateTimeGetterFunc` whose `Now()` returns t0 while the first-rejection marker file is absent and t0+2m once it exists (key on the marker, not on a call count, so a new `g.now()` call does not break the test); request `lock_valid_until` = t0+1m; with a hook rejecting the first push, assert `TakeLock` pushes exactly once (attempt 1 rejected), then stops at attempt 2 with `ErrLockConflict` without a second push (count push invocations via the hook marker/log).

## 4. Lock response fields (`pkg/git/locks.go`, `pkg/handler/locks_*.go`)

4.1 Take response: add `status` and `phase` to the `POST /api/v1/locks/{path}` 200 body. The take 200 body becomes `{"lock_id","lock_valid_until","status","phase","head_sha"}`. `status` and `phase` are the task file's `status` and `phase` frontmatter values at the fetched remote head the lock commit was built on (strings, empty when absent; raw values, not normalized through `normalizeTaskPhase`). Read them from the same fetched content the take already reads (`showFileAt(ctx, head, path)` before `withLockFields`). Add `Status string `json:"status"`` and `Phase string `json:"phase"`` to `LockResult` and fill them on every 200 take: the fresh take, the idempotent own-lock 200 (`checkTakeBlockers`), and the lost-reply 200 (`resolveLostLockReply` — from the content fetched there).

4.2 Read response: add `lock_job`, `status` and `phase` to the `GET /api/v1/locks/{path}` 200 body. The read 200 body becomes `{"lock_id","lock_valid_until","lock_job","status","phase","head_sha"}`. `lock_job` is the lock's `lock_job` field (empty when the file has no lock); `status` and `phase` are the task file's frontmatter values at the fetched commit (`git show <head>:<path>`). Add `LockJob string `json:"lock_job"``, `Status string `json:"status"`` and `Phase string `json:"phase"`` to `LockState`.

4.3 Parsing: `parseLockFields` and the lenient parser from 1.1 must read `status` and `phase` from the frontmatter as well (add `Status string` and `Phase string` to `LockFields` — they are not in `lockFieldKeys` and are never written or removed by `withLockFields`/`withoutLockFields`; keep `lock_*` handling unchanged). A page with unreadable frontmatter must not get an invented status or phase: the lenient parser reads a plain `status:`/`phase:` line when one is readable, otherwise leaves the value empty — never a default, never inferred from `task_phase`.

4.4 Handlers: `locks_take.go` and `locks_read.go` already serialize `git.LockResult`/`git.LockState` directly via `libhttp.SendJSONResponse` (`locks_common.go` has no response struct to change), so the new struct fields reach the 200 bodies with no handler change; 400/404/409/422/503 bodies are unchanged. Update `pkg/handler/locks_test.go` and repo-root `locks_http_test.go` (`package main_test`) to assert the new fields (values from a seeded task file with `status: in_progress` and `phase: execution`; empty strings when absent; `lock_job` empty when the file has no lock).

4.5 Tests: take 200 carries `status` and `phase` from the task file at the fetched head (raw values), empty when the frontmatter has neither; read 200 carries `lock_job`, `status` and `phase` from the fetched commit (`lock_job` empty when unlocked); the lenient parser table test includes `status`/`phase` (readable line → value; unreadable/broken frontmatter without those lines → empty, never invented).

## 5. Scope guard

- Do NOT edit `docs/`, `README.md` or `CHANGELOG.md` — the `## Unreleased` entry and the doc tables are owned by prompt 6. Record the `docs/dod.md` CHANGELOG criterion as deferred to prompt 6 in your final message, not as a blocker.
- Do NOT commit — dark-factory handles git.

</requirements>

<constraints>
- Behaviour outside these points is unchanged; the HTTP API status codes and error bodies are unchanged, and 200 bodies gain only the fields specified in §4.
- Errors wrapped with `github.com/bborbe/errors`; logging with `log/slog`; timestamps from the injected `libtime` getter (no `time.Now()` in `pkg/` except monotonic timing).
- The read fetch never takes the repository mutex and never writes shared refs (`refs/remotes/origin/*`, `FETCH_HEAD`, `refs/heads/*`); each read uses its own ref `refs/git-rest/lock-read/<id>`, deleted after the read, and reads are not serialized against each other.
- `liveLocksInFolder` never returns an error for a sibling's unparseable frontmatter; the requested page's own parse error still returns `ErrMissingFrontmatter`.
- The skip warning is logged at most once per head.
- Plain top-level `testing` tests in `pkg/git` named `TestLock...` (the spec's exception, `claim_refs_test.go` precedent).
- No new runtime dependency.
- Existing tests must still pass; `make precommit` exits 0.
</constraints>

<verification>
Run from the repository root inside the container:

```
GOFLAGS=-buildvcs=false go build ./...
GOFLAGS=-buildvcs=false go test ./pkg/git -count=1 -run 'TestLock'
GOFLAGS=-buildvcs=false go test ./pkg/git -race -count=1 -run 'TestLockReadConcurrent|TestLockReadAnswersWhileRepositoryMutexHeld|TestLockReadParallelWhileRemoteAdvances'
GOFLAGS=-buildvcs=false go test ./pkg/handler -count=1 -ginkgo.focus 'Lock'
make precommit
```

All must exit 0. Then every line must print `ok`:

```
grep -q 'unreadable task pages without lock fields skipped' pkg/git/locks.go && echo ok
grep -q 'refs/git-rest/lock-read/' pkg/git/locks.go && echo ok
grep -q 'update-ref' pkg/git/locks.go && echo ok
grep -q 'TestLockReadParallelWhileRemoteAdvances' pkg/git/locks_test.go && echo ok
grep -q 'TestLockReadAnswersWhileRepositoryMutexHeld' pkg/git/locks_test.go && echo ok
grep -q 'TestLockReadConcurrent' pkg/git/locks_test.go && echo ok
grep -q 'TestLockTakeReleasesRepositoryMutexDuringBackoff' pkg/git/locks_test.go && echo ok
grep -q 'TestLockTakeStopsWhenValidityExpiresDuringRetries' pkg/git/locks_test.go && echo ok
awk '/type LockState struct/,/^}/' pkg/git/locks.go | grep -q 'json:"lock_job"' && echo ok
awk '/type LockState struct/,/^}/' pkg/git/locks.go | grep -q 'json:"status"' && echo ok
awk '/type LockState struct/,/^}/' pkg/git/locks.go | grep -q 'json:"phase"' && echo ok
awk '/type LockResult struct/,/^}/' pkg/git/locks.go | grep -q 'json:"status"' && echo ok
awk '/type LockResult struct/,/^}/' pkg/git/locks.go | grep -q 'json:"phase"' && echo ok
```
</verification>
