---
status: completed
summary: Claim-ref writes now run their commit-tree, push and mirror update on a detached context bounded by a 120s default (injectable via WithClaimPushTimeout), with tests covering put/delete cancellation survival, budget enforcement and the default wiring
execution_id: git-rest-claim-push-timeout-exec-114-claim-ref-push-detached-from-caller-context
dark-factory-version: v0.201.4
created: "2026-12-17T09:20:00Z"
queued: "2026-12-17T09:40:37Z"
started: "2026-12-17T09:48:06Z"
completed: "2026-12-17T09:51:52Z"
---

# Run the claim-ref push on a bounded context detached from the caller

<summary>
- A claim-ref write runs its `git push` on the caller's HTTP request context, so a caller that gives up kills the push mid-flight and the request answers 500.
- On prod the claim-ref push runs p95 22.8 s / p99 28.6 s, and the caller's 30 s deadline kills it with `signal: killed`.
- A claim-ref write now runs on its own context that survives the caller's cancellation and is bounded by its own timeout budget.
- A started push therefore completes at the origin instead of dying with the caller.
- Lease compare-and-swap, status codes, the delete path and the flush/pull paths are unchanged.
</summary>

<objective>
Make a claim-ref write that has started run to completion on a context detached from the caller's request context and bounded by its own timeout budget, so a caller that disconnects or times out no longer kills the push mid-flight and no longer produces a `signal: killed` 500.
</objective>

<context>
Read `docs/dod.md` for project conventions. (There is no repo-root `CLAUDE.md` in this worktree — `.gitignore` lists `/CLAUDE.md`; the relevant conventions are restated in `<constraints>`. `docs/dod.md` says tests use Ginkgo/Gomega; `pkg/git/claim_refs_test.go` is plain `testing` — follow that file's style.)

- `pkg/git/claim_refs.go` — `PutClaimRef` and `DeleteClaimRef` both call `pushClaimRef`, which runs `g.runCmdRaw(ctx, g.repoPath, "push", lease, "origin", sha+":"+ref)` on the caller's context; after the push they call `updateClaimMirrorRef` / `removeClaimMirrorRef` on the same context.
- `pkg/git/git.go` — `runCmdRaw` builds `exec.CommandContext(ctx, "git", args...)`; `configureProcessGroup` sets `cmd.Cancel` to SIGKILL the process group when the context is cancelled. `GitOptions` / `GitOption` / `New` (options `WithCoalesce`, `WithClaimMirrorPullInterval`) is the existing constructor-options seam.
- `pkg/handler/refs_put.go` and `pkg/handler/refs_delete.go` pass the HTTP request context into `PutClaimRef` / `DeleteClaimRef`; `mapRefWriteError` maps a non-conflict error to 500.
- `pkg/git/claim_refs_test.go` — `newClaimFixture` builds a bare origin plus two clones; `newClaimClient` calls `git.New(repoPath, &noopMetrics{}, libtime.NewCurrentDateTime(), "", nil)`; `originRef(t, bare, ref)` and `originRefAbsent(t, bare, ref)` read the bare origin. Note a claim key already starts with `claims/`, so its full ref is `refs/<key>`. `pkg/git/claim_mirror.go` maps a key to its local mirror ref: `claimMirrorRef("claims/task/t-42")` → `refs/claim-mirror/task/t-42` (the `claims/` prefix is stripped), in the client's clone repo (not the bare origin).
- `pkg/git/git_test.go` `installSlowPreReceiveHook` and `pkg/git/coalesce_durability_test.go` show the slow-hook pattern: the hook must be paired with `git -C <bare> config core.hooksPath hooks` (a global `core.hooksPath` otherwise overrides `$GIT_DIR/hooks`), and a marker file makes it run once. That helper uses Gomega — mirror its `core.hooksPath` guard in a plain `testing` test.
- `docs/api.md` § Claim Refs — documents the 409/500 contract.
- `main.go` — `createShutdownFlusher` already uses `context.WithTimeout(context.WithoutCancel(ctx), shutdownFlushDeadline)` (a bounded detached context); the HTTP server's `WriteTimeout` is 60 s (`main.go:795`), so the 120 s claim-push budget intentionally outlives the caller-facing write deadline.
- `specs/in-progress/018-leased-claim-ref-operations.md` (status `verifying`) states "every git subprocess of a ref request is bound by the request context; the existing server write timeout (60 s) is the upper bound" at line 187 (and repeats it at line 217) — this change deliberately supersedes that constraint. Do not edit the spec from this prompt; note the supersession in the PR summary (no spec owns this change; the prompt is standalone).
</context>

<requirements>
1. In `pkg/git/claim_refs.go`, derive a detached, bounded operation context in `PutClaimRef` and `DeleteClaimRef` and use it for the commit-tree, the push and the mirror update: `opCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), g.claimPushTimeoutOrDefault().Duration()); defer cancel()`. Pass `opCtx` to `pushClaimRef` and the mirror helpers. Do NOT use `context.Background()` in production code.

2. The budget: a named default of 120 s (`claimPushTimeout`), at least 4× the measured p99 push duration of 28.6 s. Make it injectable for tests through the existing constructor-options seam: add `ClaimPushTimeout libtime.Duration` to `GitOptions` (with a doc comment), a documented `WithClaimPushTimeout(libtime.Duration) GitOption`, a field on the `git` struct, and a `claimPushTimeoutOrDefault() libtime.Duration` helper that returns `claimPushTimeout` when the field is `<= 0` (a `git` built by a struct literal would otherwise get a zero budget). `libtime.Duration` is a defined type, not an alias — convert explicitly (`libtime.Duration(120 * time.Second)`, `.Duration()`). Wire the option in `New`.

3. `DeleteClaimRef` shares `pushClaimRef` — confirm the detached context applies to delete as well (no second code path needed).

4. Leave the rest of the claim-ref path unchanged: key and request validation, `commit-tree`, the compare-and-swap lease (`--force-with-lease=…`), `isLeaseConflict` → `ErrRefConflict`, the handler status mapping (409 / 400 / 500), the metrics. Do not add a retry.

5. Tests in `pkg/git/claim_refs_test.go` (plain `testing`, matching the file):
   a. `PutClaimRef` with a parent context cancelled while the push is in flight still succeeds: install a `pre-receive` hook on the bare origin that touches a marker file, then sleeps ~2 s (`#!/bin/sh` + `sleep 2`, executable) AND set `git -C <bare> config core.hooksPath hooks`. Call `PutClaimRef` with a context cancelled once the marker file appears (poll the marker, bounded ~5 s — do not use a fixed short delay that can fire before `commit-tree` finishes), and assert the call returns the new sha with a nil error and the ref exists at the origin (`originRef` on `refs/<key>`). Also assert the local claim mirror ref reflects the new sha in the client's clone repo (key `claims/task/t-42` maps to `refs/claim-mirror/task/t-42`, per `claimMirrorRef` in `pkg/git/claim_mirror.go`) since the mirror update runs on the detached context.
   b. The same for `DeleteClaimRef` (same slow `pre-receive` hook and `core.hooksPath` setup, so the delete push is still in flight when the context is cancelled): seed the claim with a `PutClaimRef` first, then cancel the parent context mid-delete and assert the ref is removed at the origin (`originRefAbsent`) and the local claim mirror ref (`refs/claim-mirror/<key-without-claims-prefix>`) is absent in the client's clone, so the detached context covers `removeClaimMirrorRef` too.
   c. The bound is enforced: build the client with a small injected budget — `git.New(repoPath, &noopMetrics{}, libtime.NewCurrentDateTime(), "", nil, git.WithClaimPushTimeout(libtime.Duration(300*time.Millisecond)))` — with the same slow-hook setup, assert `PutClaimRef` returns a non-nil error within a few seconds, the slow-hook marker file exists (proving the push reached the origin before the budget killed it), and the ref does not exist at the origin.
   d. The default budget is at least 120 s: build a client with `git.New` and no `WithClaimPushTimeout` option (e.g. `newClaimClient`), read its effective budget through an `export_test.go` accessor (e.g. `ClaimPushTimeoutForTest(g Git) libtime.Duration`), and assert `ClaimPushTimeoutForTest(client).Duration() >= 120*time.Second`. Do not test the constant alone — a constant-value assertion does not prove `New` wires the default.

6. Update `docs/api.md` § Claim Refs with one sentence stating that a claim-ref write runs on a bounded context detached from the caller's request context (default budget 120 s), so a caller that gives up does not cancel a push already in flight.

7. `CHANGELOG.md`: insert a `## Unreleased` section above the current top released section (unless one already exists) with exactly one bullet:
   `- fix: run the claim-ref push on a bounded context detached from the caller's request context, so a caller timeout no longer kills an in-flight push`

8. Before finishing, re-run `<verification>` and confirm it passes; walk each requirement against the change.
</requirements>

<constraints>
- Do NOT commit — dark-factory handles git.
- `context.Background()` must NOT appear in production code under `pkg/` (tests may use it) — use `context.WithoutCancel(ctx)`.
- Errors wrapped with `github.com/bborbe/errors` — no `fmt.Errorf`, no bare `return err`.
- Logging in new code uses `log/slog`; timestamps from the injected `libtime` getter, not `time.Now()`.
- No raw `go func()` in production code — use `github.com/bborbe/run` / errgroup (existing tests in this package use `go func()`, e.g. `putPair`).
- Existing tests must still pass; `make precommit` exits 0.
- Do not touch a released CHANGELOG section.
</constraints>

<verification>
Run from the repo root inside the container.

- `make precommit` — format, generate, test, lint clean
- `make test` — the Go suite passes
- `test "$(grep -c 'context.WithoutCancel(ctx)' pkg/git/claim_refs.go)" -ge 1` — the operation context is detached from the caller
- `test -z "$(grep -rn 'context.Background' pkg/ --include='*.go' | grep -v '_test.go')"` — no `context.Background()` in production code under `pkg/`
- `test "$(awk '/^## /{sec=$0} /claim-ref push on a bounded context/{print "sits under: " sec}' CHANGELOG.md)" = "sits under: ## Unreleased"` — the bullet sits under `## Unreleased`
- `test "$(grep -c '^## Unreleased$' CHANGELOG.md)" = 1` — exactly one `## Unreleased` section
</verification>
