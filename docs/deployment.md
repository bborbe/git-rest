# Deployment Guide

How to deploy git-rest. Two common shapes: standalone binary and Kubernetes StatefulSet.

## Standalone Binary

### Local-only mode

No remote, no SSH — git-rest runs a local `git init` and keeps commits on disk only. Useful for testing and single-node deployments.

```bash
git-rest --repo /data --listen :8080
```

On startup:

1. Create `/data` if it doesn't exist.
2. If `/data/.git` is missing, run `git init`.
3. Serve the HTTP API. Writes commit locally, no push.

### Remote-backed mode

Pass a remote URL + SSH key. git-rest clones on startup and pushes coalesced write bursts (see `### Write coalescing` below), or immediately on a delete.

```bash
git-rest \
  --repo /data \
  --listen :8080 \
  --git-remote-url git@github.com:owner/repo.git \
  --git-ssh-key /ssh/id_ed25519 \
  --git-user-name git-rest \
  --git-user-email git-rest@example.com \
  --pull-interval 30s
```

Prerequisites:

- The SSH key must have write access to the remote (GitHub "Deploy key" with write, or a PAT-authorised key).
- `known_hosts` is handled by the embedded SSH client; no manual config needed.
- `/data` must be writable by the process user.

### Write coalescing

A write returns once its content is on disk and staged — no commit or push happens inside the request. A background flusher commits and pushes the accumulated writes once per window, and a pull cycle flushes pending writes before merging. Set `--write-coalesce=false` to restore the previous synchronous write-commit-push behaviour; that is the rollback lever.

| Flag | Env | Default | Meaning |
|------|-----|---------|---------|
| `--write-coalesce` | `WRITE_COALESCE` | `true` | Coalesce file writes into one commit and one push per window. `false` restores the synchronous write-commit-push path on every request. |
| `--write-coalesce-delay` | `WRITE_COALESCE_DELAY` | `30s` | Flush after the pending set has been quiet for this long. |
| `--write-coalesce-max-delay` | `WRITE_COALESCE_MAX_DELAY` | `120s` | Flush when the oldest pending write is this old, even under a continuous write stream. |

On SIGTERM the process flushes and pushes pending writes before exiting, bounded by a 10 s deadline; a flush cut short logs `git-rest: flush deadline exceeded`. A pull cycle runs its pre-merge flush in its own goroutine on its own budget (`--flush-timeout` / `FLUSH_TIMEOUT`, the chart value `flushTimeout`, default `10m`), independent of the pull budget (`--pull-timeout` / `PULL_TIMEOUT`, the chart value `pullTimeout`, or the 60 s startup ceiling): the retry fetch after a rejected push can take minutes while the server builds the pack, far longer than the pull budget allows. The pull waits for the flush only until its own context expires; a flush still running at the pull deadline logs `git-rest: pull skipped: flush still running at pull deadline`, keeps running on its budget, and the next pull cycle picks up its result. While the flush holds the repository lock, every other repository operation (the HTTP file routes, the shutdown flush) waits only until its own context ends and then fails with a context error instead of blocking behind the flush. A flush cut by its own budget logs `git-rest: flush deadline exceeded`. A flush that committed keeps its commit when the push fails — whether the remote rejected it or the flush was cut at its own deadline: HEAD is never moved below the commit, the working tree and index stay clean, the pending set is cleared, and one WARN `git-rest: flush push failed, commit retained` names the retained commit's SHA and its path count. The next pull delivers that retained commit through its ordinary state machine — pushing it when the remote has not moved, or merging and resolving it when it has — so a failed push never discards a write and a modify/modify divergence reaches the conflict machinery. Every pull cycle logs `git-rest: pull budget pull_start=… pull_deadline=… flush_timeout=…`; `pull_deadline=none` when the context carries no deadline. On boot, paths left staged by a crash are committed and pushed before the HTTP server starts listening, logging `git-rest: recovered pending writes` with the path count.

## Kubernetes

Pattern: **one StatefulSet per repo**. Each vault/repo becomes a named service (e.g. `vault-obsidian-trading`), with a dedicated PVC and a secret holding the SSH key.

Reference deployment: `$HOME/code/nuke/git-rest/` (see the [`nuke` repository](https://github.com/bborbe/nuke)).

### Required manifests

| Manifest | Purpose |
|----------|---------|
| `StatefulSet` | Pod running git-rest, mounts PVC at `/data` and SSH key at `/ssh` |
| `Service` | ClusterIP exposing port `9090` |
| `Secret` | `ssh-key` entry with the deploy private key |

### StatefulSet essentials

```yaml
apiVersion: apps/v1
kind: StatefulSet
metadata:
  name: vault-<repo>
spec:
  replicas: 1
  serviceName: vault-<repo>
  template:
    spec:
      containers:
        - name: service
          image: bborbe/git-rest:v0.12.0
          env:
            - name: LISTEN
              value: ':9090'
            - name: REPO
              value: '/data'
            - name: GIT_REMOTE_URL
              value: 'git@github.com:owner/repo.git'
            - name: GIT_SSH_KEY
              value: '/ssh/id_ed25519'
            - name: GIT_USER_NAME
              value: 'vault-<repo>'
            - name: GIT_USER_EMAIL
              value: 'vault-<repo>@example.com'
            - name: PULL_INTERVAL
              value: '30s'
            - name: PULL_TIMEOUT
              value: '60s'
            - name: FLUSH_TIMEOUT
              value: '10m'
            - name: VAULT_WRITE_MODE
              value: 'true'  # set on vault-write pods; omit (or 'false') for human-touched repo pods
          ports:
            - containerPort: 9090
              name: http
          startupProbe:
            httpGet: { path: /healthz, port: 9090 }
            initialDelaySeconds: 10
            periodSeconds: 10
            timeoutSeconds: 5
            failureThreshold: 30  # 10 + 30*10 = ~5 min for the initial clone
            successThreshold: 1
          livenessProbe:
            httpGet: { path: /healthz, port: 9090 }
            initialDelaySeconds: 30
          readinessProbe:
            httpGet: { path: /readiness, port: 9090 }
            initialDelaySeconds: 15
          volumeMounts:
            - { name: datadir, mountPath: /data }
            - { name: ssh-key, mountPath: /ssh, readOnly: true }
      volumes:
        - name: ssh-key
          secret:
            secretName: vault-<repo>
            items:
              - { key: ssh-key, path: id_ed25519, mode: 0600 }
  volumeClaimTemplates:
    - metadata: { name: datadir }
      spec:
        accessModes: [ReadWriteOnce]
        resources:
          requests: { storage: 1Gi }
```

### Replicas must stay at 1

git-rest owns a local git working tree. Running multiple replicas against the same PVC will cause lock contention and conflicting commits. Use one pod per repo; scale horizontally by deploying separate StatefulSets for separate repos.

### PVC sizing

The PVC holds the full cloned repo. Size it to the repo's on-disk footprint plus headroom for growth. A vault of a few thousand markdown files fits comfortably in `1Gi`.

### SSH key provisioning

1. Generate a key: `ssh-keygen -t ed25519 -f deploy-key -N ''`.
2. Add the public key to the target repo as a **Deploy key with write access**.
3. Store the private key in your secret manager (e.g. TeamVault).
4. Inject it into the Kubernetes secret as the `ssh-key` entry.

The volume must mount with `mode: 0600` — OpenSSH rejects world-readable private keys.

### Health & readiness

- `livenessProbe` → `/healthz`: restarts the pod if the HTTP server hangs.
- `readinessProbe` → `/readiness`: removes the pod from the Service only when the served repository path is missing or unreadable. Sync failures — a rejected push, a failed fetch, a merge conflict — do not affect readiness; they stay visible in the pod log and in `git_rest_git_operation_errors_total`.

A `startupProbe` on `/healthz` gives the initial clone a budget, and Kubernetes does not run the liveness or readiness probe until it passes — so the liveness `initialDelaySeconds` is not the knob for a slow first clone.

The budget is configurable and defaults to about five minutes:

```yaml
startupProbe:
  initialDelaySeconds: 10
  periodSeconds: 10
  timeoutSeconds: 5
  failureThreshold: 30     # budget = 10 + 30*10 = ~5 min
```

⚠️ **Raise `failureThreshold` for a repository whose first clone cannot finish in five minutes.** A vault repo runs to hundreds of megabytes, and a home uplink will not move that in time. Measured 2026-11-01 on `bborbe/obsidian-openclaw` (~480 MB): the clone was still running at 308 s, the probe gave up, the container was killed, and `git clone` left a partial `.git` that the next start's `cloneIfNeeded` accepted — so the pod reported `1/1 Ready` while serving an **empty working tree**, permanently. A generous budget costs nothing on the failure path: a clone that genuinely fails exits the container immediately, so the threshold only bounds how long a *successful but slow* clone may take.

### Garbage collection

git-rest disables git's auto-maintenance at startup (`gc.auto=0`, `maintenance.auto=false` in the repository config) and runs one `git gc` every `--gc-interval` (default `24h`; `0` disables it). git's own triggers are evaluated inside every commit, fetch and merge, and on a large repository in a CPU-limited container they can start one gc after another; a fixed schedule cannot. The schedule is anchored on the last gc attempt, recorded as the modification time of `.git/git-rest-gc-last-run` and stamped before the gc starts, and not on process start. A pod restarted more often than the interval therefore still collects: after a restart it waits only the remainder of the interval, and runs at once when the last attempt is older than that. A gc that fails or takes the pod down with it is retried one interval later, never at the next start. A repository with no record is stamped at first start, which puts its first gc one full interval away. Each run logs `git-rest: scheduled gc started` and `git-rest: scheduled gc finished` (or `scheduled gc failed`), does not block file reads or writes, and is timed in `git_rest_git_operation_duration_seconds{operation="gc"}`.

git-rest can also run an incremental repack every `--repack-interval` (`REPACK_INTERVAL`, default `0`, disabled) that executes `git repack -d`, which packs the loose objects into a new pack and deletes the loose copies, without `-a`/`-A`, reflog expiry, or pack-refs. After `git repack -d`, each repack tick runs `git prune --expire=<seconds>.seconds.ago` to remove unreachable loose objects older than `--prune-expire` (`PRUNE_EXPIRE`, default `15m`); unreachable objects younger than the expiry — including in-flight lock commits — are kept. The prune runs only inside a repack tick: `--repack-interval=0` means no repack and no prune, and a `--prune-expire` below 1s (which would floor to `--expire=0.seconds.ago` and prune everything, including in-flight lock commits) is rejected at startup when `--repack-interval` is greater than 0. git's `--expire` takes an approxidate, not a Go duration — `15m` is parsed as ~13 days ago and `30m` as now — so git-rest renders the expiry as `<seconds>.seconds.ago` (for example `15m` → `900.seconds.ago`) and never passes a Go duration string. The schedule is anchored on `.git/git-rest-repack-last-run`, stamped before the repack starts, with the same restart semantics as the gc marker: a restart waits only the remainder of the interval, an overdue attempt runs at once, a repository with no record is stamped at first start, and an unreadable or future marker waits one full interval. Each run logs `git-rest: scheduled repack started` and `git-rest: scheduled repack finished` (or `git-rest: scheduled repack failed`), is timed in `git_rest_git_operation_duration_seconds{operation="repack"}`, and a failure increments `git_rest_git_operation_errors_total{conflict="",operation="repack"}`. The prune logs `git-rest: scheduled repack prune started`, `git-rest: scheduled repack prune finished`, and `git-rest: scheduled repack prune failed`, is timed in `git_rest_git_operation_duration_seconds{operation="prune"}`, and a failure increments `git_rest_git_operation_errors_total{conflict="",operation="prune"}`; a prune failure is logged and counted, never fails the repack or stops the loop, and leaves the unreachable objects loose until the next tick. The helm chart renders `REPACK_INTERVAL` from a per-vault `vaults[].repackInterval` value; unset renders no env var.

`GarbageCollect` and `Repack` are serialized on a dedicated maintenance mutex in the git client: while one holds it the other waits, the wait honours the caller's context so a cancelled waiter returns the context error without running its git command, and each releases it when it returns. `Repack` holds the mutex across both its `git repack -d` and its `git prune`. Neither takes the operation mutex that serializes file reads and writes, so reads and writes continue while either a gc or a repack runs. While the repack loop is enabled (`--repack-interval` greater than `0`), the daily gc runs `git gc --no-prune`: the repack loop's own prune (default `--prune-expire` `15m`) supersedes the gc's two-week prune, and dropping the gc's prune phase halves the time the repack loop waits for the gc. With `--repack-interval=0` (the default) the gc runs plain `git gc` with its prune exactly as before. The reason is a shallow repository (`.git/shallow` present): both `git repack` and `git prune` rewrite `.git/shallow`, and a concurrent rewrite makes the running gc die with `fatal: shallow file has changed since we read it`; the maintenance mutex prevents the two from overlapping and `--no-prune` removes the gc's prune phase. The gc logs its rendered arguments as `git-rest: git gc starting` with the arguments (`gc --no-prune` while the repack loop is enabled, `gc` without it), so an operator can see from the log whether `--no-prune` was applied.

### Resources

Baseline for a small-to-medium vault:

```yaml
resources:
  limits:   { cpu: 500m, memory: 100Mi }
  requests: { cpu: 20m,  memory: 50Mi  }
```

Raise memory if the repo is large (>100 MB working tree) or if write volume is high.

The memory reporter logs a breakdown when the Go heap exceeds `MEM_REPORT_THRESHOLD_MIB` or non-reclaimable cgroup memory (`anon`) reaches 80 % of `memory.max`, so a small-limit deployment warns as the process approaches its limit, not when page cache fills it.

### Upgrades

- New image tag → rolling restart re-pulls the image; existing PVC data is reused, so no re-clone is needed. The deployed tag is pinned by the `VERSION` variable in `$HOME/code/nuke/git-rest/Makefile`, which is the source of truth for what gets applied.
- Major config changes (e.g. new remote URL) → wipe the PVC or move the pod to a fresh PVC so bootstrap re-clones.

### Monitoring

Scrape `/metrics` with Prometheus:

```yaml
annotations:
  prometheus.io/path: /metrics
  prometheus.io/port: "9090"
  prometheus.io/scrape: "true"
```

Key metrics: request count + latency histogram, git operation durations, quarantine backlog, build info.

Write coalescing:

| Series | Meaning |
|--------|---------|
| `git_rest_write_flushes_total{outcome}` | Counter over coalesced flush attempts, `outcome` = `ok` or `error`. Pre-initialised to zero at process start. |
| `git_rest_write_coalesced_total` | Counter over writes absorbed into a coalesced batch. A three-write burst that lands as one commit increments it by 3. |
| `git_rest_write_pending` | Gauge: paths currently staged and waiting for a coalesced commit. Returns to 0 once a flush commits the batch, including when its push fails and the commit is retained. |

Baseline: 12,490 `git-rest:` commits in the trailing 24 hours on `bborbe/obsidian-openclaw`, measured 2026-10-21. Coalescing is expected to reduce this by roughly the burst ratio; a return toward the baseline means the flusher is not firing.

### Claim refs

Claim refs are documented in the [API reference](api.md#claim-refs). One counter covers them:

| Series | Meaning |
|--------|---------|
| `git_rest_ref_requests_total` | Counter over claim-ref requests, labelled `op` (`get`, `put`, `delete`) and `result` (the HTTP status code). The common op/result pairs are pre-initialised to zero at process start. |

Every vault with `alerts.enabled=true` also gets `VaultObsidian<Realm>BulkRefDelete`: `sum by (kubernetes_pod_name) (increase(git_rest_ref_requests_total{app="vault-obsidian-<name>",op="delete",result="200"}[5m])) > 100` for `2m`, severity `warning`. Measured baseline on `vault-obsidian-openclaw` over the 24 h ending 2026-10-26T19:45Z (289 five-minute datapoints): median 8, p95 47, max 81, zero above 100. The 2026-10-26 mass clear read 180 and 224. Only successful deletes count, so a failed attempt never fires it.

### Task-file locks

Task-file locks are documented in [locks.md](locks.md). Every push — ordinary
and lock — records four separate series, each labelled `cluster` (from
`--cluster`, default `unknown`) and `branch` (the served branch):

| Series | Meaning |
|--------|---------|
| `git_rest_push_lock_wait_seconds{cluster,branch}` | Time a push waited for the repository mutex before it started; for a lock push, the wait for its fetch-and-commit acquisition; for a pull or flush push, the wait for its fetch-and-merge acquisition |
| `git_rest_push_git_run_seconds{cluster,branch}` | Duration of the `git push` subprocess |
| `git_rest_push_bytes_sent{cluster,branch}` | Size of the pushed pack in bytes |
| `git_rest_push_reply_seconds{cluster,branch}` | Time from the request reaching the remote to the ref-update answer |

`git_rest_push_bytes_sent` and `git_rest_push_reply_seconds` are parsed from git's English progress output (the push runs with `LC_ALL=C`); when the output cannot be parsed (format change) they record 0 and a WARN is logged. A ref deletion pushes no pack and records 0 for both without a WARN.

The four series are measured parts, not an exact decomposition: lock-wait ends
when the repository mutex is acquired, git-run starts when the `git push`
subprocess starts (the work done under the mutex between them — fetch, commit,
commit-tree — is excluded), and the reply is a sub-interval of git run. Lock
attempts are counted by outcome:

| Series | Meaning |
|--------|---------|
| `git_rest_lock_attempts_total{cluster,branch,result}` | Counter over lock-attempt outcomes, `result` in `won`, `rejected`, `held`, `exhausted`, `lost_reply` |

### Quarantine backlog

Quarantined files accumulate under `_conflicts/` in the served repo until an operator drains them. Two series make that visible:

| Series | Meaning |
|--------|---------|
| `git_rest_quarantined_files_total` | Monotonic counter over lifetime quarantine *events*. It never decreases, so it cannot express a backlog. |
| `git_rest_quarantine_cause_total{cause}` | Monotonic counter over lifetime quarantine events, labelled by the resolver branch that caused the quarantine: `declined` (deliberate vault-api decline), `break` (merge request error), `no_three_sides`, `empty_content`, `other`. |
| `git_rest_quarantined_backlog` | Gauge: regular files currently under `_conflicts/`, counted recursively. Refreshed once per pull cycle. A missing `_conflicts/` directory reports 0; an unreadable one reports 0 and logs one WARN, and never fails a pull. |

Every vault with `alerts.enabled=true` also gets an alert, `VaultObsidian<Realm>QuarantineBacklog`: `git_rest_quarantined_backlog{app="vault-obsidian-<name>"} > <threshold>` for `1h`, severity `warning`. The threshold is the per-vault chart value `quarantineBacklogThreshold`, default `0` (alert on any quarantined file); raising it tolerates a known by-design backlog. The one-hour window keeps a single transient quarantine event from paging an operator who is already handling it.

To drain: inspect `_conflicts/` inside the pod, repair the file or deliberately discard it, then remove it from the repo. The gauge follows the directory, so a removal is reflected on the next pull cycle and the alert clears once the count falls to or below the vault's threshold (zero by default). Quarantine surfaces and preserves; the drain is a signal, not an automatic repair.

## Operational notes

- **Auto-commit noise**: with coalescing enabled (the default) a burst of writes produces one commit and one push per window. With `--write-coalesce=false` every write produces a commit as before.
- **Conflict handling**: git-rest auto-recovers from divergence (local ahead AND remote ahead, no content conflict) by rebase + push within one PullInterval. Real content conflicts during rebase leave the repo in conflicted state and require human inspection (`kubectl exec` + manual resolve, or PVC reset for recoverable churn); `/readiness` stays `200` because the pod can still serve, and the conflict is visible in the pod log and through the `VaultObsidian<Realm>RebaseConflict` alert.
- **Vault-write mode**: set `VAULT_WRITE_MODE=true` (or `--vault-write`) on pods that serve agent vault writes. The pod then uses `YAMLMergeResolver`: on a merge conflict in a markdown file with YAML frontmatter, the resolver deep-merges frontmatter keys (theirs wins on overlap) and combines bodies, producing a syntactically valid file. A **scalar frontmatter** conflict — one whose hunks lie entirely inside the frontmatter and whose lines are all single-line `key: value` scalars — is auto-resolved in place instead of quarantined: allowlisted counters (`trigger_count`, `retry_count`, `metrics_*`) take the greater integer, every other scalar takes the newer merge parent's value (a tie goes to the local side), and `git_rest_autoresolved_total` increments once per resolved path. Every other shape — non-scalar frontmatter hunks, hunks crossing the frontmatter boundary — keeps the quarantine path described below. A **duplicated top-level frontmatter key** left by a clean or resolved merge collapses to the newer merge parent's value (the older occurrence is removed); when the duplicate cannot be collapsed safely the file is quarantined instead, so a merged file always unmarshals. A **one-sided key** — a key only one side of the region carries — is resolved to the union of both sides when the merge base is readable, its frontmatter parses, and it does not carry the key, including when the other side of the region is empty, so two writers who each add a different key both keep their data; the local side's keys keep their order and the remote side's extra keys follow. When the merge base already carries the key (a delete that raced an edit) or the base stage cannot be read, the region still quarantines and a deleted key is never resurrected. A **body conflict** — one whose hunks lie entirely below the frontmatter's closing `---` — is also auto-resolved in place instead of quarantined: an empty side is replaced by the other side verbatim, identical sides are kept once, and two differing non-empty sides are joined as the local body, a blank line, then the incoming (theirs) body. Every line outside the hunks, including the whole frontmatter block and both `---` delimiters, is preserved (a task-shaped path's `phase: in_progress` alias is normalised to `phase: execution`, as on every write path), and `git_rest_body_merged_total` increments once per resolved path. On YAML parse failure or missing frontmatter delimiters, the resolver fails for that file only: the puller copies the conflicted bytes to `_conflicts/<path>.<unix-ts>.md`, restores the canonical from `HEAD`, and continues the merge, so one corrupt file no longer wedges the pod. The merge aborts only when every conflicted path fails both resolve and quarantine, or when a pre-flight guard rejects the merge — an unsafe path, or `_conflicts/` existing as a regular file. A conflicted path that already lives under `_conflicts/` is skipped and kept local: the local version stays in the tree, `git_rest_resolver_failures_total{category="nested_source"}` increments once, and the merge commits, so one already-quarantined file can never wedge a replica. A **theirs-deleted path outside `_conflicts/`** — the upstream side deleted a file the local side modified — is kept as the surviving side when the merge-base version is a sub-multiset of it (an additive-only local edit, so the deletion loses nothing), with one INFO log naming the path; a lossy or duplicate-dropping edit still quarantines. The arm runs before the configured resolver, so it applies in both modes, though under `MarkerResolver` its `git add` already stages the survivor and the arm is a no-op. Leave `VAULT_WRITE_MODE` unset (or `false`) on pods serving human-touched repos — they continue using `MarkerResolver`. Watch `git_rest_resolver_failures_total{category}` on `/metrics` to distinguish failure modes (`yaml_parse_failed`, `no_frontmatter`, `write_failed`, `git_add_failed`, `unsafe_path`, `quarantine_io_failed`, `nested_source`, `vault_api_no_three_sides`, `vault_api_error`, `vault_api_declined`, `vault_api_empty_content`).
- **Backups**: since data lives in the remote, the PVC is effectively a cache. Losing it triggers a re-clone on next bootstrap.

### Dirty working tree rescue

**Trigger.** The served repo's working tree holds uncommitted changes to tracked files while the remote has moved. Whichever sync path runs — fast-forward, the diverged merge, the push retry, or the startup sync — git refuses to clobber the working tree, so the sync aborts. Before this rescue existed, that wedged the pod indefinitely: the repository stopped advancing and consumers saw stale content until an operator restarted the pod. Readiness is decoupled from sync outcome, so the pod kept serving while its content went stale. It now self-heals within one pull interval.

**What the puller does.** On that failure it captures the whole working-tree state — staged, unstaged, deletions and untracked alike — as a commit on a `rescue/<timestamp>` branch (`rescue/20060102T150405Z`, ISO-8601 basic UTC), pushes that branch to the vault's own remote, and only after the push succeeds returns the working tree to a clean state. `git reset --hard` targets the upstream tracking ref on the fast-forward path, where HEAD holds no unique commit; on the diverged, push-retry and startup paths it targets `HEAD`, so the local commits those paths are about to merge survive. `git clean -fd` then removes untracked residue. `.gitignore`d paths are excluded by construction, so secrets and keys never leave the pod. The rescue branch is never force-pushed and never deleted.

**Why a rescue branch and not a stash.** A stash is local-only: invisible to anyone but the operator holding the volume, and gone with the PVC. A rescue branch is recoverable from any clone of the vault's remote and survives the pod being replaced. An operator recovering a stuck pod by hand may still choose `git stash` or `git commit -am rescue`; the service now prefers the branch.

**A rejected rescue push.** If the push is rejected (ruleset, auth, network), nothing is reset and nothing is cleaned — HEAD stays put, the tree stays dirty — and the pod log carries `rescue push failed, leaving repo for inspection`. The local `rescue/<ts>` ref is created *before* the push precisely so the operator can finish the job by hand: `git -C <repo> push origin rescue/<ts>`, then confirm with `git ls-remote origin 'refs/heads/rescue/*'`. The pod stays ready throughout — readiness tracks whether the served repository path is readable, not whether a push has succeeded — and the rescue branch appears on the remote once the push succeeds.

**Stale locks.** Before each pull cycle the puller removes stale `*.lock` files under `.git/` — every lock file, not only `index.lock` — but only when no live process holds an open file descriptor on it. The probe uses `lsof` on macOS and `/proc/<pid>/fd` on Linux; if neither can decide, the lock is left in place and a warning is logged. A removal logs `stale lock removed during pull cycle` with the path. The boot-time cleanup is unchanged and remains unconditional.

**Observing the rescue.** Each successful rescue logs exactly one INFO line beginning `rescue branch pushed`, naming the branch, the file count and the captured paths — e.g. `rescue branch pushed branch=rescue/20260925T120000Z files=3 paths=tasks/x.md,tasks/scratch.md,tasks/doomed.md`. Paths are logged, not only a count, so an unexpected publication is visible in the pod log and not only on the remote.

| Series | Meaning |
|--------|---------|
| `git_rest_pull_rescues_total` | Monotonic counter over lifetime rescue *events*, incremented once per successful rescue. Registered and pre-initialised to zero at process start, so the series is visible on `/metrics` before the first rescue. |
