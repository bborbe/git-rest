---
status: completed
spec: [032-gc-repack-serialize-shallow]
summary: Documented the serialized gc/repack maintenance mutex, git gc --no-prune, and the shallow-file race in docs/deployment.md and added the required CHANGELOG.md Unreleased entry.
execution_id: cc971787-263f-5275-892b-65d06dfca4bd-exec-137-spec-032-docs
dark-factory-version: dev
created: "2026-12-30T14:35:00Z"
queued: "2026-12-30T14:46:40Z"
started: "2026-12-30T15:28:03Z"
completed: "2026-12-30T15:40:25Z"
branch: dark-factory/gc-repack-serialize-shallow
task: cc971787-263f-5275-892b-65d06dfca4bd
---

# Document the serialized gc/repack maintenance and `git gc --no-prune`

<summary>
- The deployment guide's garbage-collection section explains that the daily gc and the repack loop are serialized, so they never run at the same time.
- It explains that while the repack loop is enabled the daily gc runs with `--no-prune`, and that with the loop disabled the gc keeps its two-week prune as before.
- It explains why: on a shallow repository both repack and prune rewrite the shallow boundary file, and a concurrent rewrite kills the running gc with `shallow file has changed since we read it`.
- It notes that file reads and writes keep running while either maintenance operation runs.
- The changelog gains an Unreleased entry describing the fix.
- No code, chart or configuration file changes in this prompt.
</summary>

<objective>
Document spec `032-gc-repack-serialize-shallow` (Desired Behavior 6; AC5): update `docs/deployment.md` § Garbage collection and add a `CHANGELOG.md` Unreleased entry for the serialized maintenance lock and the `git gc --no-prune` flag.
</objective>

<context>
Read `docs/dod.md` for the project Definition of Done, then read these before changing anything.

- `specs/in-progress/032-gc-repack-serialize-shallow.md` — Summary, Problem, Goal, Constraints, Non-goals, Assumptions, Desired Behavior 6, AC5.
- `docs/deployment.md` — the `### Garbage collection` section (between `### Garbage collection` and `### Resources`). Its first paragraph describes the scheduled `git gc`; its second paragraph describes the incremental repack and the prune. Both paragraphs stay; the new facts are added to this section.
- `pkg/git/git.go` — `GarbageCollect` (maintenance lock from prompt 1, `gcArgs()` with `--no-prune` from prompt 2, the `git-rest: git gc starting` log line), `Repack` (maintenance lock held across `git repack -d` and `git prune`), `gcArgs`, `pruneExpireArg`, `maintenanceMu`.
- `main.go` — `createGitClient` (`git.WithRepackInterval(a.RepackInterval)` from prompt 2) and `createGarbageCollector` / `createRepacker`.
- `CHANGELOG.md` — the top released section is `## v0.55.0`; there is no `## Unreleased` section yet.

Coding guides (in-container paths):

- `/home/node/.claude/plugins/marketplaces/coding/docs/documentation-guide.md`
- `/home/node/.claude/plugins/marketplaces/coding/docs/changelog-guide.md`
- `/home/node/.claude/plugins/marketplaces/coding/docs/go-precommit.md`
</context>

<requirements>

## 1. `docs/deployment.md` § Garbage collection

1.1 Keep the first paragraph (the `git gc` schedule, marker and log description) and the second paragraph (the incremental repack, prune and its log/metrics description) intact: do not remove, reword or reorder any existing fact in the `### Garbage collection` section. Add the new facts as sentences in this section (a new paragraph immediately after the second paragraph, before `### Resources`, is the cleanest form).

1.2 The added text must state all of the following, in prose matching the section's existing style (no bullet list is required):

- `GarbageCollect` and `Repack` are **serialized** on a dedicated maintenance mutex in the git client: while one holds it the other waits (the wait honours the caller's context, so a cancelled waiter returns the context error without running its git command), and each releases it when it returns. `Repack` holds the mutex across both its `git repack -d` and its `git prune`.
- Neither takes the operation mutex that serializes file reads and writes, so reads and writes continue while either a gc or a repack runs.
- While the repack loop is enabled (`--repack-interval` greater than `0`), the daily gc runs `git gc --no-prune`: the repack loop's own prune (default `--prune-expire` `15m`) supersedes the gc's two-week prune, and dropping the gc's prune phase halves the time the repack loop waits for the gc. With `--repack-interval=0` (the default) the gc runs plain `git gc` with its prune exactly as before.
- Why: on a **shallow** repository (`.git/shallow` present) both `git repack` and `git prune` rewrite `.git/shallow`; a concurrent rewrite makes the running gc die with `fatal: shallow file has changed since we read it`. The mutex prevents the two from overlapping; `--no-prune` removes the gc's prune phase.
- The gc logs its rendered arguments: `git-rest: git gc starting` with the arguments (`gc --no-prune` while the repack loop is enabled, `gc` without it), so an operator can see from the log whether `--no-prune` was applied.

1.3 Do not change any other section of `docs/deployment.md`, and do not change the existing log-line names or metric names documented there.

## 2. `CHANGELOG.md`

2.1 Add a `## Unreleased` section above the current top released section (`## v0.55.0`), after the SemVer preamble, with exactly one bullet:

```
- fix: serialize the daily `git gc` and the repack loop on a dedicated maintenance mutex and run `git gc --no-prune` while the repack loop is enabled, so on a shallow repository a concurrent rewrite of `.git/shallow` no longer kills the gc with `fatal: shallow file has changed since we read it`
```

2.2 Do not touch any released section.

## 3. Out of scope

3.1 Do NOT edit any Go file, test, `helm/` file, `README.md`, `docs/api.md`, `docs/verifying-specs.md`, or any `bborbe/nuke` file in this prompt.

3.2 Before finishing, re-run the commands in `<verification>` and confirm they pass; walk AC5 against the change.
</requirements>

<constraints>
- Docs-only change: only `docs/deployment.md` and `CHANGELOG.md` change in this prompt.
- Copied from the spec: `docs/deployment.md` § Garbage collection states that `GarbageCollect` and `Repack` are serialized, that `git gc` runs with `--no-prune` while the repack loop is enabled, and why (a shallow repository's `.git/shallow` is rewritten by `git repack`/`git prune`, and a concurrent rewrite makes the gc die with `fatal: shallow file has changed since we read it`).
- Copied from the spec: the operation mutex `g.mu` is not taken by `GarbageCollect` or `Repack` — reads and writes continue while either runs.
- Copied from the spec: with `--repack-interval` = 0, `git gc` runs exactly as today (no `--no-prune`).
- Copied from the spec Non-goals: do NOT unshallow the repository or change `.git/shallow`; do NOT document a change to the repack interval, the prune expiry, the repack marker, or the gc interval/schedule.
- Do NOT remove, reword, reorder or condense any existing content in the `### Garbage collection` section or any released CHANGELOG section; the new text is ADDED.
- Do NOT commit — dark-factory handles git.
- There is no repo-root `CLAUDE.md` in this worktree (`.gitignore` lists `/CLAUDE.md`); the project conventions are restated in these constraints.
</constraints>

<verification>
Run from the repository root inside the container:

```
make precommit
```

Structural checks for AC5 (all must exit 0):

```
awk '/^### Garbage collection$/{f=1} /^### Resources$/{f=0} f' docs/deployment.md | grep -q 'no-prune'
awk '/^### Garbage collection$/{f=1} /^### Resources$/{f=0} f' docs/deployment.md | grep -q 'shallow file has changed'
awk '/^### Garbage collection$/{f=1} /^### Resources$/{f=0} f' docs/deployment.md | grep -qi 'serializ'
grep -q 'no-prune' docs/deployment.md
grep -q 'shallow file has changed' docs/deployment.md
grep -q 'serializ' docs/deployment.md
grep -q '^## Unreleased' CHANGELOG.md
grep -q 'no-prune' CHANGELOG.md
```

Confirm no code or other docs changed (prompts 1–3 are already committed at HEAD):

```
git diff --exit-code HEAD -- pkg/ main.go helm/ README.md docs/api.md docs/verifying-specs.md
```

That command must print nothing.
</verification>
