---
status: completed
spec: [028-lock-commit-path]
summary: Implemented lock flags/wiring, the task-file lock-field model, and POST/DELETE/GET /api/v1/locks endpoints with drop-on-rejection, lost-reply resolution, bounded retries, and untouched local work; CHANGELOG entry deferred to prompt 6 per constraints.
execution_id: git-rest-lock-commit-path-exec-117-spec-028-lock-config-and-endpoints
dark-factory-version: v0.201.8
created: "2026-12-23T16:54:53Z"
queued: "2026-12-23T19:10:05Z"
started: "2026-12-23T20:46:26Z"
completed: "2026-12-23T21:11:24Z"
---

# Lock path: config flags, lock-field model, take/release/read endpoints

<summary>
- git-rest gains three new flags: `--lock-enabled` (off by default), `--lock-fetch-timeout` (default 5s) and `--cluster` (default `unknown`).
- With the lock path enabled, a caller can take a lock on a task file over HTTP, release it by its own lock id, and read the lock at the fetched remote head.
- A lock take is exactly one commit whose parent is the fetched remote head, pushed fast-forward and never merged; a rejected push drops the commit and is retried up to five times.
- Two racing writers are decided by the remote ref update: the loser's lock commit is on no ref, in no reflog, and never on the remote.
- A lost push reply is resolved by fetching and looking for the caller's own lock id on the remote; it is never assumed won or lost.
- A repeat take for the same live lock id is idempotent and writes no new commit.
- The read endpoint really fetches the served branch and fails closed with 503 when the fetch fails; it returns only lock id, lock validity and head sha.
- The lock path builds its commit on the fetched head without touching the working tree, the local branch or the coalesce pending set, so local unpushed ordinary work survives a lock.
- With the flag off, the lock routes are not registered and answer 404; existing file CRUD and claim-ref endpoints are unchanged.
</summary>

<objective>
Implement the configuration flags, the task-file lock-field model, and the `POST`/`DELETE`/`GET` lock endpoints under `/api/v1/locks/` as specified in spec `028-lock-commit-path` (Desired Behavior 1–5, 12 and the flag/middleware part of Desired Behavior 9), including drop-on-rejection, lost-reply resolution, bounded retries and leaving local unpushed work untouched. Docs tables and CHANGELOG are owned by prompt 6.
</objective>

<context>
Read `docs/dod.md` for the project Definition of Done. There is no repo-root `CLAUDE.md` — the conventions are restated in `<constraints>`.

Read before changing anything:

- `specs/in-progress/028-lock-commit-path.md` — Desired Behavior 1–5, 9, 12; Constraints; Failure Modes; Security / Abuse Cases; AC1, AC2, AC6, AC7, AC8, AC12, AC15.
- `pkg/git/git.go` — `Git` interface, `GitOptions` / `GitOption` / `New`, `git` struct, `runCmd*` helpers (`runCmdEnv`, `runCmdOutputEnv`, `runCmdInput`), `pushWithRetry`, `pushBackoff`, `sleepPushBackoff`, `lockWithContext`, `validatePath`, `hasRemote`, `pullFetchSHAs`.
- `pkg/git/claim_refs.go` — `ErrNoRemote`, `ErrRefConflict`, detached-context pattern (constructor-option seam `WithClaimPushTimeout` is in `pkg/git/git.go`).
- `pkg/git/claim_mirror.go` — `ConfigureClaimMirror`, fetch-refspec context.
- `pkg/git/task_phase.go`, `pkg/git/yaml_merge_resolver.go` (`splitFrontmatter`) — frontmatter splitting precedent (byte-preserving line edits).
- `pkg/handler/files_post.go`, `pkg/handler/refs_put.go`, `pkg/handler/refs_delete.go`, `pkg/handler/refs_validate.go` — handler, body-limit and structured-error patterns.
- `pkg/factory/factory.go`, `main.go` (`application` flags, `createGitClient`, `newRouter`, `createHTTPServer`), `export_test.go`, `claim_refs_http_test.go` (`claimRouter` calls `main.NewRouter`).
- `pkg/git/claim_refs_test.go` — `newClaimFixture`, `mustGit`, `installSlowClaimPreReceiveHook`, plain-`testing` style precedent.
- `pkg/git/export_test.go` — test-only export precedent.

Coding guides (in-container paths):

- `/home/node/.claude/plugins/marketplaces/coding/docs/go-error-wrapping-guide.md`
- `/home/node/.claude/plugins/marketplaces/coding/docs/go-testing-guide.md`
- `/home/node/.claude/plugins/marketplaces/coding/docs/go-factory-pattern.md`
- `/home/node/.claude/plugins/marketplaces/coding/docs/go-json-error-handler-guide.md`
- `/home/node/.claude/plugins/marketplaces/coding/docs/go-http-handler-refactoring-guide.md`
</context>

<requirements>

## 1. Flags and wiring (`main.go`)

1.1 Add three fields to `type application struct` in `main.go`, following the existing `libtime.Duration` / `arg` / `env` tag style:

```go
LockEnabled      bool             `required:"false" arg:"lock-enabled"       env:"LOCK_ENABLED"       usage:"Enable the task-file lock endpoints and lock code path. Default false." default:"false"`
LockFetchTimeout libtime.Duration `required:"false" arg:"lock-fetch-timeout" env:"LOCK_FETCH_TIMEOUT" usage:"Timeout for the lock path's git fetch of the served branch."           default:"5s"`
Cluster          string           `required:"false" arg:"cluster"            env:"CLUSTER"            usage:"Cluster label for the push and lock-attempt metrics."                 default:"unknown"`
```

1.2 Extend `GitOptions` in `pkg/git/git.go` with:

```go
LockEnabled      bool
LockFetchTimeout libtime.Duration
Cluster          string
```

Add the documented options `WithLockEnabled(enabled bool) GitOption`, `WithLockFetchTimeout(timeout libtime.Duration) GitOption`, `WithCluster(cluster string) GitOption`, store them on the `git` struct (`lockEnabled`, `lockFetchTimeout`, `cluster`), and wire them in `New`.

1.3 In `main.go` `createGitClient`, pass `git.WithLockEnabled(a.LockEnabled)`, `git.WithLockFetchTimeout(a.LockFetchTimeout)`, `git.WithCluster(a.Cluster)` to `factory.CreateGitClient`.

1.4 Change `newRouter` in `main.go` to accept a `lockEnabled bool` argument after `gatewaySecret string`, and register the lock routes on `apiRouter` only when `lockEnabled` is true:

```go
if lockEnabled {
    apiRouter.Handle("/locks/{path:.*}", factory.CreateLocksTakeHandler(gitClient)).Methods(http.MethodPost)
    apiRouter.Handle("/locks/{path:.*}", factory.CreateLocksReadHandler(gitClient)).Methods(http.MethodGet)
    apiRouter.Handle("/locks/{path:.*}", factory.CreateLocksReleaseHandler(gitClient)).Methods(http.MethodDelete)
}
```

When `lockEnabled` is false nothing is registered, so `/api/v1/locks/...` answers 404. The lock routes sit on `apiRouter`, so they are behind the same `CreateGatewaySecretMiddleware` as `/api/v1/files` and `/api/v1/refs`. Pass `a.LockEnabled` from `createHTTPServer`.

1.5 Update every `newRouter` / `main.NewRouter` caller for the new argument: `claim_refs_http_test.go`'s `claimRouter` passes `false`; any test that exercises the lock routes passes `true`. `export_test.go`'s `NewRouter` var follows the signature automatically.

## 2. Lock model (`pkg/git/locks.go`)

2.1 Define the wire/domain types with exact JSON tags:

```go
// LockFields are the five lock fields stored in a task file's YAML frontmatter.
type LockFields struct {
    LockCluster    string   `json:"lock_cluster"    yaml:"lock_cluster"`
    LockJob        string   `json:"lock_job"        yaml:"lock_job"`
    LockID         string   `json:"lock_id"         yaml:"lock_id"`
    LockValidUntil string   `json:"lock_valid_until" yaml:"lock_valid_until"`
    LockKeys       []string `json:"lock_keys"       yaml:"lock_keys"`
}

// LockRequest is the POST /api/v1/locks/{path} request body.
type LockRequest struct {
    LockCluster    string   `json:"lock_cluster"`
    LockJob        string   `json:"lock_job"`
    LockID         string   `json:"lock_id"`
    LockValidUntil string   `json:"lock_valid_until"`
    LockKeys       []string `json:"lock_keys"`
}

// LockResult is the POST /api/v1/locks/{path} 200 response body.
type LockResult struct {
    LockID         string `json:"lock_id"`
    LockValidUntil string `json:"lock_valid_until"`
    HeadSHA        string `json:"head_sha"`
}

// LockReleaseResult is the DELETE /api/v1/locks/{path} 200 response body.
type LockReleaseResult struct {
    HeadSHA string `json:"head_sha"`
}

// LockState is the GET /api/v1/locks/{path} 200 response body.
type LockState struct {
    LockID         string `json:"lock_id"`
    LockValidUntil string `json:"lock_valid_until"`
    HeadSHA        string `json:"head_sha"`
}
```

2.2 Add sentinel errors (wrapped with `github.com/bborbe/errors` at call sites):

```go
var (
    ErrLockHeld           = stderrors.New("lock held")
    ErrLockConflict       = stderrors.New("lock conflict")
    ErrLockIDMismatch     = stderrors.New("lock id mismatch")
    ErrInvalidLockRequest = stderrors.New("invalid lock request")
    ErrLockUnavailable    = stderrors.New("lock unavailable")
)
```

Define `type LockHeldError struct { LockID string; LockValidUntil string; LockKeys []string }` with `Error() string` and `Unwrap() error { return ErrLockHeld }`; the blocking lock's fields live on it for the handler's 409 body.

2.3 Constants: `const lockSkewMargin = 2 * time.Minute` (S, a constant, not a flag), `const lockPushMaxAttempts = 5`, `const defaultLockFetchTimeout = libtime.Duration(5 * time.Second)`, and a `lockFetchTimeoutOrDefault()` helper on `*git` mirroring `flushTimeoutOrDefault`/`claimPushTimeoutOrDefault`.

2.4 Lock-field parsing and writing (byte-preserving, no re-marshal of the rest of the file):

- `parseLockFields(content []byte) (LockFields, bool, error)` — returns `(fields, hasFrontmatter, err)`. Splits the frontmatter with the existing `splitFrontmatter` logic (a document whose first line is not `---` or has no closing `---` reports `hasFrontmatter=false`). Parses the frontmatter with `gopkg.in/yaml.v3` (already a dependency) into a `yaml.Node`/map; reads only the five named keys. Unknown `lock_*` keys are ignored. A `lock_valid_until` that is present but not parseable by `time.Parse(time.RFC3339, v)` is kept verbatim and is treated as live by the liveness check (fail closed). If the frontmatter block itself cannot be parsed as YAML, return a wrapped error carrying `ErrMissingFrontmatter` (the handler answers 422 and the file is not changed). `lock_keys` is read as a list of scalar strings; a missing/empty list yields an empty slice.
- `isLockLive(fields LockFields, now time.Time) bool` — live iff `fields.LockID != ""` and (`lock_valid_until` is unparseable OR `validUntil.Add(lockSkewMargin)` is not before `now`, i.e. `lock_valid_until + S >= now`; expired only when `lock_valid_until + S < now`). `now` comes from `g.currentDateTimeGetter.Now()` — never `time.Now()`.
- `withLockFields(content []byte, fields LockFields) ([]byte, error)` — replaces the five `lock_*` fields in the frontmatter with the given values and leaves every other byte (body, other frontmatter keys, key order, delimiter lines, line endings) identical. It removes any existing lines for the five keys (including a block-list `lock_keys:` continuation if present) and writes the five lines at the position of the first removed key, or appends them at the end of the frontmatter when none existed. Every scalar is rendered through a `yaml.Node` scalar with `Style: yaml.DoubleQuotedStyle` (or equivalent YAML quoting) so newlines, `---`, colons and other YAML metacharacters cannot inject frontmatter keys; `lock_valid_until` is always double-quoted RFC3339; `lock_keys` is rendered as a YAML flow sequence of double-quoted scalars (`[]` when empty). If the content has no frontmatter block, return `ErrMissingFrontmatter`.
- `withoutLockFields(content []byte) ([]byte, error)` — removes the five named `lock_*` keys and their lines, leaving no empty `lock_*` lines and leaving the rest of the file byte-identical. Unknown `lock_*` keys are left untouched. A document with no frontmatter block is returned unchanged (the release caller treats an absent `lock_id` as a mismatch).

2.5 Add the three methods to the `Git` interface in `pkg/git/git.go` (regenerate mocks with `make generate`):

```go
TakeLock(ctx context.Context, path string, request LockRequest) (LockResult, error)
ReleaseLock(ctx context.Context, path string, lockID string) (LockReleaseResult, error)
ReadLock(ctx context.Context, path string) (LockState, error)
```

Each returns `ErrLockUnavailable` when `!g.lockEnabled` (defensive; the router does not register the routes when disabled), validates the path with the existing `validatePath` (`ErrInvalidPath`), and returns `ErrNoRemote` when `!g.hasRemote(ctx)`.

2.6 Served branch and remote head:

- `servedBranch(ctx) (string, error)` resolves the branch git-rest serves and pushes from the repository's current branch with `git symbolic-ref --short HEAD`; a detached HEAD or failure is an error mapped to `ErrLockUnavailable` (503).
- Keep `lastRemoteHead` (mutex-guarded string on the `git` struct) with `recordRemoteHead(sha string)` and `lastKnownRemoteHead(ctx) (string, error)` (returns the recorded SHA; when none is recorded, falls back to `git rev-parse refs/remotes/origin/<served-branch>`). Update it after every successful fetch of the served branch (`pullFetchSHAs` after the successful fetch with the fetched remote head `remoteSHA`; the lock fetch helper after a successful fetch) and after every successful lock push (the pushed commit). Prompt 2 uses `lastKnownRemoteHead` for the ordinary-write guard, and the post-push update is what makes the AC5(b) lag windows hold.
- `fetchServedBranch(ctx, branch) (headSHA string, err error)` runs `git fetch origin <branch>` on `context.WithTimeout(ctx, g.lockFetchTimeoutOrDefault().Duration())` and returns `git rev-parse refs/remotes/origin/<branch>`; a fetch error or timeout wraps `ErrLockUnavailable`. The read endpoint's fetch is bounded the same way.
- `showFileAt(ctx, head, path) ([]byte, error)` runs `git show <head>:<path>`; a missing path maps to `ErrNotFound`, other failures wrap `ErrLockUnavailable`.
- `liveFolder(path) string` returns `filepath.Dir(path)` (`"."` for repo root). `listLiveFolderFiles(ctx, head, folder) ([]string, error)` lists the direct `*.md` children of the folder at `head` using `git ls-tree --name-only <head>:<folder>` (root tree `<head>` when folder is `"."`), filtering names ending in `.md`; subdirectories are not descended.
- `commitOnHead(ctx, parent, path, content, message) (string, error)` creates one commit whose parent is `parent` without touching the working tree, the local branch, the main index or the coalesce pending set: `git hash-object -w --stdin` for the blob; read the existing path mode from `git ls-tree <parent> -- <path>` (default `100644`); build the tree in a temporary index via `GIT_INDEX_FILE=<temp file>` with `git read-tree <parent>`, `git update-index --add --cacheinfo <mode>,<blob>,<path>`, `git write-tree` (use `runCmdEnv` / `runCmdOutputEnv`); then `git commit-tree <tree> -p <parent> -m <message>`; remove the temp index file in a defer. Commit messages: `git-rest: lock <path>` for take, `git-rest: release <path>` for release (the `git-rest:` prefix and the lock/release wording let test hooks discriminate).
- `pushLockCommit(ctx, branch, commit) (output []byte, err error)` runs `git push origin <commit>:refs/heads/<branch>` with no `--force` and no other ref via `runPushOnce` (see 2.7). Never merge, never write another ref. Bound the push: run it on a context bounded by a new `const lockPushTimeout = libtime.Duration(120 * time.Second)` (mirroring `claimPushTimeout`), and a timed-out push is classified as a lost reply (3.2 step 9).

2.7 Add a shared push helper and route both existing and lock pushes through it:

```go
// runPushOnce runs one `git push` invocation and returns its combined output.
func (g *git) runPushOnce(ctx context.Context, args ...string) ([]byte, error)
```

Its prompt-1 body delegates to `g.runCmdRaw(ctx, g.repoPath, args...)`. Replace the `g.runCmdRaw(ctx, g.repoPath, args...)` call in `pushWithRetry` with `g.runPushOnce(ctx, args...)`. Prompt 5 instruments this helper for the four-part push metric, so the lock push must go through it too.

2.8 Add a lock-outcome hook, a no-op in this prompt and wired to the counter in prompt 5:

```go
// recordLockOutcome records one lock-attempt outcome for the lock-attempt
// counter. Prompt 5 wires git_rest_lock_attempts_total; until then it is a no-op.
func (g *git) recordLockOutcome(ctx context.Context, result string) {}
```

Define result constants `lockResultWon = "won"`, `lockResultRejected = "rejected"`, `lockResultHeld = "held"`, `lockResultExhausted = "exhausted"`, `lockResultLostReply = "lost_reply"` and call `recordLockOutcome` at the points named in 3.2 (steps 4, 8, 9) and nowhere in ReleaseLock (4.3).

2.9 Logging (per the spec's Failure Modes Detection column): `slog.WarnContext` on each rejected lock attempt (with attempt number and git's output), on the lost-reply branch taken, on a push failure's git error text (rate limiting/throttling), on a fetch failure, and on an unknown `lock_*` key or an unparseable `lock_valid_until`; `slog.InfoContext` on an idempotent own-lock `200` and with message `lock re-check after merge` when an attempt proceeds after the repository mutex was held by a pull/merge (spec Failure Modes Detection column).

## 3. Take — `TakeLock` (`pkg/git/locks.go`)

3.1 Validate the request (`ErrInvalidLockRequest` → 400): `LockCluster`, `LockJob`, `LockID` non-empty; `LockValidUntil` parses as RFC3339 and is later than `now` on `g.currentDateTimeGetter.Now()`; `LockKeys` is non-empty and every entry is a non-empty string.

3.2 Acquire the repository mutex for the attempt loop with `g.lockWithContext(ctx)` and `defer g.mu.Unlock()` (prompt 4 turns this into the priority acquire). Bounded attempts: at most `lockPushMaxAttempts` (5), with the existing `pushBackoff` / `sleepPushBackoff` jitter between attempts. Each attempt:

1. `head, err := g.fetchServedBranch(ctx, branch)` (bounded by `--lock-fetch-timeout`).
2. `content, err := g.showFileAt(ctx, head, path)` — absent → `ErrNotFound` (404).
3. `fields, hasFrontmatter, err := parseLockFields(content)` — `!hasFrontmatter` → `ErrMissingFrontmatter` (422, `error.code` `MISSING_FRONTMATTER`).
4. Live check on the fetched snapshot:
   - If the requested task file carries a live lock (`isLockLive(fields, now)`):
     - if `fields.LockID == request.LockID` → idempotent success: `recordLockOutcome(ctx, lockResultWon)` and return `LockResult{LockID: fields.LockID, LockValidUntil: fields.LockValidUntil, HeadSHA: head}` with nil error, writing no commit;
     - otherwise → `recordLockOutcome(ctx, lockResultHeld)` and return `&LockHeldError{LockID: fields.LockID, LockValidUntil: fields.LockValidUntil, LockKeys: fields.LockKeys}`.
   - For every other direct `*.md` child of `liveFolder(path)` at `head` (`listLiveFolderFiles`, excluding `path`): parse its lock fields; when `isLockLive` and its `LockKeys` intersect `request.LockKeys` (any equal string) → `recordLockOutcome(ctx, lockResultHeld)` and return `&LockHeldError{...}` with that blocking file's lock fields. A live lock in a different folder never blocks.
   - Prompt 3 replaces this full-folder read with the incremental live-lock index; keep the check behind `func (g *git) liveLocksInFolder(ctx context.Context, head, folder string) (map[string]LockFields, error)` so prompt 3 can swap its implementation; prompt 3 calls it expecting the folder's path→`LockFields` map at `head`.
5. `newContent, err := withLockFields(content, LockFields{LockCluster: request.LockCluster, LockJob: request.LockJob, LockID: request.LockID, LockValidUntil: request.LockValidUntil, LockKeys: request.LockKeys})`.
6. `commit, err := g.commitOnHead(ctx, head, path, newContent, "git-rest: lock "+path)`.
7. `out, pushErr := g.pushLockCommit(ctx, branch, commit)`.
8. On push success: `g.recordRemoteHead(commit)`, `recordLockOutcome(ctx, lockResultWon)`, return `LockResult{LockID: request.LockID, LockValidUntil: request.LockValidUntil, HeadSHA: commit}`.
9. On push failure classify:
   - **Definite rejection** — git output contains any of `[rejected]`, `[remote rejected]`, `non-fast-forward`, `cannot lock ref`: the commit is dropped (it is never referenced by any ref or reflog; `commitOnHead` creates none). `recordLockOutcome(ctx, lockResultRejected)`. If this was the last attempt → `recordLockOutcome(ctx, lockResultExhausted)` and return `ErrLockConflict`; otherwise sleep `sleepPushBackoff(ctx, attempt+1)` and continue the loop with a fresh fetch.
   - **Lost reply** — any other push failure (timeout, connection reset, EOF, killed, rate limit/throttling): `recordLockOutcome(ctx, lockResultLostReply)`; resolve by fetching the served branch again (`fetchServedBranch`, bounded) and reading the task file at the fetched head: own `lock_id` present → `recordRemoteHead(fetchedHead)`, `recordLockOutcome(ctx, lockResultWon)`, return `LockResult{LockID: request.LockID, LockValidUntil: request.LockValidUntil, HeadSHA: fetchedHead}`; another `lock_id` present → drop the commit and continue the loop (the next fetch/check sees the other live lock and returns `&LockHeldError`); no lock fields → the commit did not land, drop it and continue the loop within the attempt bound. A fetch failure while resolving returns `ErrLockUnavailable` (503) — never assume success or failure.
   - Loop exit without a return (reachable only when the last attempt's lost-reply resolution found no lock fields) → `recordLockOutcome(ctx, lockResultExhausted)` and return `ErrLockConflict`; do not record `exhausted` twice on the last-attempt rejection branch.

3.3 Never touch the working tree, HEAD, the served branch ref, the main index, or the pending-write map. The local branch and remote may diverge after a lock push — that is the normal state.

## 4. Release — `ReleaseLock` (`pkg/git/locks.go`)

4.1 Validate `path` (`validatePath`); `lockID == ""` → `ErrInvalidLockRequest` (400); no remote → `ErrNoRemote` (503). Acquire the repository mutex via `g.lockWithContext(ctx)` for the attempt loop.

4.2 Per attempt: fetch the served branch (bounded), read the task file at the fetched head (absent → `ErrNotFound` 404), parse lock fields. If the fetched `lock_id` does not equal `lockID` → return `ErrLockIDMismatch` (409, no change; a missing frontmatter block or absent `lock_id` is a mismatch). Otherwise `newContent, err := withoutLockFields(content)`; create one commit on the fetched head with message `git-rest: release <path>`; push via `pushLockCommit` without force.

4.3 Same drop-on-rejection / lost-reply / bounded-retry rule as take (definite rejection → drop commit, retry ≤ 5 attempts, then `ErrLockConflict`; lost reply → fetch and inspect: fetched `lock_id` still equal to the released `lockID` means the release did not land → drop and retry; fetched `lock_id` absent or different means the release landed (or the lock was superseded) → success). On a direct push success (the push returned nil), `recordRemoteHead(commit)` and return `LockReleaseResult{HeadSHA: commit}`. On a lost-reply success resolved by the fetch, `recordRemoteHead(fetchedHead)` and return `LockReleaseResult{HeadSHA: fetchedHead}` — the release commit may have been superseded by another writer's commit, so the fetched head, never the un-landed local `commit`, is the remote head. The release path is not a lock attempt: do not call `recordLockOutcome` here.

## 5. Read — `ReadLock` (`pkg/git/locks.go`)

5.1 Validate `path`; no remote → `ErrNoRemote` (503). Run `fetchServedBranch` (bounded by `--lock-fetch-timeout`) under `g.lockWithContext(ctx)` (release before returning) so the read fetch cannot race a concurrent fetch or push on the same refs; any fetch error returns `ErrLockUnavailable` (503) with no lock data. Read the task file at the fetched head with `showFileAt`; absent → `ErrNotFound` (404). Parse lock fields; return `LockState{LockID: fields.LockID, LockValidUntil: fields.LockValidUntil, HeadSHA: head}` (empty `lock_id` and `lock_valid_until` when the file carries no lock fields, including a file with no frontmatter). Return only these three fields — never file contents.

## 6. Handlers (`pkg/handler/locks_take.go`, `locks_release.go`, `locks_read.go`) and factory

6.1 Implement `NewLocksTakeHandler(g git.Git) libhttp.WithError`, `NewLocksReleaseHandler(g git.Git) libhttp.WithError`, `NewLocksReadHandler(g git.Git) libhttp.WithError`, following `NewRefsPutHandler` / `NewFilesPostHandler`:

- Path comes from `gorillamux.Vars(req)["path"]`.
- Take body: `http.MaxBytesReader(resp, req.Body, maxBodyBytes)` (same 10 MiB limit as the files endpoints; `maxBodyBytes` already exists in `pkg/handler/files_post.go`), JSON decode into `git.LockRequest`; decode failure → 400; over-limit → 413. Unknown JSON keys are ignored. Field validation happens in `TakeLock` (`ErrInvalidLockRequest` → 400).
- Release: read `req.URL.Query().Get("lock_id")`; missing/empty → 400 before calling git.
- Read: no body.

6.2 Error code constants in package handler:

```go
const (
    ErrorCodeMissingFrontmatter = "MISSING_FRONTMATTER"
    ErrorCodeLockHeld           = "LOCK_HELD"
    ErrorCodeLockConflict       = "LOCK_CONFLICT"
    ErrorCodeLockIDMismatch     = "LOCK_ID_MISMATCH"
)
```

Error mapping for all three handlers:

| Condition | Response |
|---|---|
| `git.ErrInvalidPath`, `git.ErrInvalidLockRequest` | `400` via `libhttp.WrapWithStatusCode` |
| `git.ErrNotFound` | `404` |
| `git.ErrMissingFrontmatter` | `422` via `libhttp.WrapWithCode(err, ErrorCodeMissingFrontmatter, http.StatusUnprocessableEntity)` |
| `*git.LockHeldError` (use `errors.As`) | write the 409 body directly (see 6.3) and return nil |
| `git.ErrLockIDMismatch` | `409` via `libhttp.WrapWithCode(err, ErrorCodeLockIDMismatch, http.StatusConflict)` |
| `git.ErrLockConflict` | `409` via `libhttp.WrapWithCode(err, ErrorCodeLockConflict, http.StatusConflict)` |
| `git.ErrNoRemote`, `git.ErrLockUnavailable` | `503` via `libhttp.WrapWithStatusCode` |
| anything else | wrap and return (JSON handler answers 500) |

6.3 The `LOCK_HELD` body carries the blocking lock's fields next to the standard error object — `{"error":{"code":"LOCK_HELD","message":"..."},"lock_id":"...","lock_valid_until":"...","lock_keys":["..."]}`. `libhttp.NewJSONErrorHandler` only renders `{"error":...}`, so the handler writes this body itself with `libhttp.SendJSONResponse(ctx, resp, body, http.StatusConflict)` (a struct with `Error` nested under `json:"error"` plus top-level `lock_id`, `lock_valid_until`, `lock_keys`) and returns nil.

6.4 Success bodies: take `200` `{"lock_id","lock_valid_until","head_sha"}`; release `200` `{"head_sha"}`; read `200` `{"lock_id","lock_valid_until","head_sha"}`. Use `libhttp.SendJSONResponse`.

6.5 Factory functions in `pkg/factory/factory.go`:

```go
func CreateLocksTakeHandler(g git.Git) http.Handler
func CreateLocksReadHandler(g git.Git) http.Handler
func CreateLocksReleaseHandler(g git.Git) http.Handler
```

Each wraps the handler with `libhttp.NewJSONErrorHandler`.

## 7. Tests

Use Ginkgo v2 / Gomega with Counterfeiter mocks where the existing suites do (`docs/dod.md`); the plain top-level `TestLock*` tests in `pkg/git` follow the `claim_refs_test.go` precedent so `go test ./pkg/git -run 'TestLock'` selects them. Test descriptions in the Ginkgo suites must contain the word `Lock` so `-ginkgo.focus 'Lock'` selects them.

7.1 `pkg/git/locks_test.go` (package `git_test`, plain `testing`, top-level tests named `TestLock...`). The unexported lock-field functions (`withLockFields`, `withoutLockFields`, `parseLockFields`, `isLockLive`) cannot be called from `package git_test`: put their unit tests in `pkg/git/locks_internal_test.go` (`package git`, precedent: `frontmatter_internal_test.go`, `claim_refs_internal_test.go`) or export them through `pkg/git/export_test.go` (precedent: `PushBackoffForTest`):

- Lock-field unit tests: `withLockFields` changes only the five fields and leaves the rest byte-identical; values containing newlines, `---`, colons and quotes cannot inject a frontmatter key; `lock_valid_until` is quoted; `lock_keys` round-trips including empty and multiple entries; `withoutLockFields` leaves no empty `lock_*` lines; missing frontmatter → `ErrMissingFrontmatter` on take; unparseable `lock_valid_until` is treated as live; live boundary `lock_valid_until + 2m >= now` vs expired `< now` (drive with an injected clock via `git.New(..., libtime.NewCurrentDateTime())` or a fake `CurrentDateTimeGetter` (or an internal test seam) — do not sleep 2 minutes).
- AC2: pre-receive hook on the bare remote logs the proposed new commit SHA and exits 1; `TakeLock` returns `ErrLockConflict` (or a 409-mapping error); the hook-logged SHA is not named by `git -C <clone> reflog show <branch>` or any ref (`git -C <clone> rev-parse <branch>` equals the pre-attempt head), and `git -C <bare> cat-file -e <sha>` fails; a fresh clone of the remote shows no lock fields.
- AC15: clone with one locally committed, unpushed ordinary change plus one write queued in the coalesce buffer (`WithCoalesce(CoalesceConfig{Enabled: true, Delay: 10 * time.Minute, MaxDelay: 10 * time.Minute})`); take and release a lock; then flush (`FlushPending`) and pull (`Pull`); a fresh clone of the remote contains both ordinary changes and the take-then-release lock state (no lock fields). Second run with a pre-receive hook that rejects only commits whose message starts `git-rest: lock`/`git-rest: release`: after the rejected lock attempt the local unpushed commit and the queued write are still present (pending count still 1, observed via the `FakeMetrics.SetWritePending` calls as in prompt 4's coalesce fixture, `git rev-parse <branch>` unchanged), and after the next ordinary flush the remote carries both ordinary changes and no lock fields from the rejected attempt.

7.2 `locks_http_test.go` (package `main_test`, Ginkgo, `Describe("Lock endpoints", ...)`) — build a bare remote + clone + `git.New(..., WithLockEnabled(true), WithCluster("test"))` + `main.NewRouter(ctx, gitClient, metrics.NewMetrics(), clone, "", true)`:

- AC1: `POST /api/v1/locks/25 Tasks/task.md` returns 200; remote head advanced by exactly one commit whose parent is the previously fetched head and which carries the five `lock_*` fields; repeating the same request while its lock is live returns 200 with `head_sha` equal to the fetched remote head and advances the remote head by no commit; with a pre-receive hook rejecting the push the endpoint returns 409, the remote head is unchanged and the local served branch head is unchanged.
- AC6: a second writer pushes a new lock commit to the remote (not yet pulled locally) and `GET /api/v1/locks/25 Tasks/task.md` returns the new `lock_id`; against an unreachable remote (e.g. `git remote set-url origin /nonexistent`) the GET returns 503 with an error body and no lock data fields.
- AC7: `DELETE /api/v1/locks/25 Tasks/task.md?lock_id=<id>` returns 200, remote head advances by one commit that removes the five `lock_*` keys (no empty `lock_*` lines) and leaves the rest of the file byte-identical; wrong `lock_id` → 409 and nothing changes; missing `lock_id` → 400.
- AC8 lost-reply shim: a `git` shim script placed first on `PATH` (use `t.Setenv`/Ginkgo-compatible env setup) that passes all commands through to the real `git` and, for a `push` subcommand, either lets the push land or swallows it depending on the case, then prints a timeout message and exits non-zero; count only `push` invocations. Cover the three branches and print which branch was taken for each: own lock id on remote → 200; another writer's lock landed instead → 409; no lock fields → re-check and retry bounded at most 5 attempts (count shim invocations, assert ≤ 5 and final status is the exhausted 409).
- AC8 release lost-reply: with the git shim letting the release push land and then reporting a timeout while a competing writer's commit is on the remote (fetched `lock_id` is absent or different from the released id), `DELETE /api/v1/locks/<task>?lock_id=<id>` returns 200 with `head_sha` equal to the fetched remote head — never the local release commit when a competing writer's commit sits on top of it — and `lastKnownRemoteHead(ctx)` returns the fetched head (the ordinary-write lag-window check that consumes it is prompt 2's; the take/lock-idempotent repeat stays 200 with the fetched head).
- AC12 disabled: with `lockEnabled=false`, `GET`/`POST`/`DELETE` `/api/v1/locks/...` return 404 and no lock handler is registered; existing claim-ref and file CRUD tests pass unchanged.

7.3 `pkg/handler/locks_test.go` (package `handler_test`, Ginkgo, `Describe("Lock handlers", ...)`) using `mocks.FakeGit`: status mapping table for 400 (invalid body, invalid path, missing `lock_id`), 404, 422 `MISSING_FRONTMATTER`, 409 `LOCK_HELD` with the blocking lock fields in the body, 409 `LOCK_CONFLICT`, 409 `LOCK_ID_MISMATCH`, 503 (`ErrNoRemote`, `ErrLockUnavailable`), 413 over body limit, 200 response shapes, and that the read response carries only `lock_id`, `lock_valid_until`, `head_sha`.

7.4 Run `make generate` to regenerate `mocks/git.go` for the three new `Git` methods, and `make precommit`.

</requirements>

<constraints>
- The lock push never uses `--force` and never merges; the pushed ref is the served branch only.
- A rejected or dropped lock attempt leaves the served branch head, the reflog and the working tree unchanged — the rejected commit is unreachable from any ref.
- The lock path must not modify the local branch, the working tree, the main index, or the pending-write set (local unpushed work survives a lock).
- With `--lock-enabled=false` (default): `/api/v1/locks/*` returns 404, no lock handler is registered, and no lock code path runs.
- Existing `/api/v1/files/*` and `/api/v1/refs/*` behave exactly as today; the claim-ref endpoints are untouched.
- Errors are the repo's structured JSON `{"error":{"code":"...","message":"..."}}` via `libhttp` (`SendJSONResponse`, `WrapWithCode`, `WrapWithStatusCode`); errors are wrapped with `github.com/bborbe/errors`; logging uses `log/slog`; timestamps come from the injected `libtime` getter; Interface → Constructor → Struct → Method.
- Path validation matches the files endpoints (`validatePath`: reject empty, absolute, `..`, `.git`).
- New unit and integration tests use Ginkgo v2 / Gomega with Counterfeiter mocks (`docs/dod.md`); plain top-level `TestLock...` tests in `pkg/git` are allowed per the `claim_refs_test.go` precedent.
- No new runtime dependency (`gopkg.in/yaml.v3` is already in `go.mod`).
- Do NOT add a `CHANGELOG.md` entry or edit `docs/`, `README.md` — the `## Unreleased` section and the doc tables are owned by prompt 6. Note that deferral in the summary so the `docs/dod.md` CHANGELOG criterion is recorded as deferred, not as a blocker.
- Do NOT commit — dark-factory handles git.
- Existing tests must still pass; `make precommit` exits 0.
</constraints>

<verification>
Run from the repository root inside the container:

```
GOFLAGS=-buildvcs=false go build ./...
GOFLAGS=-buildvcs=false go test ./pkg/git -count=1 -run 'TestLock'
GOFLAGS=-buildvcs=false go test ./pkg/git -count=1 -ginkgo.focus 'Lock'
GOFLAGS=-buildvcs=false go test ./pkg/handler -count=1 -ginkgo.focus 'Lock'
GOFLAGS=-buildvcs=false go test . -count=1 -ginkgo.focus 'Lock'
make precommit
```

All must exit 0. Then every line must print `ok`:

```
grep -q 'arg:"lock-enabled"' main.go && echo ok
grep -q 'arg:"lock-fetch-timeout"' main.go && echo ok
grep -q 'arg:"cluster"' main.go && echo ok
grep -q 'func WithLockEnabled' pkg/git/git.go && echo ok
grep -q 'func WithLockFetchTimeout' pkg/git/git.go && echo ok
grep -q 'func WithCluster' pkg/git/git.go && echo ok
grep -q 'func (g \*git) TakeLock' pkg/git/locks.go && echo ok
grep -q 'func (g \*git) ReleaseLock' pkg/git/locks.go && echo ok
grep -q 'func (g \*git) ReadLock' pkg/git/locks.go && echo ok
grep -rq 'func (g \*git) runPushOnce' pkg/git && echo ok
grep -q 'func (g \*git) commitOnHead' pkg/git/locks.go && echo ok
grep -q 'CreateLocksTakeHandler' pkg/factory/factory.go && echo ok
grep -q 'CreateLocksReadHandler' pkg/factory/factory.go && echo ok
grep -q 'CreateLocksReleaseHandler' pkg/factory/factory.go && echo ok
grep -rq 'ErrorCodeLockHeld' pkg/handler && echo ok
```
</verification>
