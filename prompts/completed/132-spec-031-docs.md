---
status: completed
spec: [031-repack-prune-unreachable]
summary: Documented --prune-expire/PRUNE_EXPIRE and the scheduled repack prune step in README.md, docs/deployment.md, and CHANGELOG.md; make precommit passed.
execution_id: 9c17f095-e95c-52b8-a37a-719cfdedfa41-exec-132-spec-031-docs
dark-factory-version: dev
created: "2026-12-28T17:45:00Z"
queued: "2026-12-28T16:59:07Z"
started: "2026-12-28T17:19:00Z"
completed: "2026-12-28T17:29:44Z"
branch: dark-factory/repack-prune-unreachable
task: 9c17f095-e95c-52b8-a37a-719cfdedfa41
---

# Document the prune-expire flag and the repack prune step

<summary>
- The README configuration table lists the new prune-expire setting, its environment variable, its 15-minute default, and when it applies.
- The deployment guide's garbage-collection section explains that each scheduled repack also prunes unreachable loose objects older than the configured expiry.
- The deployment guide documents the exact argument rendering, including why git's expiry is an approxidate and why a Go duration string is never passed.
- The deployment guide documents the prune log lines and the prune metrics series.
- The changelog gains an Unreleased entry describing the feature.
- No code, chart, or configuration file changes in this prompt.
</summary>

<objective>
Update `docs/deployment.md` § Garbage collection, the `README.md` configuration table, and `CHANGELOG.md` to document the `--prune-expire` / `PRUNE_EXPIRE` flag and the prune step added to the scheduled repack (AC5).
</objective>

<context>
Read `docs/dod.md` for the project Definition of Done, then read these before changing anything.

- `specs/in-progress/031-repack-prune-unreachable.md` — Summary, Goal, Non-goals, Assumptions, AC5, Desired Behavior 1–5, Failure Modes.
- `docs/deployment.md` — the `### Garbage collection` section. Its second paragraph currently describes the incremental repack and says it runs `git repack -d` "without `-a`/`-A`, prune, reflog expiry, or pack-refs" — that sentence must be corrected because the repack tick now also prunes. Keep the first paragraph (the gc description) unchanged.
- `README.md` — the `## Configuration` table; the `--repack-interval` row is the sibling of the new `--prune-expire` row.
- `CHANGELOG.md` — the top released section is `## v0.52.0`; there is no `## Unreleased` section yet.
- `main.go` — the `PruneExpire` field tags and `validate` method (the flag/env/default/usage and the validation rule), added by prompt 1.
- `pkg/git/git.go` — `pruneExpireArg`, `prune`, and the log lines, added by prompt 1.

Coding guides (in-container paths):

- `/home/node/.claude/plugins/marketplaces/coding/docs/changelog-guide.md` — `## Unreleased` heading and `feat:` prefix rules.
- `/home/node/.claude/plugins/marketplaces/coding/docs/documentation-guide.md`
- `/home/node/.claude/plugins/marketplaces/coding/docs/go-precommit.md`
</context>

<requirements>

## 1. `README.md` configuration table

1.1 Add one row to the Configuration table immediately after the `--repack-interval` row:

```
| `--prune-expire` | `PRUNE_EXPIRE` | no | `15m` | How old unreachable loose objects must be before the scheduled repack prunes them with `git prune --expire=<seconds>.seconds.ago`; must be greater than 0 when `--repack-interval` is enabled. Runs only with the repack loop |
```

1.2 Update the existing `--repack-interval` row so it no longer implies the repack never prunes: keep the flag, env, required, and default cells unchanged, and change the description to state that each repack also prunes unreachable loose objects older than `--prune-expire` and that the daily `git gc` still consolidates packs.

1.3 Do not change any other row of the table.

## 2. `docs/deployment.md` § Garbage collection

2.1 Leave the first paragraph of the section (the `git gc` paragraph) byte-identical.

2.2 Rewrite the repack paragraph (the second paragraph, currently beginning "git-rest can also run an incremental repack every `--repack-interval`") so it states all of the following. Do not use a list; keep it a paragraph matching the section's existing style.

- `--repack-interval` (`REPACK_INTERVAL`, default `0`, disabled) runs `git repack -d` every interval; `git repack -d` packs the loose objects into a new pack and deletes the loose copies, without `-a`/`-A`, reflog expiry, or pack-refs (remove the word "prune" from that list — the repack tick now prunes).
- After `git repack -d`, each repack tick runs `git prune --expire=<seconds>.seconds.ago` to remove unreachable loose objects older than `--prune-expire` (`PRUNE_EXPIRE`, default `15m`). Unreachable objects younger than the expiry — including in-flight lock commits — are kept.
- The prune runs only inside a repack tick: `--repack-interval=0` means no repack and no prune. A `--prune-expire` of zero or less is rejected at startup when `--repack-interval` is greater than 0.
- The approxidate gotcha: git's `--expire` takes an approxidate, not a Go duration — `15m` is parsed as ~13 days ago and `30m` as now — so git-rest renders the expiry as `<seconds>.seconds.ago` (for example `15m` → `900.seconds.ago`).
- The schedule anchor and restart semantics stay as documented: `.git/git-rest-repack-last-run`, stamped before the repack starts.
- The existing repack log lines and metrics stay documented (`git-rest: scheduled repack started` / `finished` / `failed`, `git_rest_git_operation_duration_seconds{operation="repack"}`, `git_rest_git_operation_errors_total{conflict="",operation="repack"}`), and the prune adds `git-rest: scheduled repack prune started`, `git-rest: scheduled repack prune finished`, and `git-rest: scheduled repack prune failed`, timed in `git_rest_git_operation_duration_seconds{operation="prune"}` with a failure incrementing `git_rest_git_operation_errors_total{conflict="",operation="prune"}`.
- A prune failure is logged and counted, never fails the repack or stops the loop, and leaves the unreachable objects loose until the next tick.
- The helm chart renders `REPACK_INTERVAL` from a per-vault `vaults[].repackInterval` value; unset renders no env var (keep this sentence; no chart change in this spec).

2.3 Do not change any other section of `docs/deployment.md`.

## 3. `CHANGELOG.md`

3.1 Add a `## Unreleased` section above the current top released section (`## v0.52.0`), after the SemVer preamble, with exactly one bullet:

```
- feat: prune unreachable loose objects older than `--prune-expire` (`PRUNE_EXPIRE`, default `15m`) after each scheduled repack, rendered to git as `<seconds>.seconds.ago` and measured under `operation="prune"`
```

3.2 Do not touch any released section.

## 4. Out of scope

4.1 Do NOT edit any Go file, `helm/` file, or `bborbe/nuke` file in this prompt.

4.2 Before finishing, re-run the commands in `<verification>` and confirm they pass; walk AC5 against the change.
</requirements>

<constraints>
- Docs-only change: only `docs/deployment.md`, `README.md`, and `CHANGELOG.md` change in this prompt.
- No change to the gc loop, the gc marker, the repack interval, the repack marker, or any code; the prune runs only with the repack loop (`--repack-interval` > 0).
- The documented default is `15m`, the documented rendering is `<seconds>.seconds.ago` (never a Go duration string), and the approxidate gotcha (`15m` parses as ~13 days ago, `30m` as now) is stated.
- No new chart value and no nuke values change.
- Do NOT commit — dark-factory handles git.
- Existing tests must still pass.
- There is no repo-root `CLAUDE.md` in this worktree (`.gitignore` lists `/CLAUDE.md`); the project conventions are restated in these constraints.
</constraints>

<verification>
Run from the repository root inside the container:

```
make precommit
```

Structural checks for AC5 (all must exit 0):

```
grep -qF 'PRUNE_EXPIRE' README.md
grep -qF 'prune-expire' README.md
grep -qF 'PRUNE_EXPIRE' docs/deployment.md
grep -qF 'prune-expire' docs/deployment.md
grep -qF 'git prune' docs/deployment.md
grep -qF '15m' docs/deployment.md
grep -qF '.seconds.ago' docs/deployment.md
grep -qF '900.seconds.ago' docs/deployment.md
grep -qF 'approxidate' docs/deployment.md
grep -qF 'git-rest: scheduled repack prune failed' docs/deployment.md
grep -qF 'git_rest_git_operation_errors_total{conflict="",operation="prune"}' docs/deployment.md
grep -qF 'git_rest_git_operation_duration_seconds{operation="prune"}' docs/deployment.md
test "$(grep -c '^## Unreleased$' CHANGELOG.md)" = 1
test "$(awk '/^## /{sec=$0} /prune-expire/{print sec; exit}' CHANGELOG.md)" = "## Unreleased"
```

Also confirm the old sentence claiming the repack runs without prune is gone:

```
! grep -qF 'without `-a`/`-A`, prune' docs/deployment.md
```

Do not report a pass without having run them in this session.
</verification>
