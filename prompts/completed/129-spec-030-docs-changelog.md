---
status: completed
spec: [030-bug-pull-flush-push-mutex-release]
summary: Updated docs/locks.md and docs/deployment.md with the pull/flush mutex rule and push lock-wait meaning, and added the Unreleased changelog entry; make precommit exits 0.
execution_id: a13bbe20-e6ac-574b-b2bf-c9dfdc1fccd0-exec-129-spec-030-docs-changelog
dark-factory-version: dev
created: "2026-12-28T14:57:19Z"
queued: "2026-12-28T15:51:13Z"
started: "2026-12-28T16:27:33Z"
completed: "2026-12-28T16:33:17Z"
branch: dark-factory/bug-pull-flush-push-mutex-release
task: a13bbe20-e6ac-574b-b2bf-c9dfdc1fccd0
---

# Document the pull and flush mutex scope and the push lock-wait meaning

<summary>
- The deployment and lock documentation now explain that for a lock push the push lock-wait is the wait for its fetch-and-commit acquisition, and for a pull or flush push it is the wait for its fetch-and-merge acquisition.
- The lock documentation gains a pull and flush mutex rule beside the existing lock-path rule: the mutex is held for the fetch, merge and commit and released before the push, with the retry's fetch-and-merge re-acquiring it.
- The changelog gains an unreleased entry naming the released repository mutex scope for the pull and flush pushes.
- No code or test changes in this prompt; every released changelog section stays untouched.
</summary>

<objective>
Finish spec `030-bug-pull-flush-push-mutex-release` (AC7): update the `git_rest_push_lock_wait_seconds` row in `docs/deployment.md` and `docs/locks.md`, add the pull and flush mutex rule to `docs/locks.md` beside the existing lock-path rule, and add the `## Unreleased` entry to `CHANGELOG.md`.
</objective>

<context>
This prompt depends on prompts 1 and 2 (`prompts/1-spec-030-pull-mutex-scope.md`, `prompts/2-spec-030-flush-mutex-scope.md`) having landed the behaviour it documents.

Read before changing anything:

- `specs/in-progress/030-bug-pull-flush-push-mutex-release.md` — Goal, Desired Behavior 1–3 and 7, Constraints, AC7.
- `docs/locks.md` — the `### Take — POST /api/v1/locks/{path}` section (its repository-mutex paragraph), the `### Release — DELETE /api/v1/locks/{path}?lock_id=<id>` section (its repository-mutex paragraph), `## Ordinary-write guard and merge rule`, `## Configuration`, and the `## Metrics` table row `git_rest_push_lock_wait_seconds`.
- `docs/deployment.md` — the `### Task-file locks` table row `git_rest_push_lock_wait_seconds{cluster,branch}`.
- `CHANGELOG.md` — the frozen preamble at the top and the first version section (`## v0.51.4`); there is no `## Unreleased` heading today.

Coding guides (in-container paths):

- `/home/node/.claude/plugins/marketplaces/coding/docs/changelog-guide.md`
- `/home/node/.claude/plugins/marketplaces/coding/docs/documentation-guide.md`
</context>

<requirements>

## 1. `docs/locks.md` — pull and flush mutex rule

1.1 Insert a new section `## Pull and flush mutex rule` directly above `## Configuration` (after the `## Ordinary-write guard and merge rule` section's closing sentence "The ordinary `DELETE` path is unchanged."). The section must contain the lowercase phrase `pull and flush` and state the rule, for example:

```markdown
## Pull and flush mutex rule

The pull and flush paths hold the repository mutex only for their local work — the fetch, the merge and the commit construction — and release it before every push: the pull's local-ahead push, merge-and-push, resolved-conflict push and dirty-tree rescue push, and the flush's push. The mutex is re-acquired for each push retry's fetch-and-merge and released again before the retried push, and the mutex is held again before the pull or flush returns to its caller. A lock take, lock release, flush or ordinary write waiting for the mutex therefore acquires it and completes while a pull or flush push is in flight. The ordinary-write, delete, recover-pending-writes and claim-ref pushes keep their current scope and hold the mutex across the push and its retries.
```

1.2 In the `## Metrics` table, replace the `git_rest_push_lock_wait_seconds` row:

```markdown
| `git_rest_push_lock_wait_seconds` | Time blocked on the repository mutex before the push starts; for a lock push, the wait for its fetch-and-commit acquisition |
```

with:

```markdown
| `git_rest_push_lock_wait_seconds` | Time blocked on the repository mutex before the push starts; for a lock push, the wait for its fetch-and-commit acquisition; for a pull or flush push, the wait for its fetch-and-merge acquisition |
```

Leave every other section, status code, error code, flag and metric row unchanged.

## 2. `docs/deployment.md` — push lock-wait meaning

In the `### Task-file locks` table, replace the row:

```markdown
| `git_rest_push_lock_wait_seconds{cluster,branch}` | Time a push waited for the repository mutex before it started |
```

with:

```markdown
| `git_rest_push_lock_wait_seconds{cluster,branch}` | Time a push waited for the repository mutex before it started; for a lock push, the wait for its fetch-and-commit acquisition; for a pull or flush push, the wait for its fetch-and-merge acquisition |
```

Leave every other row and paragraph of `docs/deployment.md` unchanged.

## 3. `CHANGELOG.md` — `## Unreleased` entry

3.1 The first version section is `## v0.51.4` and there is no `## Unreleased` heading. Insert a new `## Unreleased` section directly above `## v0.51.4` (after the frozen preamble), with exactly one bullet using a `fix:` prefix and naming the released repository mutex scope for the pull and flush pushes, for example:

```markdown
## Unreleased

- fix: release the repository mutex before the pull's and flush's pushes so a lock take, lock release, flush or ordinary write acquires it and completes while a pull or flush push is in flight; the mutex is re-acquired for each retry's fetch-and-merge, pull and flush semantics are unchanged, and the ordinary-write, delete, recover-pending-writes and claim-ref push scope is unchanged
```

3.2 Do not modify any released `## vX.Y.Z` section. Keep exactly one `## Unreleased` heading.

</requirements>

<constraints>
- Do NOT commit — dark-factory handles git.
- Only `docs/locks.md`, `docs/deployment.md` and `CHANGELOG.md` change in this prompt; no code or test changes.
- The released `## vX.Y.Z` sections of `CHANGELOG.md` stay untouched.
- No new metric, flag or alert; the four-part push metric keeps its series and labels.
- `make precommit` exits 0.
</constraints>

<verification>
Run from the repository root inside the container:

```
grep -n 'git_rest_push_lock_wait_seconds.*fetch-and-merge' docs/deployment.md docs/locks.md
grep -nE 'pull and flush|pull or flush' docs/locks.md
awk '/^## /{sec=$0} /mutex/ && /push/ && sec=="## Unreleased"{print}' CHANGELOG.md | wc -l
grep -c '^## Unreleased$' CHANGELOG.md
make precommit
```

The first command prints at least one line for each of the two files. The second prints at least one line. The third prints a number ≥ 1. The fourth prints `1`. `make precommit` exits 0.
</verification>
