---
status: completed
spec: [028-lock-commit-path]
summary: Implemented the incremental per-folder live-lock index with tolerant sibling parsing, production git-backed deps, a test handle, a 40,496-file fixture covering AC11, and stabilized an existing flaky flush test; make precommit exits 0.
execution_id: 157bed2e-a848-5d87-b16b-181fbb7b742c-exec-120-spec-028-lock-incremental-index
dark-factory-version: dev
created: "2026-12-23T16:54:53Z"
queued: "2026-12-24T08:14:08Z"
started: "2026-12-24T09:20:29Z"
completed: "2026-12-24T10:29:14Z"
---

# Incremental live-lock index

<summary>
- The live-lock check keeps an in-memory index of each live folder's task-file lock fields instead of re-reading the whole folder on every take.
- The index is built by a full read of the live folder only at the first check or when the previously checked head is gone or no longer an ancestor of the fetched head.
- Every other check reads only the task files changed between the last checked head and the fetched head.
- On a 40,496-file live folder, one incremental check reads at most the files changed since the last check (plus at most one read of the requested task file).
- A lock pushed by another git-rest instance is seen at the next check.
- A rebuilt index logs an INFO line naming the full read.
- The 40,496-file fixture test logs the files read and duration of one check (visible with `go test -v`).
</summary>

<objective>
Implement Desired Behavior 8 of spec `028-lock-commit-path`: replace the full-folder live-lock scan of prompt 1 with an incremental per-folder in-memory index, and cover the count assertion of AC11 with a 40,496-file fixture.
</objective>

<context>
Read `docs/dod.md` for the project Definition of Done. There is no repo-root `CLAUDE.md` — conventions are restated in `<constraints>`.

Read before changing anything:

- `specs/in-progress/028-lock-commit-path.md` — Desired Behavior 8; Failure Modes (old checked head gone, memory growth, live folder has 40,496 files); Assumptions (live folder = directory of the requested path, direct `*.md` children); AC11.
- `prompts/completed/117-spec-028-lock-config-and-endpoints.md` (prompt 1's lock path) and `prompts/1-spec-028-lock-fixes.md` (tolerant sibling parser, per-attempt mutex) — `TakeLock`, `parseLockFields`, `isLockLive`, `listLiveFolderFiles`, `showFileAt`, `liveFolder`, `fetchServedBranch`, the `lastRemoteHead` field, the `g.liveLocksInFolder(ctx, head, folder)` seam.
- `pkg/git/git.go` — `runCmdOutput`, `runCmdRaw`, `currentDateTimeGetter`.
- `pkg/git/export_test.go` — test-only export precedent.
- `pkg/git/claim_mirror_internal_test.go`, `pkg/git/claim_refs_test.go` — plain-`testing` precedent.

Coding guides (in-container paths):

- `/home/node/.claude/plugins/marketplaces/coding/docs/go-error-wrapping-guide.md`
- `/home/node/.claude/plugins/marketplaces/coding/docs/go-testing-guide.md`
- `/home/node/.claude/plugins/marketplaces/coding/docs/go-concurrency-patterns.md`
</context>

<requirements>

## 1. Index model (`pkg/git/lock_index.go`)

1.1 Define an in-memory index type (all fields unexported), guarded by its own mutex:

```go
type lockIndex struct {
    mu      sync.Mutex
    folders map[string]*folderLockIndex
}

type folderLockIndex struct {
    head             string                  // last checked fetched head SHA
    locks            map[string]LockFields   // direct *.md child path -> parsed lock fields; only files carrying lock fields are stored
    lastSkipWarnHead string                  // last head that logged the skipped-unreadable-pages warning
}
```

The skip-warning dedup state that `1-spec-028-lock-fixes.md` keeps on the `git` struct moves into this index field (the index-backed `liveLocksInFolder` replaces the prompt-1 scan, so the prompt-1 once-per-head warning test must keep passing).

1.2 The index is a field on the `git` struct (`lockIndex *lockIndex`): initialise it in `New`; `lockIndexOrInit()` on `*git` lazily creates it when nil (all production callers hold `g.mu`, so no additional mutex is needed for the field; the index's own `mu` guards the map).

1.3 Give the index an injectable dependency set so tests can count reads without a process-wide hook:

```go
type lockIndexDeps struct {
    readFile     func(ctx context.Context, head, path string) ([]byte, error)
    listFolder   func(ctx context.Context, head, folder string) ([]string, error)
    changedPaths func(ctx context.Context, from, to string) ([]string, error)
    headUsable   func(ctx context.Context, oldHead, newHead string) bool
}
```

Production wiring:

- `readFile` = `showFileAt` (from prompt 1; `ErrNotFound` means the file is absent at `head`).
- `listFolder` = `listLiveFolderFiles` (direct `*.md` children of `folder` at `head` via `git ls-tree --name-only <head>:<folder>`, root tree `<head>` when `folder` is `"."`; it MUST return repo-relative paths — `path.Join(folder, name)` when `folder != "."`, `name` when `folder == "."` — because the index keys, `showFileAt`'s `<head>:<path>` argument and `changedPaths`'s `git diff` output are all repo-relative. `git ls-tree --name-only` emits bare names; join them in `listLiveFolderFiles` or in the deps wrapper).
- `changedPaths` = `git diff --name-only --no-renames -z <from> <to>` (run via `runCmdOutput`, split on NUL bytes, drop empty entries; `-z` avoids path quoting for non-ASCII names and `--no-renames` lists both sides of a move so a file moved out of the folder is seen).
- `headUsable` = old head is a commit in the object store (`git cat-file -e <oldHead>^{commit}`) AND `git merge-base --is-ancestor <oldHead> <newHead>` exits 0. Any failure or unknown old head returns false.

## 2. Check algorithm (`lockIndex.check(ctx, deps, fetchedHead, folder) (map[string]LockFields, error)`)

2.1 Lock the index for the duration of the check (a single check is cheap; do not hold the repository mutex in this type — the caller `TakeLock` already holds `g.mu`).

2.2 Decide full vs incremental:

- No entry for `folder`, or `entry.head == ""` → **full read**.
- `!deps.headUsable(ctx, entry.head, fetchedHead)` (old head unknown to the repo, or not an ancestor of the fetched head — history rewritten / force-push / fresh clone) → **full read**.
- Otherwise → **incremental**.

2.3 Full read: `paths, err := deps.listFolder(ctx, fetchedHead, folder)` (repo-relative paths, e.g. `25 Tasks/task.md`); read every path with `deps.readFile(ctx, fetchedHead, path)` (`ErrNotFound` is treated as an absent file and skipped); for each present file, parse lock fields with `parseLockFields` (a file with no frontmatter yields empty `LockFields`; a sibling whose frontmatter YAML does not parse uses the tolerant line-by-line rule of 2.5 and is never an error); build a fresh `newLocks` map holding only paths whose `LockFields` is non-empty (only files carrying lock fields are stored — the memory bound of the spec). Only after every path is read without error, replace the folder entry's map and set `entry.head = fetchedHead` (on any error, keep the previous map and head untouched). Log one INFO line: `slog.InfoContext(ctx, "git-rest: lock index rebuilt", "folder", folder, "files", len(paths), "head", fetchedHead)`.

2.4 Incremental: `changed, err := deps.changedPaths(ctx, entry.head, fetchedHead)`; keep only paths that are direct `*.md` children of `folder` (`filepath.Dir(p) == folder` and `strings.HasSuffix(p, ".md")`; for a root folder `folder == "."` accept paths with no slash). For each kept path: `deps.readFile(ctx, fetchedHead, path)`; `ErrNotFound` → delete from `entry.locks`; otherwise parse (a sibling whose frontmatter YAML does not parse uses the tolerant line-by-line rule of 2.5) and, when `fields` is non-empty, set `entry.locks[path] = fields`, or delete the entry when `fields` is empty. Apply the map changes only after all kept paths are read without error, then set `entry.head = fetchedHead`. Files changed outside the folder are never read.

2.5 Any git/read error other than `ErrNotFound` returns a wrapped error (caller maps it to `ErrLockUnavailable` / 503). Do not update `entry.head` on error. A sibling whose frontmatter YAML cannot be parsed must NOT fail the check — use the tolerant line-by-line rule added by `1-spec-028-lock-fixes.md`: read the sibling's lock fields line by line from its frontmatter (the `lockFieldKeyOf` / `frontmatterLineBounds` helpers from prompt 1, plus the line-by-line fallback of the fix prompt). No `lock_` line → the sibling holds no lock and is skipped, counted in one `slog.WarnContext` per (head, folder), not one per take; a `lock_id` line → treated as a live lock (fail closed) for its own `lock_keys` (block list or flow list parsed line by line); when its `lock_keys` cannot be read either, it blocks only a take of that page itself and is reported by path in the WARN log. The requested page's own unreadable frontmatter stays `422` (`MISSING_FRONTMATTER`), handled by `TakeLock`'s direct read (3.2).

2.6 For an incremental check, index-maintenance reads are ≤ the number of files changed between the two heads; a full read (first check or unusable old head) reads the live folder. The requested task file is read separately by `TakeLock` once (allowed in addition by AC11).

## 3. Wire into `TakeLock` (`pkg/git/locks.go`)

3.1 Replace the full-folder scan of prompt 1's `g.liveLocksInFolder(ctx, head, folder)` with the index-backed implementation: after the fetch, obtain `locks, err := g.liveLocksInFolder(ctx, head, folder)` where `func (g *git) liveLocksInFolder(ctx context.Context, head, folder string) (map[string]LockFields, error)` (the folder's path→`LockFields` map at `head`), then evaluate the live-lock rules from prompt 1 against that map. Name the production deps `g.lockIndexChangedPaths(ctx, from, to) ([]string, error)` and `g.lockIndexHeadUsable(ctx, oldHead, newHead) bool` so `NewLockIndexTestHandle` wires the same functions:

- Skip the requested `path` in the map (the requested task file's own live lock is already handled from its freshly read content).
- For every other path in the map: when `isLockLive(fields, now)` and its `LockKeys` intersect the request's `LockKeys` → `recordLockOutcome(ctx, lockResultHeld)` and return `&LockHeldError{...}` with that blocking file's lock fields.
- A live lock in a different folder never blocks (the index is keyed per folder).

3.2 Keep the requested task file read as in prompt 1 (`showFileAt` at the fetched head, parsed directly) so a stale index entry can never hide the requested file's current lock state. A lock pushed by another instance changes the file between the last checked head and the fetched head, so the next check's `changedPaths` includes it and updates the index.

3.3 `ReleaseLock` and `ReadLock` do not use the folder index (release compares only the requested file's fetched `lock_id`; read returns only the requested file's lock state).

## 4. Test seam (`pkg/git/export_test.go`)

4.1 Add a thin exported test handle so external (`package git_test`) tests can drive the index with a counting `readFile` while using the production git-backed functions:

```go
// LockIndexTestHandle drives a *lockIndex from external tests with a counting
// readFile and the production git-backed deps. Test builds only.
type LockIndexTestHandle struct { /* wraps *lockIndex + deps + read count */ }

// NewLockIndexTestHandle builds an index wired to the production git-backed
// deps for repoPath, wrapping readFile to increment reads on each call.
func NewLockIndexTestHandle(repoPath string, reads *int) *LockIndexTestHandle

// Check runs one index check for folder at fetchedHead.
func (h *LockIndexTestHandle) Check(ctx context.Context, fetchedHead, folder string) (map[string]LockFields, error)

// FullReads returns how many full reads the handle has performed.
func (h *LockIndexTestHandle) FullReads() int

// SetFolderHeadForTest overwrites the folder entry's checked head (creating the
// entry when absent) so tests can exercise the unknown-head rebuild branch.
func (h *LockIndexTestHandle) SetFolderHeadForTest(folder, head string)

// FolderEntryForTest returns the folder's checked head and stored lock map.
func (h *LockIndexTestHandle) FolderEntryForTest(folder string) (head string, locks map[string]LockFields)

// SetDepsForTest replaces the handle's deps (nil entries keep the production
// wiring) so tests can inject read/list/diff failures.
func (h *LockIndexTestHandle) SetDepsForTest(
	readFile func(ctx context.Context, head, path string) ([]byte, error),
	listFolder func(ctx context.Context, head, folder string) ([]string, error),
	changedPaths func(ctx context.Context, from, to string) ([]string, error),
	headUsable func(ctx context.Context, oldHead, newHead string) bool,
)
```

The handle is test-only (export_test.go) and must not leak into production code.

## 5. Tests (`pkg/git/lock_index_test.go`, package `git_test`, plain `testing`, tests named `TestLockIndex...`)

5.1 Fixture helper (shared with prompt 7, so name it `newLargeLiveFolderFixture(t *testing.T) (repoPath string, baseHead string, folder string)`; add `addSecondFixtureCommit(t *testing.T, repoPath, baseHead, folder string) (newHead string)` for the 3-file change + 1 delete commit of 5.2 so prompt 7 reuses it instead of re-implementing): build a real repository with one folder `25 Tasks` holding exactly 40,496 small `*.md` files (each with frontmatter and a distinct name; at least two carrying a live lock field (one changed and one cleared in 5.2), at least one without lock fields, and at least one with no frontmatter) in one commit on `main`. Use `git fast-import` (or an equivalent bulk writer) so the fixture builds in seconds rather than tens of seconds, and build it without checking out the folder (a bare repo, or a repo whose working tree never materializes the 40,496 files — the index only needs `git show`/`ls-tree`/`diff`/`cat-file`/`merge-base`); the second commit in 5.2 is created with `git fast-import`/`commit-tree`/temp-index, not working-tree edits. Configure `user.name`/`user.email`.

5.2 `TestLockIndexFirstCheckFullReadAndIncrementalReadsOnlyChanged`:
- First `Check(ctx, baseHead, "25 Tasks")`: full read, `reads` equals 40,496 (plus none for the folder listing — the listing is not a file read), `FullReads() == 1`; duration measured and logged with `t.Logf("lock index check: files_read=%d duration=%s", reads, duration)`.
- Create a second commit changing exactly 3 files in the folder (one adds a lock, one changes a lock, one removes lock fields) and deleting 1 file; `Check(ctx, newHead, "25 Tasks")`: reads increase by at most 4 (the changed files) — never 40,496; the index reflects the new lock, the changed lock and the removed entry; `FullReads()` is still 1; log files read and duration with `t.Logf`.
- Assert reads per incremental check ≤ files changed between the two heads (plus at most one for the requested file, which this direct check does not read).

5.3 `TestLockIndexOldHeadGoneRebuilds` (small fixture, not `newLargeLiveFolderFixture`): after a check, pass a `fetchedHead` whose history does not contain the old checked head (e.g. an orphan commit, or rewrite the branch) → `Check` does a full read (`FullReads()` increases, reads equal the folder size) and the index matches the new head. Also cover the unknown-head branch: set the entry's head to an unknown SHA (via the test handle) so `git cat-file -e` fails → the next check does a full read.

5.4 `TestLockIndexSeesLockPushedByAnotherInstance`: two clones of one bare remote, client A and client B built with `WithLockEnabled(true)`; prime B's own `*git` index with a first successful `B.TakeLock` at the base head on a different task file carrying a non-colliding `lock_keys` (do NOT prime through `NewLockIndexTestHandle`: the handle owns a separate `*lockIndex`, so B's `TakeLock` would still do a full read), then A takes a lock and pushes; B's next `TakeLock` for a different task file with a colliding `lock_keys` sees the lock and returns `&LockHeldError` — proving the next incremental check observes the other instance's pushed lock.

5.5 `TestLockIndexReadErrorLeavesHeadUnchanged`: inject a failing `readFile`, `listFolder` or `changedPaths` via `SetDepsForTest` (or a corrupt object) and assert `Check` returns a wrapped error and leaves `FolderEntryForTest(folder)` head and map unchanged. (`headUsable` returns a bool, so it has no error path — a false result is the full-read branch already covered by 5.3.)

5.5b `TestLockIndexSiblingTolerance` (2.5): siblings with unparseable frontmatter are not an error — a folder with 3 broken pages without lock lines does not stop a take; a broken page with a readable live lock on the same PR key blocks a colliding take (`&LockHeldError`); a broken page with a `lock_id` line but unreadable keys does not block a take of another page (that take succeeds and its WARN log names the sibling path), while a take of that broken page itself returns `ErrMissingFrontmatter` (422) before the scan; the skip WARN is logged once per head, not per take.

5.6 `TestLockIndexIgnoresOtherFolders`: a live lock in folder `25 Tasks` does not block a take in folder `26 Other`; a live lock in `25 Tasks` blocks a key-colliding take in the same folder. Also cover: a root folder (`folder == "."`), a non-ASCII task filename in the incremental set (proving `-z` avoids git path quoting), and `SetFolderHeadForTest(folder, "")` (empty head → full read) in 5.3.

5.7 Keep the fixture build out of Ginkgo; plain `testing` tests named `TestLockIndex...` so `go test ./pkg/git -run 'TestLock'` selects them. This plain-`testing` form follows the spec's Verification section and the `claim_refs_test.go` precedent; it is the accepted exception to `docs/dod.md`'s Ginkgo rule for these tests.

</requirements>

<constraints>
- The live-lock index is in memory, per live folder; memory is bounded by the number of live task files; a restart rebuilds it on the first check.
- The `changedPaths`/`headUsable`/`listFolder`/`readFile` git invocations run via `runCmdOutput`/`runCmdRaw` with the request `ctx`, so a cancelled request kills the subprocess (no separate timeout, consistent with prompt 1).
- A full read happens only at the first check of a folder or when the old checked head is gone/not an ancestor of the fetched head; every other check reads only files changed between the last checked head and the fetched head.
- Index-maintenance files read per check ≤ files changed between the two heads (the requested task file may be read once in addition).
- A lock pushed by another instance is seen at the next check.
- Existing `/api/v1/files/*` and `/api/v1/refs/*` behaviour is unchanged; no new runtime dependency.
- Errors are wrapped with `github.com/bborbe/errors`; logging uses `log/slog`; timestamps come from the injected `libtime` getter.
- Do NOT edit `docs/`, `README.md` or `CHANGELOG.md` — the `## Unreleased` entry and doc tables are owned by prompt 6.
- Keep test and production functions within the linter budgets (`funlen` 80 lines / 50 statements, `gocognit` 20) by extracting helpers.
- Do NOT commit — dark-factory handles git.
- Existing tests must still pass; `make precommit` exits 0.
</constraints>

<verification>
Run from the repository root inside the container:

```
GOFLAGS=-buildvcs=false go build ./...
GOFLAGS=-buildvcs=false go test ./pkg/git -count=1 -v -timeout 30m -run 'TestLockIndex'
GOFLAGS=-buildvcs=false go test ./pkg/git -count=1 -timeout 30m -run 'TestSuite' -ginkgo.focus 'Lock'
make precommit
```

All must exit 0. Then every line must print `ok`:

```
grep -rq 'type lockIndex struct' pkg/git && echo ok
grep -rqE 'func \([a-zA-Z]+ \*lockIndex\) check' pkg/git && echo ok
grep -rq 'lock index rebuilt' pkg/git && echo ok
grep -rq 'func newLargeLiveFolderFixture' pkg/git && echo ok
grep -rq 'TestLockIndexFirstCheckFullReadAndIncrementalReadsOnlyChanged' pkg/git && echo ok
grep -rq 'NewLockIndexTestHandle' pkg/git/export_test.go && echo ok
```
</verification>
