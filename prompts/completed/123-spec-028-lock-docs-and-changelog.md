---
status: completed
spec: [028-lock-commit-path]
summary: Added docs/locks.md and documented the lock endpoints, flags, metrics and changelog entry across docs/api.md, README.md, docs/deployment.md and CHANGELOG.md.
execution_id: 4e3ff782-f253-59bb-8190-b06c9cb8474e-exec-123-spec-028-lock-docs-and-changelog
dark-factory-version: dev
created: "2026-12-23T16:54:53Z"
queued: "2026-12-24T08:14:15Z"
started: "2026-12-24T12:15:20Z"
completed: "2026-12-24T12:20:40Z"
---

# Lock path documentation and changelog

<summary>
- A new `docs/locks.md` documents the lock fields, the three lock endpoints with request/response bodies and status codes, the skew margin, the four push-metric series and the lock-attempt counter.
- `docs/api.md` lists the three lock endpoints in its endpoint table and describes them.
- `README.md` documents the three new flags in its configuration table.
- `docs/deployment.md` documents the four push-metric series and the lock-attempt counter in its metrics table.
- `CHANGELOG.md` gains a `## Unreleased` section carrying the lock-work entry.
</summary>

<objective>
Implement the documentation part of Desired Behavior 9 of spec `028-lock-commit-path`: `docs/locks.md`, `docs/api.md`, `README.md`, `docs/deployment.md` and the `CHANGELOG.md` `## Unreleased` entry, covering the documentation checks of AC12 and AC14.
</objective>

<context>
Read before changing anything:

- `specs/in-progress/028-lock-commit-path.md` — Desired Behavior 1–12, Constraints, Failure Modes, Security / Abuse Cases, AC12, AC14.
- `prompts/1-spec-028-lock-config-and-endpoints.md` — the flags, endpoints, status codes, error codes and lock fields implemented in prompt 1.
- `prompts/2-spec-028-lock-write-guard-and-resolver.md` — the `422` `LOCK_FIELDS_READONLY` guard and the remote-wins resolver rule.
- `prompts/5-spec-028-lock-push-metrics.md` — the exact metric names and labels.
- `docs/api.md` — endpoint table and section style.
- `docs/deployment.md` — the metrics tables and the "Claim refs" / "Write coalescing" sections.
- `README.md` — the Configuration table.
- `CHANGELOG.md` — the current top section (a released `## vX.Y.Z` heading; there is no `## Unreleased`).

Coding guides (in-container paths):

- `/home/node/.claude/plugins/marketplaces/coding/docs/documentation-guide.md`
- `/home/node/.claude/plugins/marketplaces/coding/docs/changelog-guide.md`
</context>

<requirements>

## 1. `docs/locks.md` (new file)

Write the lock-path contract document. It must cover, with the exact literal strings named:

- **Lock fields** in a task file's YAML frontmatter: `lock_cluster`, `lock_job`, `lock_id`, `lock_valid_until` (quoted RFC3339) and `lock_keys` (list of strings). A lock commit changes only these five fields; the rest of the file stays byte-identical. Caller-supplied values are YAML-quoted/escaped so no value can inject frontmatter keys. Unknown `lock_*` keys are ignored by the check; an unparseable `lock_valid_until` is treated as live (fail closed).
- **Liveness and skew**: a lock is live while `lock_valid_until + S >= now` and expired only when `lock_valid_until + S < now`, with the literal phrase `S = 2 minutes` (a constant, not a flag). The holder-side rule belongs to the executor and is out of scope.
- **The three endpoints** under `/api/v1/locks` (use the exact path `/api/v1/locks/{path}`):
  - `POST /api/v1/locks/{path}` — take. Request body `{"lock_cluster":"...","lock_job":"...","lock_id":"...","lock_valid_until":"<RFC3339>","lock_keys":["task/..."]}` (all five required and non-empty; `lock_valid_until` valid RFC3339 later than now on git-rest's clock; `lock_keys` non-empty list of non-empty strings). Response `200` `{"lock_id":"...","lock_valid_until":"...","head_sha":"..."}`. One commit on the fetched remote head, pushed without force; never merged. A live lock held by the same task file with a different `lock_id`, or by another live task file in the same live folder with an intersecting `lock_keys` entry, blocks the take. A repeat take carrying the same live `lock_id` is idempotent and writes no new commit. A rejected push drops the commit and retries up to 5 attempts with jittered backoff; a lost push reply is resolved by fetching and inspecting the remote for the caller's own `lock_id`. `400` invalid body or path; `404` task file absent at the fetched head; `409` with `error.code` `LOCK_HELD` and top-level `lock_id`, `lock_valid_until`, `lock_keys` of the blocking lock, or `error.code` `LOCK_CONFLICT` when the attempts are exhausted; `422` with `error.code` `MISSING_FRONTMATTER` when the task file has no `---` frontmatter block; `503` when the repository has no remote, the fetch fails, or a push fails for a non-rejection reason and the outcome cannot be resolved.
  - `DELETE /api/v1/locks/{path}?lock_id=<id>` — release. The fetched task file's `lock_id` must equal the query `lock_id`; removes the five `lock_*` keys (no empty `lock_*` lines remain) in one commit on the fetched head, pushed without force, with the same drop-on-rejection, lost-reply and bounded-retry rule. Response `200` `{"head_sha":"..."}`; `400` missing `lock_id` or invalid path; `404` file absent; `409` `error.code` `LOCK_ID_MISMATCH` or `LOCK_CONFLICT`; `503` fetch/push failure.
  - `GET /api/v1/locks/{path}` — read. Runs `git fetch origin <served-branch>` bounded by `--lock-fetch-timeout` (default `5s`) and reads the task file at the fetched remote head; returns `200` `{"lock_id":"...","lock_valid_until":"...","head_sha":"..."}` (empty `lock_id` and `lock_valid_until` when the file carries no lock fields) and never file contents. A fetch error returns `503` with an error and no lock data (fail closed); `404` absent; `400` invalid path.
- **Live folder and cost**: the live folder is the directory of the requested task path; its direct `*.md` children are the live task files. The live-lock index is incremental: a full read happens only at the first check or when the old checked head is gone; every other check reads only the files changed between the last checked head and the fetched head.
- **Ordinary-write guard and merge rule**: with `--lock-enabled=true` an ordinary `POST /api/v1/files/{path}` that sets, changes or removes any `lock_*` field relative to both the file on disk and the last fetched remote head returns `422` with `error.code` `LOCK_FIELDS_READONLY` and leaves the file unchanged; a write whose lock fields equal the file on disk or the last fetched remote head's copy is accepted (the lag windows after a take and after a release). A merge conflict over lock fields resolves to the remote side's `lock_*` fields verbatim (never a union of `lock_keys`). The ordinary `DELETE` path is unchanged.
- **Off by default**: `--lock-enabled` (`LOCK_ENABLED`, default `false`) — when false the lock endpoints answer `404` and no lock code path runs; its consumer is the migration which deploys with the flag off and enables it with the new executors. `--lock-fetch-timeout` (`LOCK_FETCH_TIMEOUT`, default `5s`) bounds the lock fetch; `--cluster` (`CLUSTER`, default `unknown`) is the `cluster` metric label. The lock endpoints sit behind the same gateway-secret middleware as `/api/v1/*`.
- **Metrics**: the four push-metric series `git_rest_push_lock_wait_seconds`, `git_rest_push_git_run_seconds`, `git_rest_push_bytes_sent`, `git_rest_push_reply_seconds` (labels `cluster`, `branch`; every push, ordinary and lock), and the lock-attempt counter `git_rest_lock_attempts_total{cluster,branch,result}` with `result` in `won`, `rejected`, `held`, `exhausted`, `lost_reply`.

## 2. `docs/api.md`

2.1 Add three rows to the endpoint table (exact method and path text, so `/api/v1/locks` appears at least three times in the file):

```
| `POST` | `/api/v1/locks/{path}` | Take a task-file lock (one commit on the fetched remote head, pushed without force) |
| `GET` | `/api/v1/locks/{path}` | Read the lock at the fetched remote head |
| `DELETE` | `/api/v1/locks/{path}?lock_id=<id>` | Release a task-file lock by its holder lock id |
```

2.2 Add a short "## Lock Endpoints" section after the Claim Refs section (or before it) summarising the request/response bodies, the `200`/`400`/`404`/`409`/`422`/`503` statuses, the `LOCK_HELD` / `LOCK_CONFLICT` / `LOCK_ID_MISMATCH` / `MISSING_FRONTMATTER` / `LOCK_FIELDS_READONLY` error codes, that the endpoints answer `404` when `--lock-enabled=false`, and linking to [docs/locks.md](locks.md) for the full contract.

2.3 In the "Write File" status table add the `422` row: "`422` | Lock path enabled and the write sets, changes or removes a `lock_*` field relative to both disk and the last fetched remote head (`error.code` `LOCK_FIELDS_READONLY`)" (keep the existing `422` frontmatter row).

## 3. `README.md`

3.1 Add three rows to the Configuration table (exact flag and env names):

```
| `--lock-enabled` | `LOCK_ENABLED` | no | `false` | Enable the task-file lock endpoints and lock code path; `false` answers `404` on `/api/v1/locks/*` |
| `--lock-fetch-timeout` | `LOCK_FETCH_TIMEOUT` | no | `5s` | Timeout for the lock path's fetch of the served branch |
| `--cluster` | `CLUSTER` | no | `unknown` | Cluster label for the push and lock-attempt metrics |
```

3.2 Add one bullet under Features naming the task-file lock endpoints (`/api/v1/locks/{path}` take/release/read, off by default).

## 4. `docs/deployment.md`

4.1 In the Monitoring section add a "### Task-file locks" subsection with a metrics table naming, with exact series names:

- `git_rest_push_lock_wait_seconds{cluster,branch}`
- `git_rest_push_git_run_seconds{cluster,branch}`
- `git_rest_push_bytes_sent{cluster,branch}`
- `git_rest_push_reply_seconds{cluster,branch}`
- `git_rest_lock_attempts_total{cluster,branch,result}` with `result` in `won`, `rejected`, `held`, `exhausted`, `lost_reply`

State that every push (ordinary and lock) records the four parts, that lock-wait plus git-run equals the observed push duration, that the reply is a sub-interval of git run, and that `--cluster` supplies the `cluster` label and the served branch supplies `branch`.

## 5. `CHANGELOG.md`

5.1 `origin/master` carries no `## Unreleased` heading (the release bot renames it to `## vX.Y.Z` and does not re-add it). Create `## Unreleased` directly above the first `## v` heading, with exactly one bullet that names the lock work and contains the word `lock` (e.g.):

```
## Unreleased

- feat: add the task-file lock path behind `--lock-enabled`: take, release and read endpoints under `/api/v1/locks/`, lock commits pushed fast-forward and never merged, the ordinary-write lock-field guard (`422` `LOCK_FIELDS_READONLY`), remote-wins lock fields in conflict resolution, the incremental live-lock index, the four-part push metric and the `git_rest_lock_attempts_total` counter
```

5.2 Leave every released `## vX.Y.Z` section untouched; exactly one `## Unreleased` section must remain.

</requirements>

<constraints>
- Do not change code in this prompt; documentation and CHANGELOG only.
- The literal strings required by AC12 must appear in the files: in `docs/locks.md` all of `lock_cluster lock_job lock_id lock_valid_until lock_keys LOCK_HELD LOCK_CONFLICT LOCK_ID_MISMATCH LOCK_FIELDS_READONLY git_rest_lock_attempts_total git_rest_push_lock_wait_seconds git_rest_push_git_run_seconds git_rest_push_bytes_sent git_rest_push_reply_seconds 'S = 2 minutes' 422 503 /api/v1/locks`.
- `docs/api.md` lists a `POST`, a `GET` and a `DELETE` row for `/api/v1/locks/{path}` and `grep -c '/api/v1/locks' docs/api.md` returns ≥ 3.
- `README.md` names `--lock-enabled`, `--lock-fetch-timeout` and `--cluster`; `docs/deployment.md` names the four push-metric series and `git_rest_lock_attempts_total`.
- `CHANGELOG.md` has exactly one `## Unreleased` section and its bullet names the lock work; do not touch a released section.
- Do NOT commit — dark-factory handles git.
- `make precommit` exits 0.
</constraints>

<verification>
Run from the repository root inside the container:

```
make precommit
```

Must exit 0. Then every line must print `ok`:

```
for t in lock_cluster lock_job lock_id lock_valid_until lock_keys LOCK_HELD LOCK_CONFLICT LOCK_ID_MISMATCH LOCK_FIELDS_READONLY git_rest_lock_attempts_total git_rest_push_lock_wait_seconds git_rest_push_git_run_seconds git_rest_push_bytes_sent git_rest_push_reply_seconds 'S = 2 minutes' 422 503 /api/v1/locks; do grep -q "$t" docs/locks.md || exit 1; done && echo ok
test "$(grep -c '/api/v1/locks' docs/api.md)" -ge 3 && echo ok
grep -q 'POST' docs/api.md && grep -q 'GET' docs/api.md && grep -q 'DELETE' docs/api.md && echo ok
grep -q -- '--lock-enabled' README.md && grep -q -- '--lock-fetch-timeout' README.md && grep -q -- '--cluster' README.md && echo ok
for t in git_rest_push_lock_wait_seconds git_rest_push_git_run_seconds git_rest_push_bytes_sent git_rest_push_reply_seconds git_rest_lock_attempts_total; do grep -q "$t" docs/deployment.md || exit 1; done && echo ok
test "$(grep -c '^## Unreleased$' CHANGELOG.md)" = "1" && echo ok
awk '/^## Unreleased/{f=1;next} /^## v/{f=0} f && /lock/' CHANGELOG.md | grep -q . && echo ok
```
</verification>
