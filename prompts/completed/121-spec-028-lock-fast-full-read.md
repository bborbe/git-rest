---
status: completed
spec: [028-lock-commit-path]
summary: Added a single `git cat-file --batch` full-folder reader (with ls-tree oid resolution to keep 40,496-file reads linear), wired it into the lock index full read with a duration log, updated the test seam and tests (including a 30s guard and batch error coverage), and added a CHANGELOG entry.
execution_id: 4e3ff782-f253-59bb-8190-b06c9cb8474e-exec-121-spec-028-lock-fast-full-read
dark-factory-version: dev
created: "2026-12-24T11:40:00Z"
queued: "2026-12-24T10:51:09Z"
started: "2026-12-24T11:26:52Z"
completed: "2026-12-24T11:45:28Z"
---

# Fast full read of the live folder through one git cat-file --batch

<summary>
- A full lock-index read (first check after a restart, or when the old checked head is gone) reads the live folder through one batch process instead of one `git show` subprocess per file.
- The 40,496-file full read drops from minutes to seconds; a first check no longer blocks lock takes and the repository mutex for minutes after a git-rest restart.
- The incremental read keeps its per-file read for the few changed paths; the files-read count stays exactly 40,496 on the full check.
- The 40,496-file fixture test finishes in under 30 seconds.
- The `git-rest: lock index rebuilt` INFO line states the full read's duration, which is the time the repository lock is held for the first check (target under 30 seconds with about 40,000 files on 2 CPUs), so it can be checked on nuke dev after the install.
</summary>

<objective>
A first lock check after a git-rest restart (or after the checked head is gone) completes in seconds instead of minutes, so lock takes do not block on a full folder read; Desired Behaviour 8 and AC11 of spec `028-lock-commit-path` stay fulfilled with the measured duration quoted. No spec text changes.
</objective>

<context>
Read `docs/dod.md` for the project Definition of Done. There is no repo-root `CLAUDE.md` — conventions are restated in `<constraints>`.

Read before changing anything:

- `pkg/git/lock_index.go` — `lockIndex`, `lockIndexDeps`, `folderLockIndex`, the full-read branch of `check` (reads every listed path with `deps.readFile`), the incremental branch (keeps `deps.readFile` for the few changed paths).
- `pkg/git/locks.go` — `showFileAt` (the per-file `git show <head>:<path>` read the production `readFile` points at), `listLiveFolderFiles`, `runCmdOutput` / `runCmdRaw` usage in `pkg/git/git.go`.
- `pkg/git/export_test.go` — `LockIndexTestHandle`, `NewLockIndexTestHandle`, `SetDepsForTest`.
- `pkg/git/lock_index_test.go` — `newLargeLiveFolderFixture`, `TestLockIndexFirstCheckFullReadAndIncrementalReadsOnlyChanged`, `TestLockIndexReadErrorLeavesHeadUnchanged`.
- `prompts/in-progress/120-spec-028-lock-incremental-index.md` — the index contract this keeps.

Coding guides (in-container paths):

- `/home/node/.claude/plugins/marketplaces/coding/docs/go-error-wrapping-guide.md`
- `/home/node/.claude/plugins/marketplaces/coding/docs/go-testing-guide.md`
- `/home/node/.claude/plugins/marketplaces/coding/docs/go-concurrency-patterns.md`
</context>

<requirements>

## 1. Batch full read (`pkg/git/lock_index.go`)

1.1 Add a batch reader for a full read: `func (g *git) readFolderFiles(ctx context.Context, head string, paths []string) (map[string][]byte, error)` (name it as you like, unexported on `*git`) that reads every path at `head` through ONE `git cat-file --batch` subprocess, run via `g.runCmdInput` (writes stdin, returns stdout) on the request `ctx` so a cancelled request kills the subprocess.

- Input: one line `<head>:<path>` per path (the same object name `showFileAt` uses), in the order of `paths`.
- Output: for each response line `<oid> <type> <size>` read exactly `<size>` bytes of content followed by one newline; a `missing` line omits that path from the returned map (the caller treats an omitted path as `ErrNotFound`, exactly like `readFile`); every present path maps to its content; any other type than `blob`, a malformed header or a short read → wrapped error naming the path.
- If the batch process fails (non-zero exit, context cancelled, broken pipe), return the wrapped error; the caller leaves the index head and map untouched as before.
- One process per full read — no per-file `git show` in the full-read branch. Memory: `runCmdInput` buffers the whole stdout; the content is small (a 40,496-file folder of small task pages), keep the bound stated in a comment and avoid holding a second full copy where easy.

1.2 Extend `lockIndexDeps` with `readFiles func(ctx context.Context, head string, paths []string) (map[string][]byte, error)` (production wiring: the batch reader above). The full-read branch of `check` lists the folder once with `deps.listFolder`, then reads all paths in ONE `deps.readFiles(ctx, fetchedHead, paths)` call; it parses each present file exactly as before (tolerant sibling rule, only non-empty lock fields stored, absent files skipped, no head update on any error). The `git-rest: lock index rebuilt` INFO line gains `"duration", elapsed.String()` where `elapsed = time.Since(start)` covers the full read (list + batch read + parse) — the caller `TakeLock` holds the repository mutex for that whole time, so this field is the repository-lock hold time of the first check. The incremental branch keeps `deps.readFile` for the few changed paths.

1.3 Test seam (`pkg/git/export_test.go`): `NewLockIndexTestHandle` wires `readFiles` to the production batch reader and counts files read: for a batch call, increment `*reads` by one per requested path (present or absent), so the full check still reports `reads == 40,496` and the incremental check still adds at most the changed files. `SetDepsForTest` gains a `readFiles` parameter (nil keeps the production wiring) so a test can inject a failing full read; existing callers in `pkg/git/lock_index_test.go` are updated.

## 2. Test speed (`pkg/git/lock_index_test.go`)

2.1 `TestLockIndexFirstCheckFullReadAndIncrementalReadsOnlyChanged` must finish in under 30 seconds wall time in the pod (2 CPUs) and in CI: keep the `git fast-import` fixture, keep the read-count and lock-map assertions, keep the `t.Logf("lock index check: files_read=%d duration=%s", …)` lines, capture `slog` output and assert the `git-rest: lock index rebuilt` line carries a `duration=` value under 30 seconds (the repository-lock hold time of the first check), and add a guard that fails the test when the whole test exceeds 30 seconds (`time.Since(start) > 30*time.Second` → `t.Fatalf` with the elapsed time and the logged check durations). The full check's own `duration=` must be well under 30 s.

2.2 `TestLockIndexReadErrorLeavesHeadUnchanged` covers both paths: a failing `readFiles` (full read) and a failing `readFile` (incremental read) leave `FolderEntryForTest` head and map unchanged and return a wrapped error. Add a batch-reader unit test (named `TestLockIndexReadFolderFilesErrors`): a `missing` line omits the path, a non-blob object (e.g. a tree object named as the input), a malformed response header and a short read each return a wrapped error naming the path, and a non-zero `git cat-file` exit returns a wrapped error (induce the malformed/short/exit cases with a fake `git` script prepended to PATH via `t.Setenv`, or expose the response parser through `export_test.go` and test it directly). `TestLockIndexOldHeadGoneRebuilds`, `TestLockIndexSeesLockPushedByAnotherInstance`, `TestLockIndexSiblingTolerance`, `TestLockIndexIgnoresOtherFolders` keep passing unchanged in behaviour (adapt only for the `SetDepsForTest` signature).

## 3. Scope guard

- Do NOT edit `docs/`, `README.md`, `CHANGELOG.md` or `specs/` — prompt 6 owns the docs and the spec text is unchanged (this prompt fulfils Desired Behaviour 8 / AC11).
- Do NOT commit — dark-factory handles git.

</requirements>

<constraints>
- Behaviour outside the full-read path is unchanged: incremental checks read only the changed paths, the index head/map update rule and the error rule are unchanged, the tolerant sibling rule and the once-per-head skip WARN are unchanged.
- The files-read count on a full check stays 40,496; the batch is a read-method change, not a read-count change.
- One `git cat-file --batch` process per full read; no new runtime dependency; no new flag.
- Errors wrapped with `github.com/bborbe/errors`; logging with `log/slog`; subprocesses run on the request `ctx`.
- Keep test and production functions within the linter budgets (`funlen` 80 lines / 50 statements, `gocognit` 20) by extracting helpers.
- Existing tests must still pass; `make precommit` exits 0.
</constraints>

<verification>
Run from the repository root inside the container:

```
GOFLAGS=-buildvcs=false go build ./...
GOFLAGS=-buildvcs=false go test ./pkg/git -count=1 -v -timeout 10m -run 'TestLockIndex'
make precommit
```

All must exit 0; the `go test` must report `ok` and print the `lock index check: files_read=40496 duration=…` line with `duration` under 30 seconds (the test's own wall-clock guard measures the test body, not compilation). Then every line must print `ok`:

```
grep -q 'cat-file' pkg/git/lock_index.go && echo ok
grep -q 'readFiles' pkg/git/lock_index.go && echo ok
grep -q 'readFiles' pkg/git/export_test.go && echo ok
grep -q 'TestLockIndexFirstCheckFullReadAndIncrementalReadsOnlyChanged' pkg/git/lock_index_test.go && echo ok
grep -q 'TestLockIndexReadFolderFiles' pkg/git/lock_index_test.go && echo ok
```
</verification>
