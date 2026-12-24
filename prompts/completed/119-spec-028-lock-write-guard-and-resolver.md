---
status: completed
spec: [028-lock-commit-path]
summary: Implemented the ordinary-write lock-field guard (422 LOCK_FIELDS_READONLY) and remote-wins lock-field conflict resolution for both merging resolvers, with full unit/integration tests and a CHANGELOG entry.
execution_id: 157bed2e-a848-5d87-b16b-181fbb7b742c-exec-119-spec-028-lock-write-guard-and-resolver
dark-factory-version: dev
created: "2026-12-23T16:54:53Z"
queued: "2026-12-24T08:14:06Z"
started: "2026-12-24T09:02:24Z"
completed: "2026-12-24T09:20:27Z"
---

# Ordinary-write lock-field guard and remote-wins conflict resolution

<summary>
- With the lock path enabled, an ordinary file write that sets, changes or removes any `lock_*` frontmatter field is refused with 422 and the file stays untouched.
- A write whose `lock_*` fields equal the file on disk, or equal the last fetched remote head's copy, is accepted — including the two lag windows after a take and after a release.
- A merge conflict over lock fields resolves to the remote side's `lock_*` fields verbatim, never a union of `lock_keys` and never a merge of two lock states.
- The remote-wins rule applies to both merging resolvers: the YAML merge resolver and the vault-api merge resolver (which post-processes the returned merged content).
- With the lock path disabled, both the write guard and the resolver rule are inactive, preserving pre-spec behaviour.
- The delete path and all existing file CRUD / claim-ref behaviour are unchanged.
</summary>

<objective>
Implement Desired Behavior 6 of spec `028-lock-commit-path`: the ordinary-write lock-field guard (`422`, `error.code` `LOCK_FIELDS_READONLY`) and the conflict-resolver rule that keeps the remote side's `lock_*` fields verbatim, active only when the lock path is enabled. Cover AC5 (a–c).
</objective>

<context>
Read `docs/dod.md` for the project Definition of Done. There is no repo-root `CLAUDE.md` — conventions are restated in `<constraints>`.

Read before changing anything:

- `specs/in-progress/028-lock-commit-path.md` — Desired Behavior 6; Constraints; Failure Modes; AC5 (a–c).
- `prompts/1-spec-028-lock-config-and-endpoints.md` — the lock-field model this prompt builds on: `LockFields`, `parseLockFields`, `withLockFields`, `withoutLockFields`, `ErrLockFieldsReadonly` is added here, `lastKnownRemoteHead`, `showFileAt`, `GitOptions.LockEnabled` / `WithLockEnabled`, `runPushOnce`.
- `pkg/git/git.go` — `writeFileLocked` (normalize → missing-frontmatter refusal → snapshot → write), `captureWriteSnapshot`, `writeSnapshot`, `preWriteState`, `ErrMissingFrontmatter`, `ErrNotFound`.
- `pkg/git/yaml_merge_resolver.go` — `NewYAMLMergeResolver`, `resolveOne` (writes `final`), `applyPartitionedRules` (writes `final`), `splitFrontmatter`, `deepMergeTheirsWins`, `resolveScalarRegions`, `runGitOutput`.
- `pkg/git/vault_api_merge_resolver.go` — `NewVaultAPIMergeResolver`, `resolveOne`, `writeMerged`, `sides` (stage 2 is ours/HEAD, stage 3 is theirs/upstream = remote).
- `pkg/git/conflict_resolver.go` — `MarkerResolver` (stages the marker file unchanged; it produces no merged content).
- `pkg/handler/files_post.go` — `mapWriteFileError`.
- `main.go` — `selectResolver` (constructs the resolvers; passes `a.LockEnabled`).

Coding guides (in-container paths):

- `/home/node/.claude/plugins/marketplaces/coding/docs/go-error-wrapping-guide.md`
- `/home/node/.claude/plugins/marketplaces/coding/docs/go-testing-guide.md`
- `/home/node/.claude/plugins/marketplaces/coding/docs/go-json-error-handler-guide.md`
</context>

<requirements>

## 1. Sentinel and option plumbing

1.1 Add `ErrLockFieldsReadonly = stderrors.New("lock fields readonly")` in `pkg/git/locks.go` (alongside the sentinels from prompt 1).

1.2 Extend the resolver constructors with optional variadic options so existing call sites keep compiling:

```go
// ResolverOption configures optional ConflictResolver behaviour.
type ResolverOption func(*resolverOptions)

type resolverOptions struct {
    remoteLockFields bool
}

// WithRemoteLockFields enables (or disables) the rule that the remote side's
// lock_* frontmatter fields are kept verbatim in merged content.
func WithRemoteLockFields(enabled bool) ResolverOption

func NewYAMLMergeResolver(repoPath string, m metrics.Metrics, options ...ResolverOption) ConflictResolver
func NewVaultAPIMergeResolver(repoPath string, client VaultAPIMergeClient, fallback ConflictResolver, m metrics.Metrics, options ...ResolverOption) ConflictResolver
```

Store `remoteLockFields` on `yamlMergeResolver` and `vaultAPIMergeResolver`. In `main.go` `selectResolver`, pass `git.WithRemoteLockFields(a.LockEnabled)` to both `NewYAMLMergeResolver` and `NewVaultAPIMergeResolver`. `MarkerResolver` is unchanged (it preserves conflict markers and produces no merged content — note this as an assumption in the PR description; the guard and the merging resolvers are the scope of DB 6).

## 2. Ordinary-write lock-field guard

2.1 In `pkg/git/git.go` `writeFileLocked`, after `normalizeTaskPhase` and the missing-frontmatter refusal and BEFORE `captureWriteSnapshot` / any disk mutation, add the guard, active only when `g.lockEnabled`:

```go
if err := g.checkLockFieldsUnchanged(ctx, path, content, fileExists); err != nil {
    g.metrics.IncGitOperationError("write_file")
    return errors.Wrap(ctx, err, "lock fields readonly")
}
```

2.2 `checkLockFieldsUnchanged(ctx, path, incoming []byte, fileExists bool) error`:

- Compute the canonical lock-field signature of `incoming`: all top-level frontmatter keys whose name starts with `lock_` (the five named keys plus any unknown `lock_*` key), sorted by key, scalar values compared as strings and sequence values compared in order. A document with no frontmatter has an empty signature. Use the same YAML parsing as `parseLockFields` so unknown `lock_*` keys are included.
- Disk signature: read the file at `filepath.Join(g.repoPath, path)` when `fileExists`; a missing file is a known empty signature, a read failure other than not-exist is logged WARN and is UNKNOWN (it does not match anything).
- Remote signature: read the task file at `g.lastKnownRemoteHead(ctx)` using `showFileAt` (from prompt 1). When no remote head is known, the file is absent at that head (the head may predate the page), or a `showFileAt` error occurs, the remote signature is UNKNOWN (logged WARN for a non-ErrNotFound error); it is never treated as an empty signature.
- Accept when the incoming signature equals a KNOWN disk signature OR a KNOWN remote signature. Otherwise return `ErrLockFieldsReadonly` (fail closed: an unknown state never matches).
- Consequences: a new file (disk absent, remote absent) may be written only without `lock_*` fields; a write that sets/changes/removes a `lock_*` field relative to both disk and remote is refused; a write carrying the lock fields currently on disk is accepted; a write carrying the lock fields of the last known remote head is accepted in both lag windows — after a take while the disk has not yet pulled the lock fields, and after a release while the disk still shows the pre-release fields.
- `remoteTaskFileLockSignature(ctx, path) (string, bool)` is a helper on `*git` (in `pkg/git/locks_guard.go`) using `lastKnownRemoteHead` and `showFileAt`, returning ok=false when the remote state is unknown; `lastKnownRemoteHead` was updated after every successful fetch and every successful lock push in prompt 1, which is what makes both lag windows work.

2.3 Handler mapping in `pkg/handler/files_post.go`: add `const ErrorCodeLockFieldsReadonly = "LOCK_FIELDS_READONLY"` and in `mapWriteFileError` map `git.ErrLockFieldsReadonly` to `libhttp.WrapWithCode(err, ErrorCodeLockFieldsReadonly, http.StatusUnprocessableEntity)` (422). The file is left untouched by the guard (no write, no stage, no commit).

2.4 With `g.lockEnabled == false` the guard does not run (pre-spec behaviour). The delete path (`DeleteFile`) is unchanged.

## 3. Remote-wins lock fields in conflict resolution

3.1 Add a shared helper in `pkg/git/lock_resolver.go`:

```go
// applyRemoteLockFields rewrites merged content's lock_* fields to match the
// remote (theirs, index stage 3) side's copy of path verbatim. The rest of the
// merged content is left byte-identical. A failure to read the remote side is
// logged WARN and the merged content is returned unchanged.
func applyRemoteLockFields(ctx context.Context, repoPath, path, merged string) string
```

It reads the remote side with `runGitOutput(ctx, repoPath, "show", ":3:"+path)` (stage 3 is theirs = upstream = remote during `git merge --no-edit upstream`), extracts that file's lock fields with `parseLockFields`, and rewrites `merged` with `withLockFields` (when the remote carries a lock) or `withoutLockFields` (when the remote has no lock fields) — never a union of `lock_keys`, never a merge of two lock states. Other lines stay byte-identical.

3.2 YAML merge resolver (`pkg/git/yaml_merge_resolver.go`): when `r.remoteLockFields` is true, apply `applyRemoteLockFields` to the final content before every `os.WriteFile` in `resolveOne` and `applyPartitionedRules`. The existing deep-merge, scalar-frontmatter and one-sided-key rules must not be able to produce a union of `lock_keys` or a local lock value in the final content — the post-process is authoritative. When `r.remoteLockFields` is false, behaviour is unchanged.

3.3 Vault-api merge resolver (`pkg/git/vault_api_merge_resolver.go`): when `r.remoteLockFields` is true, apply `applyRemoteLockFields` to `result.Content` before `writeMerged` in `resolveOne`. The vault-api client's returned merged content may contain a union or a local value; git-rest restores the remote side's `lock_*` fields verbatim before writing and staging. When `r.remoteLockFields` is false, behaviour is unchanged.

3.4 A clean auto-merge (no conflict) is not routed through a resolver; the guard in section 2 already prevents an ordinary write from changing lock fields, so a clean merge keeps the remote's lock state.

## 4. Tests

Ginkgo v2 / Gomega with Counterfeiter mocks where the existing suites do; plain top-level `TestLock...` tests in `pkg/git` follow the `claim_refs_test.go` precedent. Ginkgo descriptions must contain the word `Lock` so `-ginkgo.focus 'Lock'` selects them.

4.1 `pkg/git/locks_guard_test.go` (package `git_test`, plain `testing`, tests named `TestLockGuard...`), real bare remote + clone, client built with `WithLockEnabled(true)`:

- AC5(a): a write that sets, changes or removes any `lock_*` field relative to both disk and remote returns `ErrLockFieldsReadonly` and leaves the on-disk file byte-identical.
- AC5(b): a write whose `lock_*` fields equal the file on disk succeeds (including a write that leaves disk lock fields unchanged while changing the body); a write whose `lock_*` fields equal the last fetched remote head's copy succeeds in both lag windows — after a take (disk has not pulled the lock fields; the remote head copy has them), and after a release (disk still shows the pre-release lock fields; the remote head copy is cleared). Drive the disk copy by calling `Pull` after the take when the test needs disk to show the lock fields. Test both cases separately with fresh fixtures.
- Lock disabled: with `WithLockEnabled(false)` the same write that changes lock fields succeeds (pre-spec behaviour).
- A write that changes a non-lock field while keeping lock fields equal to disk succeeds.

4.2 `pkg/git/locks_resolver_test.go` (package `git_test`, Ginkgo `Describe("Lock field conflict resolver", ...)`):

- YAML resolver with `WithRemoteLockFields(true)`: both sides changed lock fields → merged content carries the remote (theirs, stage 3) values verbatim; local carries extra `lock_keys` entries → no union; local already carries the fetched remote lock state plus a different key → remote wins; remote cleared the lock fields and local changed them → merged file has no `lock_*` keys; other frontmatter keys and body follow the existing merge rules.
- Vault-api resolver with `WithRemoteLockFields(true)` and a `FakeVaultAPIMergeClient` whose returned content unions `lock_keys` and carries local lock values → the staged file carries the remote side's `lock_*` fields verbatim.
- With `WithRemoteLockFields(false)` both resolvers keep their legacy output.
- An end-to-end `Pull` conflict test on a real repo where both sides changed lock fields: after the pull merges and pushes, the remote file carries the remote side's `lock_*` fields verbatim and no `lock_keys` union.

4.3 `pkg/handler/files_lock_test.go` (package `handler_test`, Ginkgo `Describe("Files lock-field guard", ...)`): `FakeGit.WriteFile` returning `git.ErrLockFieldsReadonly` → 422 with `error.code` `LOCK_FIELDS_READONLY`; other write errors unchanged.

4.4 `locks_guard_http_test.go` (package `main_test`, Ginkgo `Describe("Lock field guard HTTP", ...)`), real repo + router with `lockEnabled=true`: `POST /api/v1/files/<task>` that sets, changes or removes a `lock_*` field returns 422, body `error.code` `LOCK_FIELDS_READONLY`, and the file on disk is unchanged; a write whose lock fields equal the disk copy succeeds with 200.

</requirements>

<constraints>
- With `--lock-enabled=false` the write guard and the resolver rule are inactive (pre-spec behaviour).
- The ordinary write path accepts a write whose lock fields equal either the file on disk or the last fetched remote head's copy; it refuses with 422 `LOCK_FIELDS_READONLY` only when they match neither.
- The merge always keeps the remote side's `lock_*` fields verbatim — never a union of `lock_keys`, never a merge of two lock states.
- The ordinary `DELETE` path is unchanged; existing `/api/v1/files/*` and `/api/v1/refs/*` behaviour is unchanged beyond the guard.
- Errors are wrapped with `github.com/bborbe/errors`; logging uses `log/slog`; timestamps from the injected `libtime` getter; structured JSON errors via `libhttp` (`WrapWithCode`).
- New tests use Ginkgo v2 / Gomega with Counterfeiter mocks (`docs/dod.md`); plain `TestLock...` tests in `pkg/git` follow the `claim_refs_test.go` precedent.
- No new runtime dependency.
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
grep -q 'ErrLockFieldsReadonly' pkg/git/locks.go && echo ok
grep -rq 'func (g \*git) checkLockFieldsUnchanged' pkg/git && echo ok
grep -q 'LOCK_FIELDS_READONLY' pkg/handler/files_post.go && echo ok
grep -rq 'func WithRemoteLockFields' pkg/git && echo ok
grep -rq 'func applyRemoteLockFields' pkg/git && echo ok
grep -q 'WithRemoteLockFields(a.LockEnabled)' main.go && echo ok
```
</verification>
