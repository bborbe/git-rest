---
status: completed
summary: Serialized local claim-mirror ref updates on the repository mutex, updated stale doc comments, added regression tests, and recorded the fix in CHANGELOG.md
execution_id: git-rest-claim-mirror-fetch-race-exec-115-serialize-claim-mirror-ref-updates
dark-factory-version: v0.201.4
created: "2026-12-21T13:58:24Z"
queued: "2026-12-21T13:58:24Z"
started: "2026-12-21T17:01:31Z"
completed: "2026-12-21T17:06:11Z"
---

# Serialize local claim-mirror ref updates on the repository mutex

<summary>
- A claim-ref write no longer races the puller's fetch on the same local mirror refs
- The puller's `git fetch` stops failing with `incorrect old value provided` while a claim is written or deleted
- Only the local mirror ref update waits for the repository mutex; the network push still runs without it
- A failed or timed-out mirror update stays best-effort: the claim write still succeeds
- Three regression tests lock the behaviour: the mirror ref update and its delete both wait for the repository mutex, and a timed-out lock wait leaves the ref untouched
- The stale comments claiming the claim-ref write methods never take the repository lock now describe what the code actually does
</summary>

<objective>
Serialize the local `refs/claim-mirror/*` ref updates on the repository mutex so they cannot run concurrently with the puller's `git fetch`, which carries the claim-mirror refspec `+refs/claims/*:refs/claim-mirror/*` and fails the whole pull with `error: fetching ref refs/claim-mirror/… failed: incorrect old value provided` when the local ref value changes mid-fetch.
</objective>

<context>
Read `docs/dod.md` for the project's Definition of Done. There is no repo-root `CLAUDE.md` in this worktree — do not look for one; the project conventions are restated in `<constraints>` below. No spec owns this change; the prompt is standalone.

The failure (measured live on the dev openclaw pod, git-rest v0.49.2, 2026-12-21): 3 pull failures in 29 pull cycles over 30 min, each `WARN git pull failed error="exit status 1\ngit [fetch]: … error: fetching ref refs/claim-mirror/… failed: incorrect old value provided"`.

The two writers of `refs/claim-mirror/*`:

1. **Puller fetch** — `pkg/git/git.go`: `Pull` takes `g.lockWithContext(ctx)` and `defer g.mu.Unlock()` for its whole body; `pullFetchSHAs` runs `g.runCmd(ctx, g.repoPath, "fetch")`. `ConfigureClaimMirror` (`pkg/git/claim_mirror.go`) adds `claimMirrorRefspec = "+refs/claims/*:" + claimMirrorNamespace + "*"` to `remote.origin.fetch`, so that `git fetch` reads the local `refs/claim-mirror/*` values and writes them back with old-value checks.

2. **Claim-ref API** — `pkg/git/claim_refs.go`: `PutClaimRef` calls `g.updateClaimMirrorRef(opCtx, key, sha)` after a successful push; `DeleteClaimRef` calls `g.removeClaimMirrorRef(opCtx, key)`. Both helpers live in `pkg/git/claim_mirror.go` and run `g.runCmd(ctx, g.repoPath, "update-ref", …)` **without holding `g.mu`** — `PutClaimRef` and `DeleteClaimRef` deliberately do not take the mutex ("It does not take g.mu: the operation touches the origin and the object database only"), but the mirror helpers DO write a local ref. A `git update-ref` landing between the fetch's ref-value read and its ref update makes the fetch fail with `incorrect old value provided`; `pullFetchSHAs` returns that error and the whole pull fails.

Read these before changing anything:

- `pkg/git/claim_mirror.go` — `updateClaimMirrorRef` and `removeClaimMirrorRef` (both log a `slog.WarnContext` line and swallow the failure; `updateClaimMirrorRef` logs `"git-rest: updating the local claim mirror after a write failed"` with `key`, `sha`, `error`).
- `pkg/git/git.go` — `lockWithContext` and its use in `FlushPending` / `FlushPendingIfDue`: `if err := g.lockWithContext(ctx); err != nil { return errors.Wrap(ctx, err, …) }` followed by `defer g.mu.Unlock()`. Also `Pull` (holds `g.mu` for its whole body) and `pullFetchSHAs`.
- `pkg/git/claim_refs.go` — `PutClaimRef` and `DeleteClaimRef` doc comments and their calls to `updateClaimMirrorRef` / `removeClaimMirrorRef`. Note `opCtx` is a `context.WithoutCancel` context bounded by `claimPushTimeoutOrDefault()` (default 120 s), longer than the pull budget.
- `pkg/git/claim_mirror_test.go` — the existing `TestClaimMirror*` plain `testing.T` tests. They are external (`package git_test`), so their helpers (`newClaimFixture` / `mustGit` in `pkg/git/claim_refs_test.go`, `captureSlogLogs` in `pkg/git/git_test.go`) are NOT visible from the new internal `package git` test file; the new tests create their own temp repo and git helper with `os/exec`.
- `pkg/git/claim_refs_internal_test.go` — the precedent for an internal (`package git`) test file.

Coding guides (in-container paths):

- `/home/node/.claude/plugins/marketplaces/coding/docs/go-error-wrapping-guide.md`
- `/home/node/.claude/plugins/marketplaces/coding/docs/go-testing-guide.md`

The DoD's Ginkgo rule and `go-testing-guide.md`'s `no-testing-t-direct` rule are overridden for `pkg/git/claim_mirror_internal_test.go` by the repo's documented precedent (`pkg/git/claim_mirror_test.go` lines 31-36): the `TestClaimMirror*` tests stay plain `testing.T` because the verification selects them with `go test -run`. Do not convert them to Ginkgo.
</context>

<requirements>

## 1. Serialize the mirror ref writes (`pkg/git/claim_mirror.go`)

1.1 In `updateClaimMirrorRef` and `removeClaimMirrorRef`, acquire the repository mutex before running `git update-ref`, using the existing helper:

```go
if err := g.lockWithContext(ctx); err != nil {
    slog.WarnContext(
        ctx,
        "git-rest: updating the local claim mirror after a write failed",
        "key", key,
        "sha", sha,
        "error", err,
    )
    return
}
defer g.mu.Unlock()
```

and for `removeClaimMirrorRef`, its own existing log message:

```go
if err := g.lockWithContext(ctx); err != nil {
    slog.WarnContext(
        ctx,
        "git-rest: removing the local claim mirror ref after a delete failed",
        "key", key,
        "error", err,
    )
    return
}
defer g.mu.Unlock()
```

A lock failure — the context ended while waiting — logs the same warning line and returns without touching the ref. Both helpers keep their best-effort contract: no return value, no error propagated to `PutClaimRef` / `DeleteClaimRef`.

1.2 Do NOT take `g.mu` in `PutClaimRef` or `DeleteClaimRef` around `commit-tree` / `pushClaimRef` — the network push stays unserialized; only the local `update-ref` call in the two helpers is guarded. There must be no code path that calls `updateClaimMirrorRef` / `removeClaimMirrorRef` while already holding `g.mu` (today only `PutClaimRef` and `DeleteClaimRef` call them, and neither holds it).

1.3 Change nothing else in `claim_mirror.go`: the refspec constant, `ConfigureClaimMirror`, the freshness recording (`recordClaimMirrorFetch`, `claimMirrorAge`), and the mirror listing stay as they are.

## 2. Fix the stale comments (`pkg/git/claim_refs.go`)

2.1 Rewrite the doc comments on `PutClaimRef` (`pkg/git/claim_refs.go:516-518`: "It does not take g.mu: the operation touches the origin and the object database only, and the origin's compare-and-swap is the only correctness mechanism.") and `DeleteClaimRef` (`pkg/git/claim_refs.go:574-575`: "It does not take g.mu: the operation only pushes to the origin, and the origin's compare-and-swap is the only correctness mechanism."). Both must say that the origin push and commit-tree run without `g.mu`, while the local claim-mirror ref update (`updateClaimMirrorRef` / `removeClaimMirrorRef`) serializes on `g.mu` so it cannot race `Pull`'s `git fetch` updating the same `refs/claim-mirror/*` refs, and that the call may wait for the repository lock until its context (`opCtx`) ends.

2.2 Change no logic in `claim_refs.go`.

## 3. Regression tests (`pkg/git/claim_mirror_internal_test.go`, `package git`)

Add a new internal test file (plain `testing.T` tests, `os/exec` for git, `t.TempDir()` for the repo — follow the style of `pkg/git/claim_refs_internal_test.go`, including its BSD license header). Three tests, all deterministic (no concurrent `Pull` timing race):

3.1 `TestClaimMirrorUpdateWaitsForRepoLock` — create a temp repo (`git init`, `git config user.name`/`user.email`, one commit), build `g := &git{repoPath: repo}`; hold `g.mu`; start `g.updateClaimMirrorRef(ctx, "claims/task/lock-update", sha)` in a goroutine that signals a `started` channel immediately before calling the helper and a `done` channel on return; wait for `started`, then `select` on `done` vs `time.After(500 * time.Millisecond)` — fail if `done` closes while the lock is held — and assert `git rev-parse --verify refs/claim-mirror/task/lock-update` still fails; unlock `g.mu`; wait on `done` with a bounded `select` (e.g. 5 s); assert `refs/claim-mirror/task/lock-update` equals `sha`. Before the fix the goroutine finishes (and the ref appears) while the lock is held and the test fails.

3.2 `TestClaimMirrorRemoveWaitsForRepoLock` — same shape for `removeClaimMirrorRef`: create `refs/claim-mirror/task/lock-remove` first, hold `g.mu`, start `g.removeClaimMirrorRef(ctx, "claims/task/lock-remove")` in a goroutine (same `started`/`done` handshake), assert the ref still resolves while the lock is held, unlock, wait on `done` with a bounded `select`, assert the ref is gone.

3.3 Add `TestClaimMirrorLockFailureLeavesRefUntouched` — hold `g.mu`, call `updateClaimMirrorRef` and `removeClaimMirrorRef` (a table over both helpers) with a context cancelled after a short deadline (run each in a goroutine and wait with a bounded `select`, e.g. 5 s, so a hang fails the test); assert each returns promptly without touching `refs/claim-mirror/...` and logs its warning line. Note: `captureSlogLogs` (`pkg/git/git_test.go:1879`) and `countLogLines` (`pkg/git/claim_mirror_test.go:289`) are in `package git_test` and are NOT visible from this `package git` file — define a local `captureSlogLogs` helper in `pkg/git/claim_mirror_internal_test.go` (same body: swap `slog.Default()` to a `bytes.Buffer` text handler, return buffer + restore func) and assert the warning text with `strings.Contains(buf.String(), "updating the local claim mirror after a write failed")` / `"removing the local claim mirror ref after a delete failed"`.

3.4 Do not modify the existing `TestClaimMirror*` tests.

## 4. Changelog (`CHANGELOG.md`)

4.1 If a `## Unreleased` heading exists, append the bullet to the end of that section; otherwise create `## Unreleased` directly above the first `## v` heading. Exactly one `## Unreleased` must remain. Bullet:

```
- fix: serialize the local `refs/claim-mirror/*` ref updates on the repository mutex, so a claim-ref write or delete no longer races the puller's `git fetch` on the same refs and fails the pull with `incorrect old value provided`
```

## 5. Self-check

5.1 Before finishing, re-run every `<verification>` command and confirm each exits 0 / prints `ok`; walk each acceptance item above against the change.
</requirements>

<constraints>
- The mirror ref update must never fail the caller's claim write (`PutClaimRef` / `DeleteClaimRef` still return success when the mirror update fails or times out). The lock wait is bounded by `opCtx` (the remaining claim-push budget, default 120 s); note in the rewritten doc comments (requirement 2.1) that the call may wait for the repository lock until that context ends.
- Do not hold `g.mu` across `pushClaimRef` or `commit-tree`.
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
GOFLAGS=-buildvcs=false go test ./pkg/git/ -count=1 -run 'TestClaimMirror'
make precommit
```

All must exit 0. Then every line must print `ok`:

```
test "$(grep -c 'g.lockWithContext(ctx)' pkg/git/claim_mirror.go)" -ge 2 && echo ok
grep -q 'func TestClaimMirrorUpdateWaitsForRepoLock' pkg/git/claim_mirror_internal_test.go && echo ok
grep -q 'func TestClaimMirrorRemoveWaitsForRepoLock' pkg/git/claim_mirror_internal_test.go && echo ok
grep -q 'func TestClaimMirrorLockFailureLeavesRefUntouched' pkg/git/claim_mirror_internal_test.go && echo ok
test "$(grep -c '^## Unreleased$' CHANGELOG.md)" = "1" && echo ok
awk '/^## /{sec=$0} /refs\/claim-mirror/{print sec}' CHANGELOG.md | grep -qx '## Unreleased' && echo ok
```
</verification>
