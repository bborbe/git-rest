---
status: completed
spec: [029-bug-lock-attempt-mutex-hold]
summary: 'Added the AC5 flush-vs-parked-lock-push race test, documented the per-attempt repository mutex rule and metric meaning in docs/locks.md, and updated the ## Unreleased changelog entry.'
execution_id: git-rest-lock-mutex-exec-126-spec-029-lock-race-docs-changelog
dark-factory-version: v0.201.8
created: "2026-12-27T23:37:59Z"
queued: "2026-12-28T00:05:01Z"
started: "2026-12-28T00:21:25Z"
completed: "2026-12-28T00:29:48Z"
---

# Lock push vs flush race test, lock docs and changelog

<summary>
- A new integration test proves that when a background flush lands while a lock push is parked, the lock push is rejected non-fast-forward, retried with a fresh fetch, and lands on top of the flush commit — neither commit is lost.
- The lock documentation now states the per-attempt repository-mutex rule in both the take and release sections: the mutex is held for the fetch and commit construction and released before the push; the push runs without it.
- The push lock-wait metric row explains that a lock push's lock-wait is the wait for its fetch-and-commit acquisition.
- The changelog gains an unreleased entry with a fix prefix naming the mutex release before the lock push.
- No code behaviour changes in this prompt beyond the race test; all existing lock suites stay unmodified.
</summary>

<objective>
Finish spec `029-bug-lock-attempt-mutex-hold`: add the AC5 race test (a flush racing a parked lock push loses no commit), document the per-attempt mutex rule and metric meaning in `docs/locks.md` (AC6), and add the `## Unreleased` changelog entry (AC7). This prompt depends on prompt 1 (`prompts/1-spec-029-lock-mutex-scope.md`) having landed the mutex-scope change and the `pkg/git/lock_mutex_scope_test.go` file.
</objective>

<context>
Read before changing anything:

- `specs/in-progress/029-bug-lock-attempt-mutex-hold.md` — AC5, AC6, AC7, Desired Behavior 5, Constraints, Failure Modes (flush lands first while the lock push is in flight).
- `prompts/1-spec-029-lock-mutex-scope.md` — the mutex-scope change and the new `pkg/git/lock_mutex_scope_test.go` helpers (`installBlockingLockPushHook`).
- `pkg/git/lock_mutex_scope_test.go` — the helper and test file created by prompt 1.
- `pkg/git/locks.go` — `takeLockAttemptLocked`, `resolveTakePushFailure`, `resolveLostLockReply`, `pushLockCommit`, and the retry loop in `takeLockAttempts`.
- `pkg/git/locks_test.go` — `lockTestRequest`, `remoteHead`, `waitForFile`; `pkg/git/lock_priority_test.go` — `newLockPriorityFixture`, `lockPriorityLongCoalesce`, `priorityOrdinaryUpdated`, `isAncestor`; `pkg/git/claim_refs_test.go` — `mustGit`.
- `docs/locks.md` — the `### Take — POST /api/v1/locks/{path}` section, the `### Release — DELETE /api/v1/locks/{path}?lock_id=<id>` section, and the Metrics table row `git_rest_push_lock_wait_seconds`.
- `CHANGELOG.md` — the frozen preamble at the top and the first version section (currently `## v0.51.2`; there is no `## Unreleased` heading).
- `docs/dod.md` — project Definition of Done.

Coding guides (in-container paths):

- `/home/node/.claude/plugins/marketplaces/coding/docs/changelog-guide.md`
- `/home/node/.claude/plugins/marketplaces/coding/docs/documentation-guide.md`
- `/home/node/.claude/plugins/marketplaces/coding/docs/go-testing-guide.md`
- `/home/node/.claude/plugins/marketplaces/coding/docs/go-precommit.md`
</context>

<requirements>

## 1. Race test for AC5 (`pkg/git/lock_mutex_scope_test.go`)

Add the plain top-level `testing` test `TestLockPushRaceFlushKeepsBothCommits` (not a Ginkgo spec, so `go test -run` selects it, matching the existing `pkg/git` stdlib tests) to the existing `pkg/git/lock_mutex_scope_test.go` (package `git_test`), reusing `installBlockingLockPushHook`, `newLockPriorityFixture`, `lockPriorityLongCoalesce`, `lockTestRequest`, `remoteHead`, `isAncestor`, `waitForFile`, `mustGit`, and the `priorityOrdinaryUpdated` constant. If `pkg/git/lock_mutex_scope_test.go` does not exist, prompt 1 has not landed — stop and report the missing dependency instead of creating the file. The test must:

1. Build a client with `newLockPriorityFixture(t, lockPriorityLongCoalesce())` (long coalesce delay so `WriteFile` only stages a pending write).
2. Stage an ordinary write: `client.WriteFile(ctx, "tasks/ordinary.md", []byte(priorityOrdinaryUpdated))`. Record `baseHead := remoteHead(t, bare)` before starting the lock take.
3. Install the blocking lock-only hook: `marker, release := installBlockingLockPushHook(t, bare)`.
4. Start `client.TakeLock(ctx, "tasks/locked.md", lockTestRequest("lock-1"))` in a goroutine and `waitForFile(t, marker, 10*time.Second)` so the attempt is parked in its push built on `baseHead`.
5. Run `client.FlushPending` with a context deadline (e.g. 5 s). It must return nil while the lock push is still parked; the hook lets the non-lock flush commit through. Assert the remote advanced: `flushHead := remoteHead(t, bare)` is not `baseHead`, and `mustGit(t, bare, "show", "main:tasks/ordinary.md")` contains `updated`.
6. Write `release` to unblock the hook. The parked lock push is rejected non-fast-forward; the lock retry loop must fetch the fresh head (the flush commit) and push the lock commit on top of it. Wait up to 30 s for the `TakeLock` goroutine and assert no error.
7. Assert the final state:
   - `finalHead := remoteHead(t, bare)` equals the take's `HeadSHA` (`lockHead`);
   - the lock commit's parent is the flush commit: `strings.TrimSpace(mustGit(t, bare, "rev-parse", lockHead+"^")) == flushHead`;
   - `isAncestor(t, bare, flushHead, lockHead)` is true;
   - `mustGit(t, bare, "show", "main:tasks/locked.md")` contains `lock_id: "lock-1"`;
   - `mustGit(t, bare, "show", "main:tasks/ordinary.md")` contains `updated`;
   - `strings.Fields(mustGit(t, bare, "rev-list", baseHead+".."+finalHead))` has length 2 and contains both `flushHead` and `lockHead` (no commit missing).

Do not add `t.Parallel()`; use `captureSlogLogs` only if needed for diagnostics. Do not modify any existing test file.

## 2. `docs/locks.md` — per-attempt mutex rule in Take and Release (AC6)

2.1 In the `### Take — POST /api/v1/locks/{path}` section, after the sentence "The commit is never merged." and before "The take is blocked when:" (so the blocked-take bullet list keeps its lead-in), add a paragraph containing BOTH the exact phrases `repository mutex` and `before the push`, e.g.:

```
The repository mutex is held only for the fetch, the blocker check and the commit construction, and is released before the push; the push runs without the repository mutex, so a waiting background flush, pull or ordinary write acquires it and completes while a lock push is in flight.
```

2.2 In the `### Release — DELETE /api/v1/locks/{path}?lock_id=<id>` section, after the paragraph ending "with the same drop-on-rejection, lost-reply and bounded-retry rule as take.", add a paragraph containing BOTH exact phrases `repository mutex` and `before the push`, e.g.:

```
The repository mutex is held for the fetch and the commit construction and is released before the push; the push runs without the repository mutex, exactly as for take.
```

2.3 In the Metrics table, change the `git_rest_push_lock_wait_seconds` row's Meaning to state that for a lock push the lock-wait is the wait for its fetch-and-commit acquisition. Replace the row:

```
| `git_rest_push_lock_wait_seconds` | Time blocked on the repository mutex before the push starts |
```

with:

```
| `git_rest_push_lock_wait_seconds` | Time blocked on the repository mutex before the push starts; for a lock push, the wait for its fetch-and-commit acquisition |
```

Leave every other section, status code, error code, flag and metric row unchanged.

## 3. `CHANGELOG.md` — `## Unreleased` entry (AC7)

3.1 The first version section is `## v0.51.2` and there is no `## Unreleased` heading. Insert a new `## Unreleased` section directly above the first `## v` heading (after the frozen preamble), with exactly one bullet using a `fix:` prefix and naming the lock path. Use this entry:

```
## Unreleased

- fix: release the repository mutex before a lock take or release push so a background flush, pull or ordinary write acquires it and completes while a lock push is in flight; lock semantics, retry, and priority ordering are unchanged
```

3.2 Do not modify any released `## vX.Y.Z` section. Keep exactly one `## Unreleased` heading.

</requirements>

<constraints>
- Do NOT commit — dark-factory handles git.
- Only `pkg/git/lock_mutex_scope_test.go` (add the test), `docs/locks.md` and `CHANGELOG.md` change in this prompt; no production code changes.
- The existing lock test suites (`pkg/git/lock_priority_test.go`, `pkg/git/locks_test.go`, `pkg/git/lock_race_test.go`, `pkg/git/locks_internal_test.go`) and `pkg/git/export_test.go` stay unmodified and pass.
- No new flag, metric or alert; no change to the lock endpoint status contract or lock fields.
- Errors wrapped with `github.com/bborbe/errors`; no `fmt.Errorf` in any new non-test code (none expected here).
- Timestamps from the injected `libtime` getter in non-test code (none expected here).
- `make precommit` exits 0.
</constraints>

<verification>
Run from the repository root inside the container:

```
go test ./pkg/git/ -run 'TestLockPushRaceFlushKeepsBothCommits' -count=1
make precommit
```

Must exit 0. Then these checks must each print `ok`:

```
awk '/^### Take/,/^### Release/' docs/locks.md | grep -q 'repository mutex' && echo ok
awk '/^### Take/,/^### Release/' docs/locks.md | grep -q 'before the push' && echo ok
awk '/^### Release/,/^### Read/' docs/locks.md | grep -q 'repository mutex' && echo ok
awk '/^### Release/,/^### Read/' docs/locks.md | grep -q 'before the push' && echo ok
grep -q 'fetch-and-commit' docs/locks.md && echo ok
test "$(awk '/^## /{sec=$0} /lock/{print sec}' CHANGELOG.md | head -1)" = "## Unreleased" && echo ok
test "$(grep -c '^## Unreleased$' CHANGELOG.md)" = "1" && echo ok
grep -q '^- fix:' CHANGELOG.md && echo ok
```
</verification>
