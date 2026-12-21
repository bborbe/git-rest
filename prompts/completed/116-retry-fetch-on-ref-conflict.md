---
status: completed
summary: Added ref-transaction conflict classifier and bounded 3-attempt retry around the pull fetch, with internal unit tests and an Unreleased changelog entry
execution_id: git-rest-fetch-conflict-retry-exec-116-retry-fetch-on-ref-conflict
dark-factory-version: v0.201.4
created: "2026-12-21T21:26:05Z"
queued: "2026-12-21T21:26:05Z"
started: "2026-12-21T21:29:29Z"
completed: "2026-12-21T21:35:13Z"
---

# Retry the pull fetch when the ref transaction conflicts

<summary>
- The puller's fetch no longer fails the whole pull when a local claim-mirror ref changes while the fetch is downloading
- A fetch rejected with "incorrect old value provided" is retried a bounded number of times
- Any other fetch failure still returns immediately, exactly as before
- The retry is covered by unit tests that simulate the conflict, so the behaviour is verified without a slow network fetch
- The error metric counts a fetch that ultimately fails, not each retry attempt
- No change to the refspec, the claim mirror, or the claim-ref API
</summary>

<objective>
Make `pullFetchSHAs` retry the bare `git fetch` when it fails with git's ref-transaction conflict (`error: fetching ref … failed: incorrect old value provided`), so a concurrent write to `refs/claim-mirror/*` during the fetch download no longer fails the pull.
</objective>

<context>
Read `docs/dod.md` for the project's Definition of Done. There is no repo-root `CLAUDE.md` in this worktree — do not look for one; the project conventions are restated in `<constraints>` below. No spec owns this change; the prompt is standalone.

The failure (measured on the dev openclaw pod, git-rest v0.49.3, git 2.52.1, 2026-12-21 19:38:13Z; 1 failure in 72 pull cycles):

```
WARN git pull failed error="exit status 1\ngit [fetch]: … error: fetching ref refs/claim-mirror/task/96c3c07c-… failed: incorrect old value provided"
```

Mechanism, confirmed in git 2.52.1's `builtin/fetch.c` and reproduced locally (500 MB pack + a concurrent `git update-ref refs/claim-mirror/task/x <sha>` during the download): `git fetch` reads the local ref values before the download (`get_ref_map`) and commits one batched ref transaction after it; if a local ref changed in between, the transaction is rejected, git prints `error: fetching ref <ref> failed: incorrect old value provided` and the fetch exits 1. On a retry the fetch re-reads the current ref values and succeeds. The in-process `refs/claim-mirror/*` writers already serialize on `g.mu` (v0.49.3), yet the failure was measured on v0.49.3 — the concurrent writer is not identified, so this retry makes the pull fetch race-safe regardless of who writes the ref.

Read these before changing anything:

- `pkg/git/git.go` — `pullFetchSHAs` (the single `g.runCmd(ctx, g.repoPath, "fetch")` call, wrapped with `errors.Wrap(ctx, fetchErr, "fetch failed")`; `g.metrics.IncGitOperationError("fetch")` on failure), `retryPush` (a separate `git fetch`, out of scope here), `lockWithContext`, `pushBackoff` (existing bounded-retry helper for push).
- `pkg/git/git.go` — `runCmd` wraps the command output into the returned error (`errors.Wrapf(ctx, err, "git %v: %s", args, buf.String())`), so the `error: fetching ref … failed: incorrect old value provided` text is present in the error string.
- `pkg/git/claim_mirror_internal_test.go` — precedent for an internal (`package git`) plain `testing.T` test file.

Coding guides (in-container paths):

- `/home/node/.claude/plugins/marketplaces/coding/docs/go-error-wrapping-guide.md`
- `/home/node/.claude/plugins/marketplaces/coding/docs/go-testing-guide.md`

The DoD's Ginkgo rule and `go-testing-guide.md`'s `no-testing-t-direct` rule are overridden for the new internal test file by the repo's documented precedent (`pkg/git/claim_mirror_test.go` lines 31-37): the `TestFetchRefConflict*` tests stay plain `testing.T` because the verification selects them with `go test -run`. Do not convert them to Ginkgo.
</context>

<requirements>

## 1. Classifier (`pkg/git/git.go`)

1.1 Add a package-private helper:

```go
func isFetchRefTransactionConflict(err error) bool
```

It returns true only when the error string contains the substring `failed: incorrect old value provided` (git's ref-transaction rejection line, e.g. `error: fetching ref refs/claim-mirror/task/x failed: incorrect old value provided`). A nil error returns false. A `push` rejection or any other fetch error returns false.

## 2. Bounded retry in `pullFetchSHAs` (`pkg/git/git.go`)

2.1 Add a package-private constant `fetchRefConflictAttempts = 3` (total attempts, including the first).

2.2 Extract the retry loop into a package-private helper the test can drive without git:

```go
func fetchWithRefConflictRetry(ctx context.Context, attempt func() error) error
```

- Calls `attempt()`; on nil returns nil.
- On a non-conflict error returns it immediately, without retrying.
- On a conflict error (`isFetchRefTransactionConflict`), logs `slog.WarnContext(ctx, "git-rest: fetch ref transaction conflict; retrying", "attempt", n, "error", err)` and retries, up to `fetchRefConflictAttempts` total attempts; after the last attempt returns the last error.
- Returns the last error if all attempts conflict.

2.3 In `pullFetchSHAs`, replace the single fetch call with the helper:

```go
if fetchErr := fetchWithRefConflictRetry(ctx, func() error {
    return g.runCmd(ctx, g.repoPath, "fetch")
}); fetchErr != nil {
    g.metrics.IncGitOperationError("fetch")
    return "", "", "", errors.Wrap(ctx, fetchErr, "fetch failed")
}
```

The error metric is incremented once when the fetch ultimately fails — not per retry attempt. Everything else in `pullFetchSHAs` is unchanged (in particular `recordClaimMirrorFetch` still runs only after a successful fetch).

2.4 Do not change `retryPush`'s fetch (`retryPush` runs inside `pushWithRetry`'s bounded push loop; the failure there is not the pull-path symptom measured in this prompt — leave it unchanged for a separate change), the claim-mirror refspec, `updateClaimMirrorRef` / `removeClaimMirrorRef`, or the claim-ref API.

## 3. Tests (`pkg/git/fetch_ref_conflict_internal_test.go`, `package git`)

Add a new internal test file (plain `testing.T`, follow the style of `pkg/git/claim_mirror_internal_test.go`, including its BSD license header). Three tests:

3.1 `TestIsFetchRefTransactionConflict` — table over: the real message (`error: fetching ref refs/claim-mirror/task/x failed: incorrect old value provided`) → true; the same message wrapped the way `runCmd` wraps it (`errors.Wrapf(ctx, stderrors.New(msg), "git %v: %s", []string{"fetch"}, msg)`) → true; a push rejection (`! [remote rejected] … (incorrect old value provided)`) → false; an unrelated fetch error (`fatal: unable to access …`) → false; nil → false.

3.2 `TestFetchWithRefConflictRetryRetriesOnConflict` — drive the helper with a fake `attempt` that returns a conflict error twice and nil on the third call; assert it returns nil and the attempt count is 3.

3.3 `TestFetchWithRefConflictRetryStopsOnOtherError` — a fake `attempt` returning a non-conflict error; assert it returns that error and the attempt count is 1. Also assert a persistent conflict (all attempts conflict) returns an error after exactly `fetchRefConflictAttempts` attempts.

## 4. Changelog (`CHANGELOG.md`)

4.1 If a `## Unreleased` heading exists, append the bullet to the end of that section; otherwise create `## Unreleased` directly above the first `## v` heading. Exactly one `## Unreleased` must remain. Bullet:

```
- fix: retry the pull fetch up to 3 times when git rejects the ref transaction with `incorrect old value provided`, so a concurrent `refs/claim-mirror/*` write during the fetch download no longer fails the pull
```

## 5. Self-check

5.1 Before finishing, re-run every `<verification>` command and confirm each exits 0 / prints `ok`; walk each acceptance item above against the change.
</requirements>

<constraints>
- A non-conflict fetch error must not be retried — return it on the first attempt.
- The retry must be bounded (`fetchRefConflictAttempts = 3`) and must honour `ctx` (no sleep; the retry is immediate).
- The error metric is incremented once per ultimately failed fetch, not per attempt.
- New code carries ≥80% statement coverage (`docs/dod.md`).
- Do not change `retryPush`, the refspec, `updateClaimMirrorRef`, `removeClaimMirrorRef`, or any handler.
- Errors are wrapped with `github.com/bborbe/errors`, never `fmt.Errorf`; new code logs with `log/slog` (`slog.WarnContext`), never `fmt.Print*`.
- Precommit budgets: funlen 80/50, gocognit 20, nestif 4, maintidx 20, dupl, golines 100.
- `.dark-factory.yaml` sets `workflow: direct`, `pr: false`, `autoRelease: false`: dark-factory commits to the branch directly.
- Do NOT commit — dark-factory handles git.
- Existing tests must still pass.
</constraints>

<verification>
Run inside the container, from the repository root:

```
GOFLAGS=-buildvcs=false go build ./...
GOFLAGS=-buildvcs=false go test ./pkg/git/ -count=1 -run 'TestIsFetchRefTransactionConflict|TestFetchWithRefConflictRetry'
make precommit
```

All must exit 0. Then every line must print `ok`:

```
grep -q 'func isFetchRefTransactionConflict' pkg/git/git.go && echo ok
grep -q 'func fetchWithRefConflictRetry' pkg/git/git.go && echo ok
grep -q 'fetchRefConflictAttempts' pkg/git/git.go && echo ok
grep -q 'func TestIsFetchRefTransactionConflict' pkg/git/fetch_ref_conflict_internal_test.go && echo ok
grep -q 'func TestFetchWithRefConflictRetryRetriesOnConflict' pkg/git/fetch_ref_conflict_internal_test.go && echo ok
grep -q 'func TestFetchWithRefConflictRetryStopsOnOtherError' pkg/git/fetch_ref_conflict_internal_test.go && echo ok
test "$(grep -c '^## Unreleased$' CHANGELOG.md)" = "1" && echo ok
awk '/^## /{sec=$0} /refs\/claim-mirror/{print sec}' CHANGELOG.md | grep -qx '## Unreleased' && echo ok
```
</verification>
