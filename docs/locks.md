# Task-File Locks

Task-file locks are per-task leases stored in the task file's YAML frontmatter.
They live under `/api/v1/locks` and are off by default: with
`--lock-enabled=false` (the default) the lock endpoints answer `404` and no
lock code path runs. The migration that introduces the new executors deploys
with the flag off and turns it on together with them.

## Lock fields

A lock is carried by five fields in a task file's YAML frontmatter:

| Field | Type | Meaning |
|-------|------|---------|
| `lock_cluster` | string | Cluster that took the lock |
| `lock_job` | string | Job that took the lock |
| `lock_id` | string | Unique holder id; the fence checked on release |
| `lock_valid_until` | quoted RFC3339 string | Expiry instant |
| `lock_keys` | list of strings | Keys the lock excludes, e.g. `task/...` |

A lock commit changes only these five fields. The rest of the file — body,
other frontmatter keys and their order — stays byte-identical. Caller-supplied
values are YAML-quoted/escaped before writing, so a value containing newlines
or YAML metacharacters cannot inject frontmatter keys; `lock_keys` entries are
written as YAML strings.

The check ignores unknown `lock_*` keys. An unparseable `lock_valid_until` is
treated as live (fail closed).

## Liveness and skew

A lock is live while `lock_valid_until + S >= now` and expired only when
`lock_valid_until + S < now`, where `S = 2 minutes` is a constant, not a flag.
The skew margin absorbs clock differences between clusters. The holder-side
rule belongs to the executor and is out of scope here.

## Endpoints

All three endpoints sit behind the same gateway-secret middleware as the rest
of `/api/v1/*`.

### Take — `POST /api/v1/locks/{path}`

Request body:

```json
{
  "lock_cluster": "...",
  "lock_job": "...",
  "lock_id": "...",
  "lock_valid_until": "<RFC3339>",
  "lock_keys": ["task/..."]
}
```

All five fields are required and non-empty. `lock_valid_until` must be valid
RFC3339 later than `now` on git-rest's clock; `lock_keys` must be a non-empty
list of non-empty strings.

The endpoint fetches the served branch, checks the fetched snapshot, builds
one commit carrying the five fields on the fetched remote head, and pushes it
without force. The commit is never merged.

The repository mutex is held only for the fetch, the blocker check and the
commit construction, and is released before the push; the push runs without the
repository mutex, so a waiting background flush, pull or ordinary write acquires
it and completes while a lock push is in flight.

The take is blocked when:

- the task file has a live lock with a different `lock_id`; or
- another live task file in the same live folder has a live lock with an
  intersecting `lock_keys` entry.

A repeat take carrying the same live `lock_id` is idempotent: it returns `200`
with `head_sha` equal to the fetched remote head and writes no new commit.

A rejected push drops the commit and retries with a fresh fetch, up to 5
attempts with jittered backoff. A lost push reply is resolved by fetching the
served branch and inspecting the remote for the caller's own `lock_id`.

Response `200`:

```json
{"lock_id":"...","lock_valid_until":"...","head_sha":"..."}
```

The body also carries the task file's `status` and `phase` values at the
fetched head.

Statuses:

| Status | Meaning |
|--------|---------|
| `200` | Lock taken (or idempotent repeat) |
| `400` | Invalid body or path |
| `404` | Task file absent at the fetched head |
| `409` | Live lock blocks the take: `error.code` `LOCK_HELD`, with top-level `lock_id`, `lock_valid_until` and `lock_keys` of the blocking lock |
| `409` | Attempts exhausted, or `lock_valid_until` passed between retry attempts: `error.code` `LOCK_CONFLICT` |
| `413` | Request body too large |
| `422` | Task file has no `---` frontmatter block: `error.code` `MISSING_FRONTMATTER` |
| `503` | Repository has no remote, the fetch fails, or a push fails for a non-rejection reason and the outcome cannot be resolved |

### Release — `DELETE /api/v1/locks/{path}?lock_id=<id>`

The fetched task file's `lock_id` must equal the query `lock_id`. Release
removes the five `lock_*` keys — no empty `lock_*` lines remain — in one commit
on the fetched head, pushed without force, with the same drop-on-rejection,
lost-reply and bounded-retry rule as take.

The repository mutex is held for the fetch and the commit construction and is
released before the push; the push runs without the repository mutex, exactly
as for take.

Response `200`:

```json
{"head_sha":"..."}
```

Statuses:

| Status | Meaning |
|--------|---------|
| `200` | Lock released |
| `400` | Missing `lock_id` or invalid path |
| `404` | File absent at the fetched head |
| `409` | `lock_id` does not match: `error.code` `LOCK_ID_MISMATCH` |
| `409` | Attempts exhausted: `error.code` `LOCK_CONFLICT` |
| `503` | Fetch or push failure |

### Read — `GET /api/v1/locks/{path}`

The read runs `git fetch origin <served-branch>` bounded by
`--lock-fetch-timeout` (default `5s`) and reads the task file at the fetched
remote head. It never returns file contents.

Response `200`:

```json
{"lock_id":"...","lock_valid_until":"...","head_sha":"..."}
```

`lock_id` and `lock_valid_until` are empty when the file carries no lock
fields. The body also carries `lock_job`, `status` and `phase` at the fetched
head.

Statuses:

| Status | Meaning |
|--------|---------|
| `200` | Lock state at the fetched remote head |
| `400` | Invalid path |
| `404` | File absent at the fetched head |
| `503` | Fetch error — an error and no lock data (fail closed) |

## Live folder and cost

The live folder is the directory of the requested task path; its direct `*.md`
children are the live task files. The live-lock index is incremental: a full
read happens only at the first check or when the old checked head is gone.
Every other check reads only the files changed between the last checked head
and the fetched head.

## Ordinary-write guard and merge rule

With `--lock-enabled=true`, an ordinary `POST /api/v1/files/{path}` that sets,
changes or removes any `lock_*` field relative to both the file on disk and the
last fetched remote head returns `422` with `error.code`
`LOCK_FIELDS_READONLY` and leaves the file unchanged. A write whose lock fields
equal the last fetched remote head's copy is accepted unchanged. A write whose
lock fields equal the working copy's copy — the lag windows after a take and
after a release, where the working tree still holds the pre-lock or pre-release
page because the lock commit never touched it — is accepted and rewritten to
carry the remote head's `lock_*` fields verbatim (removed when the remote head
carries none), so a stale-copy write can never set, change or remove the live
remote lock. When the remote head differs from the working copy only in lock
fields, the served branch fast-forwards to the remote head before the write
commits, so the write lands on top of the lock commit and pushes as a
fast-forward. A write whose lock fields equal the working copy's copy from
before a pull merge or fast-forward that changed nothing but the lock fields on
that path is likewise accepted and rewritten to carry the remote head's `lock_*`
fields verbatim (removed when the remote head carries none). The pre-merge copy
is kept only for paths whose merge changed only lock fields, for at most 60
seconds and 256 paths; a merge that changed any other field or the body records
nothing, so a stale write can never overwrite newer content. A copy whose lock
fields cannot be determined (unreadable disk
file, unknown remote head, or a file that cannot be read at that head) never
counts as a match, so the guard fails closed. A page whose frontmatter YAML
does not parse is compared by its raw `lock_*` lines: a broken page without
such lines stays writable; raw lock lines match nothing parsed, so they can
neither be planted, changed nor removed.

A merge conflict over lock fields resolves to the remote side's `lock_*` fields
verbatim, never a union of `lock_keys`. The ordinary `DELETE` path is
unchanged.

With the lock path enabled, a frontmatter conflict whose region carries
`lock_*` keys resolves instead of quarantining: the `lock_*` keys are left to
the remote side's copy (so a remote lock release removes them and a live remote
lock is kept verbatim), the remaining keys follow the scalar rules, and a side
left empty by the remote release is allowed.

## Pull and flush mutex rule

The pull and flush paths hold the repository mutex only for their local work — the fetch, the merge and the commit construction — and release it before every push: the pull's local-ahead push, merge-and-push and resolved-conflict push, and the flush's push. The dirty-tree rescue push keeps the mutex held across the push and the reset that follows it, so a write arriving during the rescue cannot be staged and then wiped by the reset; pending writes are committed before a pull or push-retry merge, so an acknowledged write is never sent to the rescue reset. The mutex is re-acquired for each push retry's fetch-and-merge and released again before the retried push, and the mutex is held again before the pull or flush returns to its caller. A lock take, lock release, flush or ordinary write waiting for the mutex therefore acquires it and completes while a pull or flush push is in flight. The ordinary-write, delete, recover-pending-writes and claim-ref pushes keep their current scope and hold the mutex across the push and its retries.

## Configuration

| Flag | Env | Default | Meaning |
|------|-----|---------|---------|
| `--lock-enabled` | `LOCK_ENABLED` | `false` | Enable the lock endpoints and lock code path. When false, `/api/v1/locks/*` answers `404` and no lock code path runs. |
| `--lock-fetch-timeout` | `LOCK_FETCH_TIMEOUT` | `5s` | Bounds the lock path's fetch of the served branch |
| `--cluster` | `CLUSTER` | `unknown` | Supplies the `cluster` metric label |

## Metrics

Every push — ordinary and lock — records four separate series with labels
`cluster` and `branch`:

| Series | Meaning |
|--------|---------|
| `git_rest_push_lock_wait_seconds` | Time blocked on the repository mutex before the push starts; for a lock push, the wait for its fetch-and-commit acquisition; for a pull or flush push, the wait for its fetch-and-merge acquisition |
| `git_rest_push_git_run_seconds` | Duration of the `git push` subprocess |
| `git_rest_push_bytes_sent` | Size of the pushed pack in bytes |
| `git_rest_push_reply_seconds` | Time from the request reaching the remote to the ref-update answer |

Lock attempts are counted by outcome in
`git_rest_lock_attempts_total{cluster,branch,result}`, with `result` in `won`,
`rejected`, `held`, `exhausted`, `lost_reply`.
