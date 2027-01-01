# Changelog

All notable changes to this project will be documented in this file.

Please choose versions by [Semantic Versioning](http://semver.org/).

* MAJOR version when you make incompatible API changes,
* MINOR version when you add functionality in a backwards-compatible manner, and
* PATCH version when you make backwards-compatible bug fixes.

## Unreleased

- chore: update github.com/bborbe/errors to v1.7.5, github.com/bborbe/http to v1.29.4, github.com/bborbe/log to v1.7.14, github.com/bborbe/run to v1.13.4, github.com/bborbe/sentry to v1.11.5, github.com/bborbe/service to v1.12.6, github.com/bborbe/time to v1.27.34, github.com/onsi/ginkgo/v2 to v2.41.2, github.com/onsi/gomega to v1.47.8

## v0.56.3

- fix: retry a push that lost the ref-update race when git reports only `[remote rejected] … (incorrect old value provided)`, as git 2.52 (alpine 3.23) does — it was treated as a permanent failure

## v0.56.2

- fix: accept an ordinary task write whose lock fields match the working copy from before a pull merge or fast-forward that changed only the lock fields on that path — carrying the remote head's `lock_*` fields into it verbatim (removed when the remote head carries none) — so a start note that read the task file before the pull merge is saved instead of refused `422 LOCK_FIELDS_READONLY`; the pre-merge copy is kept only for paths whose merge changed only lock fields, for at most 60 seconds and 256 paths, a merge that changed any other field or the body records nothing, and a write that really changes a lock field is still refused

## v0.56.1

- fix: collapse a duplicated top-level frontmatter key left by a clean or resolved merge to the newer merge parent's value, removing the older occurrence, and quarantine the file instead when the duplicate cannot be collapsed — both merge paths share the check, so a merged task file always unmarshals
- fix: resolve a frontmatter conflict region whose one side only adds keys the merge base lacks while the other side is empty, keeping the added keys instead of quarantining the file; a one-sided deletion still declines and `lock_*` handling is unchanged

## v0.56.0

- fix: serialize `GarbageCollect` and `Repack` on a dedicated maintenance mutex so they never run concurrently on the same repository — a waiter honours its context and returns the ctx error without stamping its marker or running git, `Repack` holds the lock across both `git repack -d` and `git prune`, and neither takes the operation mutex so file reads and writes continue
- feat: run `git gc --no-prune` when `--repack-interval` is enabled so the gc does not repeat the repack loop's prune and the loop waits less for it; plain `git gc` stays unchanged when the loop is disabled, the gc logs its rendered arguments, and the repack interval is passed through to the git client
- test: add a shallow-repository integration test proving `GarbageCollect` and repeated `Repack` calls complete with no error and no overlapping work intervals while the repack loop runs, and that the repository stays valid (`git count-objects -v`)
- fix: serialize the daily `git gc` and the repack loop on a dedicated maintenance mutex and run `git gc --no-prune` while the repack loop is enabled, so on a shallow repository a concurrent rewrite of `.git/shallow` no longer kills the gc with `fatal: shallow file has changed since we read it`

## v0.55.0

- feat: set `GIT_TRACE2_PERF=1` for the `git push` subprocess so git's trace2 perf regions (`transport_push`, `get_refs_list`, `push_refs`, the `pack-objects` child, `enumerate-objects`) are written to the push output and logged with `offset_ms` by `git-rest: push output` — shows where a slow push spends its time between the ref advertisement and the ref-update reply

## v0.54.0

- feat: log every captured push output line with its offset from the push start (`git-rest: push output`, `offset_ms`, `line`), so one push shows how long each phase takes — Enumerating objects, Counting objects, Compressing objects, Writing objects, the remote's `remote:` lines and the ref-update reply

## v0.53.3

- fix: accept an ordinary task write whose lock fields match the stale working copy (the lag window after a lock take or release) and carry the remote head's `lock_*` fields into it verbatim — fast-forwarding the served branch to the remote head first when the remote differs from the working copy only in lock fields — so a result or spawn-notification write right after a lock take is saved instead of refused `422 LOCK_FIELDS_READONLY` and the finished task is not started again; a write that sets, changes or removes a lock field relative to both the remote head and the working copy is still refused

## v0.53.2

- fix: strip `SENTRY_DSN` and `SENTRY_PROXY` from the environment of every git-rest binary the `main_test.go` tests spawn, so the test suite's expected startup validation errors no longer reach the production Sentry proxy

## v0.53.1

- fix: resolve a frontmatter conflict that carries `lock_*` keys instead of quarantining — with the lock path enabled the scalar resolver leaves `lock_*` keys to the remote side's copy (release removes them, a live remote lock is kept verbatim), keeps merging the remaining keys, and allows a side emptied by the remote lock release; an unreadable or unparseable remote side still fails closed when the conflict carried a lock field

## v0.53.0

- feat: prune unreachable loose objects older than `--prune-expire` (`PRUNE_EXPIRE`, default `15m`) after each scheduled repack, rendered to git as `<seconds>.seconds.ago` and measured under `operation="prune"`

## v0.52.2

- fix: serialize the lock path's fetch, commit and push behind a lock-path push gate, so two concurrent lock take/release operations no longer build commits on the same fetched head and get their pushes rejected by each other; the repository mutex is still released before the push, so a flush, pull or ordinary write keeps running while a lock push is in flight

## v0.52.1

- fix: release the repository mutex before every pull-path push (local-ahead, merge-and-push and resolved-conflict) and re-acquire it for each push retry's fetch-and-merge so a lock take, lock release, flush or ordinary write acquires the mutex and completes while a pull push is in flight
- fix: release the repository mutex before the flush push and re-acquire it for each retry's fetch-and-merge so a lock take, lock release, pull or ordinary write acquires the mutex and completes while a flush push is in flight; a write arriving during the flush push stays pending for the next flush
- fix: release the repository mutex before the pull's and flush's pushes so a lock take, lock release, flush or ordinary write acquires it and completes while a pull or flush push is in flight; the mutex is re-acquired for each retry's fetch-and-merge, pull and flush semantics are unchanged, and the ordinary-write, delete, recover-pending-writes and claim-ref push scope is unchanged
- fix: keep the dirty-tree rescue push under the repository mutex and commit pending writes before a pull or push-retry merge, so an acknowledged write arriving during a push is never wiped by the rescue reset

## v0.52.0

- feat: add incremental `Repack` and `LastRepack` to the git layer — runs `git repack -d` outside the repository mutex, tracks `.git/git-rest-repack-last-run`, records duration under `operation="repack"`, and pre-initialises the repack error counter
- feat: add the periodic incremental repack runner to the gc package — anchors its schedule on `.git/git-rest-repack-last-run`, waits only the remaining interval after a restart, logs the startup/started/finished/failed/unreadable-marker lines, and is disabled for a zero or negative interval
- feat: add a periodic incremental repack (`--repack-interval` / `REPACK_INTERVAL`, default `0` disabled) that runs `git repack -d` on the gc marker schedule and a per-vault `repackInterval` chart value, bounding loose-object growth between the daily gc runs
- feat: helm chart 0.1.10 adds per-vault `repackInterval` (renders REPACK_INTERVAL only when set; default off renders no new env)

## v0.51.4

- test: add the SC3 lock-path load harness (`hack/sc3-load-harness.sh`) — sustained lock-POST load against a git-rest instance whose lock and release pushes are slowed to 115 s, reporting push, flush, pull-skipped and fetch-first counts

## v0.51.3

- fix: release the repository mutex before a lock take or release push so a background flush, pull or ordinary write acquires it and completes while a lock push is in flight; lock semantics, retry, and priority ordering are unchanged

## v0.51.2

- fix: keep a task's lock fields when an ordinary write races the lock take — the ordinary-write lock guard now treats the remote head as authoritative (a write matching only the stale disk copy is refused with `LOCK_FIELDS_READONLY`), the YAML resolver accepts the flow-sequence `lock_keys` field so a frontmatter conflict resolves instead of declining, and the quarantine fallback restores the page with the remote `lock_*` fields verbatim; a review job no longer loses its `lock_id` seconds after the take and fails `lock_check_lost: lock_id_mismatch` at post time

## v0.51.1

- fix(build-template): pin the resolvable `scripts-mint-iat` digest (`sha256:0478f9d8…`) and pull it with the reflected `docker` secret instead of the missing `buildkit-push-nuke`, so the cluster build starts on nukedev and nukeprod

## v0.51.0

- feat: add the task-file lock path (`POST`, `DELETE`, `GET /api/v1/locks/{path}`) with one-commit-on-fetched-head lock commits, mutex-free per-request read refs, a tolerant live-lock sibling scan, and per-attempt repository mutex and clock handling
- feat: add the ordinary-write lock-field guard (`422`, `LOCK_FIELDS_READONLY`) and remote-wins lock-field conflict resolution for the YAML and vault-api merge resolvers
- feat: keep the live-lock check in a per-folder in-memory index that does a full read only at the first check or when the old head is gone, and otherwise reads only the files changed since the last checked head
- feat: serve lock takes and releases ahead of queued ordinary writes with a priority-aware repository mutex, so a lock commit is never batched into the coalesced pending-write flush
- perf: read the whole live folder through one `git cat-file --batch` process on a lock-index full read and log the read duration, so the first check after a restart no longer holds the repository mutex for minutes
- feat: record the four-part push metric (lock wait, git run, bytes sent, reply) with `cluster` and `branch` labels for every push, and count lock-attempt outcomes in `git_rest_lock_attempts_total` by result (`won`, `rejected`, `held`, `exhausted`, `lost_reply`)

## v0.50.1

- docs: link the end-to-end task overview in the README instead of the old system map

## v0.50.0

- feat: helm chart 0.1.9 adds top-level `cluster` (renders `CLUSTER`) and per-vault `lockEnabled` (renders `LOCK_ENABLED=true` only when set; default off renders no new env)

## v0.49.8

- fix: return 504 (not 500) when a caller gives up waiting for an identical in-flight claim-ref push, so a client-side timeout is not counted as a claim-ref PUT 500 (the push continues on the leader's detached context)

## v0.49.7

- docs: name the new code folder in docs and scenarios

## v0.49.6

- fix: key claim-ref write coalescing on ref, expected sha and claim metadata only, so a retry that recomputes `lease_until` (agent-task-executor's landed-marker retry) joins the in-flight push instead of starting a second origin push

## v0.49.5

- fix: coalesce identical concurrent claim-ref writes so a retry arriving while the first push is still in flight waits for its result instead of starting a second origin push

## v0.49.4

- fix: retry the pull fetch up to 3 times when git rejects the ref transaction with `incorrect old value provided`, so a concurrent `refs/claim-mirror/*` write during the fetch download no longer fails the pull

## v0.49.3

- fix: serialize the local `refs/claim-mirror/*` ref updates on the repository mutex, so a claim-ref write or delete no longer races the puller's `git fetch` on the same refs and fails the pull with `incorrect old value provided`

## v0.49.2

- fix: run the pre-pull flush in its own goroutine on its own FLUSH_TIMEOUT budget (default 10m), independent of the pull deadline, so a retry fetch that outlives the pull budget still converges; a pull whose context expires while the flush runs returns and the next cycle picks up the result. Every repository operation now waits for the repository lock only until its own context ends, so a long flush no longer blocks the HTTP routes or the shutdown flush past their deadlines. Adds the flushTimeout chart value.

## v0.49.1

- fix: run the claim-ref push on a bounded context detached from the caller's request context, so a caller timeout no longer kills an in-flight push

## v0.49.0

- feat: add a pullTimeout chart value that renders the PULL_TIMEOUT env, defaulting to git-rest's 60s and overridable per vault

## v0.48.3

- fix: stop the memory reporter warning on reclaimable page cache

## v0.48.2

- chore: update Go to 1.27.5

## v0.48.1

- fix: kill a cancelled git command's whole process group so the ssh transport it spawned no longer outlives the pull deadline

## v0.48.0

- fix: disable git's auto-maintenance (`gc.auto=0`, `maintenance.auto=false`) at startup and run `git gc` on git-rest's own schedule (`--gc-interval` / `GC_INTERVAL`, default `24h`), so a large repository can no longer run gc back to back and starve the container of CPU

## v0.47.1

- chore: update github.com/bborbe/errors to v1.7.1, github.com/bborbe/http to v1.28.3, github.com/bborbe/log to v1.7.10, github.com/bborbe/run to v1.13.0, github.com/bborbe/sentry to v1.11.1, github.com/bborbe/service to v1.12.2, github.com/bborbe/time to v1.27.30, github.com/onsi/ginkgo/v2 to v2.35.0

## v0.47.0

- feat: make the quarantine-backlog alert threshold a per-vault chart value, defaulting to today's behaviour

## v0.46.1

- chore: remove stale vulnerability ignore IDs that no longer apply

## v0.46.0

- feat: carry an optional `spawned_at` on a claim ref, in the commit message and on the claim listing. It records the instant the holder created the claim's Job, so a peer that takes an expired claim over can tell a holder that ran the task from one that only held the key. Additive and `omitempty`: a `PUT` that omits it writes no key, so an older writer's payload is unchanged and an older reader ignores it.

## v0.45.0

- fix: keep the surviving side on an additive modify/delete conflict. A theirs-deleted path outside `_conflicts/` whose merge-base version is a sub-multiset of the survivor now resolves to the survivor instead of quarantining as `no_frontmatter`; a lossy or duplicate-dropping edit still falls through to quarantine. The additive arm is a no-op under the default `MarkerResolver` (its `git add` already stages the survivor) and load-bearing under the YAML merge resolver (`VAULT_WRITE_MODE=true`), which is what the vault pods run.

- fix: install a pinned, checksum-verified Trivy release instead of piping the upstream install script from `main` into a shell. The previous change fixed the retired apt keyring helper but replaced a GPG-verified install with an unpinned root-level dependency.

- feat: add a `check-task-link` gate that fails a PR whose body carries no `Task: <task_identifier>` line

- feat: Mint the cluster build's clone credential inside the build Job instead of at render time. `hack/build-cluster.sh` now takes `GIT_SECRET` (default `git-app`) and `MINT_IMAGE`, and `hack/build-job.yaml` runs a `mint-token` init container ahead of the clone. A render-time mint writes one GitHub App installation token into a shared Secret and that token dies 60 minutes later, so every build after the hour failed at the clone with `could not read Username`; minting per pod makes the credential's lifetime the pod's. The App identity is read from the mounted Secret rather than templated in, and the mint image is pinned by digest so a moved `dev` tag cannot change the binary between two builds of the same ref. The credential stays **optional**: the init container skips minting when the Secret is absent, so a cluster without it still builds every public repo instead of failing at init.
- test: Lock both claim ref listing paths to their prefix-scoped git invocations — the live-path test records the exact `ls-remote` pattern and the probe asserts the `ls-remote`/`for-each-ref` argv in live and mirror modes.

## v0.44.2

- fix: Scope the claim-mirror `for-each-ref` to the requested prefix instead of walking the whole mirror namespace and filtering in Go. With ~7,000 loose claim refs every claim ref listing paid a flat ~600 ms walk however small its answer, which capped the executor's per-event consumer near one event per second. Prefix semantics are unchanged: `for-each-ref` matches a literal pattern exactly or up to a slash, the same whole-path-component rule, and the Go-side filter still runs.

## v0.44.1

- fix: Read claim ref commit messages in one batched `git cat-file --batch` invocation instead of one `git cat-file -p` process per matching ref. A listing's git process count is now constant, so the largest claim prefix answers inside the caller's deadline again and success records that already exist are no longer re-driven.
- perf: Read every claim ref commit message in one `git cat-file --batch` invocation instead of one `git cat-file -p` per matching ref, so a claim ref listing's git process count stays constant as a prefix grows; the live path falls back to per-sha reads when the batch fails, and the mirror path still returns `served=false`
- test: Capture the pre-fix claim-ref listing as a committed golden in `pkg/git/testdata/claim_refs_golden.json`, deep-equal'd by `TestListClaimRefsGolden` so the batched-read change cannot silently alter claim ref values or order

## v0.44.0

- feat: `make build` resolves `BUILD_TARGET` from a bounded sun probe - sun when reachable, local docker as the fallback. An explicit `BUILD_TARGET` always wins, and the decision prints at parse time so it is visible under `make -n`

## v0.43.1

- chore: update github.com/bborbe/http to v1.26.33, github.com/bborbe/log to v1.7.8, github.com/bborbe/time to v1.27.26

## v0.43.0

- feat: Add a per-vault `VaultObsidian<Realm>BulkRefDelete` alert (`-bulk-ref-delete-warning`) — `sum by (kubernetes_pod_name) (increase(git_rest_ref_requests_total{app="vault-obsidian-<name>",op="delete",result="200"}[5m])) > 100` for `2m`, severity `warning`. Normal traffic peaks near 80 successful deletes per 5 min; the threshold fires on the 2026-10-26 openclaw mass clear (180 and 224) and on nothing else in a full day of measured baseline. Counts only successful deletes, so a failed attempt never fires it.

## v0.42.1

- fix: restore `__CONTEXT_PATH__` in `hack/build-job.yaml` and teach `hack/build-cluster.sh` the same token, ending the imageless-release probe. `v0.41.3`, `v0.41.4` and `v0.42.0` were cut with the token deliberately broken so the releaser's image check had a release with no image to report. The script half is a separate defect the probe exposed: since the v0.41.2 rename `build-cluster.sh` still substituted only `__CONTEXT__`, so `make build BUILD_TARGET=<cluster>` rendered a Job with `__CONTEXT_PATH__` surviving

## v0.42.0

- feat: Add `git_rest_quarantine_cause_total{cause}` and split `git_rest_resolver_failures_total{category="vault_api_failed"}` into distinct categories, so a deliberate merge decline is separable from a resolver break from the metrics alone.

## v0.41.4

- test: second imageless probe. The template is still broken from `v0.41.3`, so this tag also ships without an image; the release is needed because `v0.41.3` was reviewed by a pre-v0.9.1 releaser that carried no image check. Reverted in the next commit

## v0.41.3

- test: reintroduce the `__CONTEXT__` token in `hack/build-job.yaml` so this tag ships without an image. Deliberate probe: it reproduces the exact failure of `v0.41.0`/`v0.41.1` so the releaser's image check can be observed reporting `image_expected: true` with `image_exists: false`. Reverted in the next commit

## v0.41.2

- fix: Roll back a file write when staging or committing fails, restoring the previous content or removing the new file and its empty parent directories, and unstaging a failed commit's path, so a failed write leaves the working tree and index untouched and a retried create is no longer answered as already existing
- fix: rename the build-job template's `__CONTEXT__` token to `__CONTEXT_PATH__`. The release-to-image dispatcher renders `hack/build-job.yaml` and aborts on any surviving `__TOKEN__` (`ErrUnrenderedToken`, logged as `reason=unrendered_token`), so every tag on this repo dispatched and then skipped — `v0.41.0` and `v0.41.1` both shipped with no image. `__CONTEXT_PATH__` is the renderer's canonical name for the BuildKit `--local context=` value; `go-skeleton`, which builds correctly, carries no `__CONTEXT__`

## v0.41.1

- chore: restate the do-not-merge contract in the gate workflow

## v0.41.0

- feat: opt into `dockerBuild` (`autoBuild: true`, destination `dockerhub`) so a release tag builds and publishes `docker.io/bborbe/git-rest:<tag>` in-cluster, with no manual `make buca`

## v0.40.7

- chore: update github.com/bborbe/errors to v1.6.6, github.com/bborbe/http to v1.26.32, github.com/bborbe/log to v1.7.6, github.com/bborbe/run to v1.11.10, github.com/bborbe/sentry to v1.10.7, github.com/bborbe/service to v1.11.2, github.com/bborbe/time to v1.27.25, github.com/onsi/ginkgo/v2 to v2.34.0

## v0.40.6

- fix: Treat an `lsof -t` listing that is not a bare pid per line as no evidence, so the busybox `lsof` applet in the agent image no longer reports every free lock as held and stale `.git/*.lock` files are cleaned again
- fix: Classify a claim push rejected server-side with `incorrect old value provided` as a lost race, so a claim renew that loses on newer git returns `ErrRefConflict` instead of a raw push error

## v0.40.5

- fix: Stop the YAML merge resolver truncating a conflicted Markdown note to the conflict regions, preserving every line outside them when a clean resolve runs

## v0.40.4

- fix: Resolve a Markdown note whose conflict regions split across the frontmatter and the body instead of quarantining it, by classifying each region on its own position rather than requiring every region to lie in one half

## v0.40.3

- fix: Return `ErrRepoUnrecoverable` from `Pull` when the repository HEAD cannot be resolved, instead of a misleading `no upstream configured` error
- fix: Re-clone a repository whose `.git` cannot resolve HEAD at startup instead of treating it as already cloned, naming every local-only path discarded first, so a partially failed clone no longer leaves the pod serving an empty working tree forever

## v0.40.2

- fix: keep the rootless BuildKit build container startable. `allowPrivilegeEscalation: false` and `capabilities.drop: ["ALL"]` on that container stop `rootlesskit` from installing its uid/gid map (`newuidmap: operation not permitted`), so every cluster build died at startup; both are removed and the reason is recorded in `hack/build-job.yaml`. Also hardened the clone path: the token is scoped to its origin host, deleted on the error path as well as the success path, and refused over a non-https URL; `REF` can no longer be read as a git option; and `__CONTEXT__` is listed in the template's token table
## v0.40.1

- fix: Resolve a frontmatter conflict region whose sides add different scalar keys to the union of both sides, when the merge base is readable, its frontmatter parses, and it carries neither key. A one-sided key is now kept only as a base-confirmed add: when the base carries it (a delete that raced an edit) or the base stage cannot be read, the region still quarantines with `git_rest_resolver_failures_total{category="no_frontmatter"}` and the deleted key is never resurrected. A key that would be emitted in two separate conflict regions also quarantines the whole file, because a repeated mapping key makes the frontmatter unreadable. Counters still take the greater value and every other shared scalar still takes the newer merge parent's value. Supersedes spec 016's one-sided-key exclusion for the base-confirmed add case only.

## v0.40.0

- feat: build the image on a Kubernetes cluster with `make build BUILD_TARGET=<cluster> REF=<sha> VERSION=<tag>`, keeping the default local arm unchanged. `hack/build-cluster.sh`, `hack/cluster-alias.sh` and `hack/build-job.yaml` are vendored from `bborbe/agent-task-executor`; `check-version-tag` and `check-go-mod` stay local-arm prerequisites, since they describe the local HEAD rather than the commit the cluster builds
- fix: the Dockerfile builds in module mode instead of `-mod=vendor`. `vendor/` is gitignored, so a bare clone — which is what the cluster Job builds — has none and a vendor-mode build fails there. With no explicit flag Go still uses `vendor/` locally, so the local arm is unchanged

## v0.39.1

- fix: Auto-resolve a merge conflict confined to a markdown file's body. A body conflict — one whose hunks lie entirely below the frontmatter's closing `---` — now resolves in place instead of quarantining: an empty side takes the other side verbatim, identical sides are kept once, and two differing non-empty sides are joined as the local body, a blank line, then the incoming body, with every line outside the hunks preserved. Each resolved path increments `git_rest_body_merged_total`. Conflicts crossing the frontmatter boundary, non-markdown paths and markdown files without frontmatter keep quarantining.

## v0.39.0

- fix: **the `startupProbe` budget becomes a chart value, because a fixed five minutes is not enough for a real vault repo.** The probe added in v0.37.2 was hardcoded to `failureThreshold: 30` — about 5 min — and that is shorter than a first clone of `bborbe/obsidian-openclaw` (~480 MB) takes over a home uplink. Measured 2026-11-01 on nuke dev, twice, on freshly provisioned volumes: the clone was still running at 308 s, the startup probe gave up, the container was killed, and `git clone` left a partial `.git` that the next start's `cloneIfNeeded` accepted — so the pod reported `1/1 Ready` while serving an **empty working tree**, and no retry could ever repair it. New `startupProbe.{initialDelaySeconds,periodSeconds,timeoutSeconds,failureThreshold}` values carry the historical timings as defaults, so behaviour is unchanged for anyone who does not set them. A cluster whose vault repo needs longer raises `failureThreshold` instead of patching the template. This costs nothing on the failure path: a clone that genuinely fails still exits the container immediately, so the budget only bounds how long a *successful but slow* clone may take.

## v0.38.0

- feat: `git_rest_git_operation_duration_seconds` now carries `push` and `ls-remote` samples — the claim-ref push, every branch-push attempt (one sample per attempt, including a retried push), and the origin ref listing are all observed, and the histogram gained 30 s and 60 s buckets so a sample above 30 s is readable in a finite bucket.

## v0.37.2

- fix: Give each per-vault StatefulSet a `startupProbe` on `/healthz` that allows the initial clone roughly five minutes (`initialDelaySeconds: 10` + `failureThreshold: 30` × `periodSeconds: 10`) before the container is restarted. Kubernetes withholds the liveness and readiness probes until the startup probe succeeds, so a slow first clone no longer kills the pod mid-clone and no longer strands a partial `.git` that makes every later start skip the clone. The liveness and readiness timings are unchanged.

## v0.37.1

- fix: Bump `golang.org/x/net` v0.61.0 → v0.62.0, clearing GO-2026-6860 and GO-2026-6866. Both were unignored findings that failed `make vulncheck` on a clean master and so blocked every precommit-gated run, including the dark-factory daemon.

## v0.37.0

- feat: git-rest now normalizes the documented `in_progress` phase alias to `execution` on every task-file write path — overwrite, create, and all three conflict-resolver writes — matching vault-cli's `NormalizeTaskPhase` alias map; any other phase value passes through unchanged.

## v0.36.3

- fix: Resolve a conflicted path that already lives under `_conflicts/` by keeping the local version instead of aborting the whole merge. The path is never re-quarantined, so `_conflicts/_conflicts/` still cannot be created; `git_rest_resolver_failures_total{category="nested_source"}` still increments once per skipped path, and `git_rest_merge_outcome_total{result="aborted"}` is no longer incremented for this shape. Supersedes spec 013's abort rule and spec 015's "a genuine re-quarantine still aborts" clause.

## v0.36.2

- test: Raise `TestFlushDeadlineCut`'s elapsed bound from 6 s to 8 s, because the retained commit now makes a delivery push in the same pull cycle that the pre-fix flow never spent; the bound still separates a cut flush (10 s pull context) from an uncut one.
- fix: Keep the commit a coalesced flush made when its push fails instead of resetting HEAD below it and leaving the paths staged. A rejected push, or a flush cut at its own deadline, now leaves the write as a real local commit, clears the pending set and `git_rest_write_pending`, and logs `git-rest: flush push failed, commit retained` with the commit SHA and path count; the next pull pushes that retained commit or merges it, so a modify/modify divergence reaches the pull path's conflict machinery and the vault-api resolver fires under the default coalescing configuration. Supersedes the v0.34.1 rule that a cut flush leaves its paths staged for the next cycle, and the rescue-after-cut recovery that depended on it.

## v0.36.1

- fix: Configure the served clone's origin fetch at startup to carry `refs/claims/*` into a local `refs/claim-mirror/*` namespace and enable `remote.origin.prune`, so the puller's existing fetch maintains a local claim-ref mirror. The step is idempotent and a failure is logged without aborting startup.
- fix: Record the time of the last successful claim-mirror fetch in the pull path, advanced only by a `git fetch` that ran with the claim refspec present. A failed fetch leaves the previous time in place, so a severed origin cannot make an older mirror look fresh; the staleness bound is derived from the configured pull interval (twice the interval, floor 60 s).
- fix: Serve `GET /api/v1/refs` from the local claim mirror when its claims-specific freshness is inside the staleness bound, with no `ls-remote` and no fetch on the request path. A stale, never-populated, unconfigured or object-missing mirror falls back to the unchanged live origin path, each read logs exactly one `served_from=mirror|origin` INFO line (with `age_s` on the mirror path), and the response body, key set, ordering and status codes are unchanged.
- fix: Update the local claim mirror immediately after a successful claim `PUT` or `DELETE`, so a read-after-write on the same instance sees the new claim without waiting for a pull cycle. A failed mirror update is logged and swallowed — the origin write stands and the next pull heals the mirror.
- fix: Serve `GET /api/v1/refs` from a locally maintained claim-ref mirror refreshed by the puller's periodic fetch, so a claim-ref read no longer needs the network while the mirror is fresh. A stale or unconfigured mirror falls back to the live origin, cross-cluster visibility is bounded by one pull cycle, and each read logs `served_from=mirror|origin`.

## v0.36.0

- feat: Give the Helm chart a per-vault `vaultApi.url`, so a vault-write instance can be deployed with the vault-api merge resolver enabled from the values file instead of a flag an operator has to remember. When set, the chart emits `VAULT_API_URL` plus `VAULT_API_SECRET` by `secretKeyRef` from the same `existingSecret` the instance already uses (`gateway-secret` key), because vault-api refuses a merge unless its own `GATEWAY_SECRET` matches the value sent — the URL and the credential that must match it are declared together and no secret value enters the values file. Unset keeps the YAML-only resolver, so a cluster with no `vault-api-<name>` Service is unaffected; the URL is not derived from the vault name, since a wrong guess would make every conflict log a failed request before falling back. Chart `0.1.2`.

## v0.35.0

- feat: Resolve pull conflicts through vault-api's `POST /api/v1/merge` on vault-write pods. For each conflicted path the new resolver reads the three index stages — base, ours, theirs — pairs them with the merge base's and both parents' committer times, and posts them with the caller header so vault-api's log attributes the merge to `git-rest` rather than to an operator's curl. vault-api owns the per-key frontmatter rules and **returns** the merged bytes (`apply: false`) rather than writing them: this process is mid-pull holding the repository mutex, so a write back through git-rest's own API would wait on the lock the pull holds and never return — measured, the client timed out at 30s with vault-api's handler still blocked. The resolver writes the bytes itself and stages them. Every decline — an unreachable vault-api, a quarantined file, or a conflict with no base stage such as add/add — falls through to the existing `YAMLMergeResolver` for that path alone, so enabling this can only add resolutions, never remove one, and one declined path no longer aborts the rest. Opt-in: `--vault-api-url` / `VAULT_API_URL` with `--vault-api-secret` / `VAULT_API_SECRET`; unset keeps today's behaviour exactly.

## v0.34.3

- fix: Bound how long a git subprocess waits for its output pipe after the context kills it, so the flush deadline is actually enforced. A killed `git push` left the remote's `receive-pack` and its hooks holding the pipe open, and `cmd.Run()` kept blocking on it — measured 15 s past a flush deadline that had already fired, consuming the pull budget the merge and rescue need.
- fix: Widen the push-retry backoff exponentially (100/200/400/800 ms with jitter, up to five attempts), so a contended writer waits out a burst instead of re-colliding inside it.

## v0.34.2

- fix: Return error code `CLAIM_CONFLICT` instead of `INTERNAL_ERROR` when a claim ref `PUT` or `DELETE` loses its lease race. The HTTP status stays `409`.

## v0.34.1

- fix: Bound the pre-pull write flush to one third of the pull budget so a contended push cannot starve the dirty-tree rescue. A cut-off flush logs `git-rest: flush deadline exceeded before pull`, leaves the paths staged for the next cycle, and every pull cycle logs `git-rest: pull budget pull_start=… pull_deadline=… flush_deadline=…`.
- test: Add `TestFlushRescueLandsAfterFlushDeadline`, a regression test proving a flush cut by its own deadline still pushes a `rescue/*` ref to the remote when the remote has diverged on the same path. It fails on the pre-fix tree with no rescue ref pushed.
- fix: Refuse to overwrite an existing task file when the new content has no `---` frontmatter block. Applies when the file's immediate parent directory is `25 Tasks` or `tasks`; the existing file is left byte-identical and nothing is staged, committed or pushed. The HTTP write endpoint reports this as `422`.

## v0.34.0

- feat: Coalesce file writes into one commit and one push per window. A POST now writes and stages its content and returns without a commit or push; a background flusher commits and pushes when the pending set has been quiet for `--write-coalesce-delay` (default 30s) or when the oldest pending write reaches `--write-coalesce-max-delay` (default 120s). Unchanged content still stages nothing, a pull flushes pending writes before merging, SIGTERM flushes with a 10 s deadline, and boot recovery commits paths left staged by a crash. Adds `git_rest_write_flushes_total{outcome}`, `git_rest_write_coalesced_total` and `git_rest_write_pending`; `--write-coalesce=false` restores the synchronous write-commit-push path.

## v0.33.2

- fix: Rescue a dirty working tree on every pull path, not only fast-forward. A dirty tree that blocks the diverged merge, the push-retry merge or the startup sync is now captured on a `rescue/<timestamp>` branch and pushed before the merge is retried, exactly as on the fast-forward path. The reset target is path-dependent: the upstream tracking ref on fast-forward, `HEAD` on the other three paths, so the local commits those paths are about to merge survive.
- fix: Clear stale `.git/*.lock` files before every pull cycle, not only at boot. A lock is removed only when no live process holds an open file descriptor on it (`lsof` on macOS, `/proc/<pid>/fd` on Linux; fail closed when neither can decide), so a concurrent git process is never corrupted. Removal logs `stale lock removed during pull cycle` with the path. Fixes the 2026-10-22 dev incident where a post-boot `index.lock` defeated the rescue and wedged the pod for ~35 minutes.

## v0.33.1

- fix: Report a failed retry merge by its cause. The push-retry merge error now reads `merge <upstream> failed: <cause>` instead of prefixing the cause with git's combined output, which could show merge success text for a killed process; the output is logged at warn level as `git-rest: retry merge failed`.

## v0.33.0

- feat: Expose claim refs under `refs/claims/` over HTTP. `GET /api/v1/refs` lists claim refs live from the origin; `PUT` and `DELETE` on `/api/v1/refs/claims/{key}` create, renew and delete them with an origin-enforced compare-and-swap lease. A lost race returns `409` and is never retried; every request is counted in `git_rest_ref_requests_total{op,result}`.

## v0.32.0

- feat: Retry a rejected push in-attempt. When git rejects a push with `[rejected] … (fetch first)` or `(non-fast-forward)`, the operation now jitters 100–500 ms, fetches, merges the upstream, and pushes again — up to 3 total attempts — instead of returning the error and waiting for the next pull interval. Terminal rejections (auth, ruleset, network) are unchanged. Adds the `git_rest_push_retries_total` counter, incremented once per retry, and the `git-rest: push retry` / `git-rest: push succeeded after retry` log lines.

## v0.31.0

- refactor: Wire `/readiness` to the repo-path serving verdict and delete `PullStateCache`/`PullStateWriter`. Readiness now reports 200 whenever the served repository path is readable and 503 with `repo path unreadable` when it is not, regardless of the last pull outcome; the puller still logs `git pull failed` on every failed attempt but no longer records pull state.
- fix: `/readiness` now reports whether the pod can serve — the HTTP server is listening and the served repository path is readable — instead of whether the most recent sync succeeded. A rejected push, a failed fetch or a merge conflict no longer removes the pod from its Service; those failures remain visible in the pod log and in `git_rest_git_operation_errors_total`.

## v0.30.1

- chore: update Go to 1.27.3 and github.com/bborbe/http to v1.26.30, github.com/bborbe/sentry to v1.10.5, github.com/bborbe/service to v1.11.0, github.com/bborbe/time to v1.27.17

## v0.30.0

- feat: Auto-resolve merge conflicts confined to single-line scalar frontmatter keys. A conflict whose hunks lie entirely inside a markdown file's YAML frontmatter and whose lines are all `key: value` scalars now resolves in place instead of quarantining: allowlisted counters (`trigger_count`, `retry_count`, `metrics_*`) take the greater integer, every other scalar takes the newer merge parent's value, and each resolved path increments `git_rest_autoresolved_total`. Non-scalar hunks, hunks outside the frontmatter, one-sided keys and duplicate keys keep quarantining.

## v0.29.6

- fix: Restore the canonical path after a resolver-failure quarantine instead of deleting it. `quarantineOne` ran `git rm -- <path>` to clear the conflict and never put the path back, so every resolver-failure quarantine removed a live file from the repository while the commit message's `quarantined=[…]` read as "preserved alongside" — the canonical is now restored from `HEAD` after the conflicted bytes are written to `_conflicts/`, and a failed restore still reports rather than failing silently.

## v0.29.5

- chore: update github.com/bborbe/http to v1.26.29, github.com/bborbe/log to v1.7.4, github.com/bborbe/run to v1.11.2, github.com/bborbe/sentry to v1.10.4, github.com/bborbe/service to v1.10.16

## v0.29.4

- fix: bump `osv-scanner` to v2.6.0 so the Linux vulnerability gates stop failing. v2.3.1 pins `golang.org/x/tools` v0.38.0, whose SSA builder aborts with `unexpected expr: *ast.KeyValueExpr` on the promoted-field composite-literal key Go 1.27 permits in the Linux stdlib, so a repo on the old pin passes locally on darwin and fails only in Linux CI. Where `golang.org/x/net` is older than v0.60.0 it is raised to v0.60.0, clearing `GO-2026-6603/6610/6611/6612/6617`, which fail both `vulncheck` and `trivy`.
## v0.29.3

- chore: update Go to 1.27.2 and github.com/bborbe/errors to v1.6.3, github.com/bborbe/log to v1.7.3, github.com/bborbe/run to v1.11.0, github.com/bborbe/sentry to v1.10.3, github.com/bborbe/service to v1.10.14, github.com/bborbe/time to v1.27.16, github.com/onsi/ginkgo/v2 to v2.33.1, github.com/onsi/gomega to v1.44.0, github.com/prometheus/client_golang to v1.25.0

## v0.29.2

- fix: Recognise `CONFLICT (modify/delete):` in merge output so a modify/delete conflict resolves instead of wedging the pull. The conflict-path parser matched only the content-conflict form, so a modify/delete line produced an empty conflict list, the resolver was never reached, and the pull returned without running `git merge --abort` — leaving the repository mid-merge, readiness non-200, and every write failing with `Committing is not possible because there are unmerged files`. The parser now extracts both conflict forms, a modify/delete conflict resolves by taking the upstream version under both resolver configurations (marker and YAML), and the empty-conflict-list branch aborts the in-progress merge before returning so no pull leaves the repository mid-merge.

- fix: Accept an operator drain of a quarantined path instead of aborting the merge. The nesting guard refused any conflicted path under `_conflicts/`, including a `_conflicts/` entry the upstream side had drained by deleting it, so the drain never landed and the replica stayed wedged with `git_rest_quarantined_backlog` above zero and `git_rest_resolver_failures_total{category="nested_source"}` climbing once per pull interval. An upstream deletion of a `_conflicts/` path is now accepted — the path leaves the tree, the merge commits and pushes, the backlog gauge counts down, and one INFO line names the path — while a `_conflicts/` path both sides changed is still refused, so no path is quarantined twice and no second `_conflicts/` level is created.

## v0.29.1

- fix: Bound the memory git may spend building a packfile, so the container stops OOMKilling itself during its own auto-maintenance. `git gc` forks `git repack`, which forks `git pack-objects`, and pack-objects' defaults are sized for a workstation rather than a 512Mi cgroup — `pack.windowMemory` is unlimited and `pack.deltaCacheSize` defaults to 256m. Measured in production on 2026-09-29, one pack-objects held **393 MiB** of RSS against a cgroup anonymous figure of 375 MiB: it was the entire OOM, while the Go service never exceeded 23 MiB. The limits go into the repository config rather than the process environment, because auto-maintenance is triggered from inside arbitrary git commands and a limit carried only by the commands this service launches directly would not bind the one that matters.

## v0.29.0

- feat: Name the processes holding the container's memory when the reporter fires. The allocation sites cover the Go heap only, and a container can sit at its cgroup limit with a single-digit-MiB heap — in which case the memory belongs to a child process (git, for this service) or to memory the heap profile does not cover, and those two need opposite fixes. Each report now also lists the largest processes by resident memory, read from `/proc`, carrying both the current RSS and the `VmHWM` peak so a short-lived spike is still visible after the process has settled. It exists because the cgroup's anonymous memory reached ~400 MiB while the Go heap held under 8 MiB, which left the allocation unattributable from the heap profile alone.

- fix: Default `--listen` to `:9090` instead of `:8080`, matching the bborbe admin-port convention that every sibling service and the Kubernetes manifests already use. The default was previously reachable only when `LISTEN` was unset — every deployment sets it explicitly — so this changes no running service, but a standalone run now lands on the port operators expect. README and `docs/api.md` updated to state the new default, including the `curl` examples in `docs/api.md` that target it; the example commands that pass `--listen :8080` explicitly are unchanged.

## v0.28.0

- feat: Add a memory reporter that logs where the process's memory is going. Every `--mem-report-interval` (default 30s) it samples the Go heap and the container's cgroup, and once either reaches `--mem-report-threshold-mib` (default 256) it logs the full breakdown — `cgroup_anon_bytes` (process memory, unreclaimable) separately from `cgroup_file_bytes` (page cache, reclaimable), since those two need opposite fixes — followed by the `--mem-report-top-n` largest allocation sites, symbolised to function/file/line. It exists because a container OOMKilled at its cgroup limit is otherwise opaque: `/metrics` already reports *how much* memory is in use but never *which code* holds it, and a pprof endpoint is unreachable precisely when the pod is crash-looping behind a cluster-internal Service. The report goes to the service log, so `kubectl logs` is enough to diagnose it. A non-positive interval or threshold disables the reporter.

## v0.27.0

- fix: Recover automatically from a dirty working tree that blocks a fast-forward pull. When `git merge --ff-only` fails because uncommitted changes (staged, unstaged, deletions or untracked files) would be overwritten, the puller now captures the whole working-tree state as an object-only commit on a `rescue/<timestamp>` branch, pushes it to the upstream remote, and only after that push succeeds returns the working tree to the upstream state (`git reset --hard` + `git clean -fd`). A rejected rescue push resets nothing — HEAD stays put, the tree stays dirty, and the local rescue branch remains for a manual retry — so no change is ever discarded. `.gitignore`d paths are excluded by construction. This narrows spec 006's `git reset --hard` ban to this one path, where the content is already safe on the remote. Fixes the 2026-09-24 `vault-obsidian-agent-0` incident, where one wedged puller stalled the agent-task-executor reconcile loop and no Seibert-Data PR got a bot review.

- feat: Add `git_rest_pull_rescues_total` counter — one increment per dirty-working-tree rescue. Registered and pre-initialised to zero at process start, so the series is visible on `/metrics` before any rescue has happened and `rate(git_rest_pull_rescues_total[5m])` is meaningful on a freshly started pod.

## v0.26.0

- fix: Reject a re-quarantine of a conflicted path that already lives under `_conflicts/`. The quarantine destination builder now strips every leading `_conflicts/` segment, so it always produces exactly one `_conflicts/` level, and a new pre-flight guard rejects a merge whose conflict list contains an already-quarantined path — the file is left untouched, the merge aborts with `ErrConflictResolutionFailed`, a WARN names the nested path, and `git_rest_resolver_failures_total{category="nested_source"}` records the rejection. Fixes the 2026-09-13 Personal vault chain where an 11:08 run quarantined a file that had already been quarantined at 11:07, producing `_conflicts/_conflicts/...` with its conflict markers still embedded.

- feat: Add `git_rest_quarantined_backlog` gauge — the number of regular files currently under `_conflicts/`, counted recursively so nested residue left by an older binary is visible. The gauge is refreshed once per pull cycle and is a setter, so removing a quarantined file counts the backlog down instead of only ever up. A missing `_conflicts/` directory reports 0; an unreadable one reports 0 and logs one WARN without failing the pull. The existing `git_rest_quarantined_files_total` counter keeps its lifetime-events meaning and cannot express backlog.

- feat: Add a per-vault `VaultObsidian<Realm>QuarantineBacklog` alert to the Helm chart — `git_rest_quarantined_backlog{app="vault-obsidian-<name>"} > 0` for `1h`, severity `warning`, with a description that names the drain path (inspect `_conflicts/`, repair or deliberately discard, then remove so the backlog is counted down). The window keeps a single transient quarantine event from paging an operator who is already handling it. Renders only when `alerts.enabled` is true, like the three existing vault alerts.

## v0.25.4

- chore: update Go to 1.27.1 and github.com/bborbe/errors to v1.6.1, github.com/bborbe/http to v1.26.26, github.com/bborbe/service to v1.10.13, github.com/bborbe/time to v1.27.14

## v0.25.3

- fix: `make build` refuses to stamp a version onto a tree that is not that version's tag (`check-version-tag`, escape hatch `ALLOW_UNTAGGED_BUILD=1`). `VERSION` defaults to the newest tag repo-wide, so an operator-run build from an untagged or older tree silently republishes under the newest tag. The guard compares `git describe --exact-match HEAD` against `$(VERSION)` and exits non-zero on mismatch.

## v0.25.2

- chore: update github.com/bborbe/sentry to v1.10.1, github.com/bborbe/service to v1.10.11, github.com/bborbe/time to v1.27.12

## v0.25.1

- chore: update github.com/bborbe/errors to v1.6.0, github.com/bborbe/http to v1.26.25, github.com/bborbe/run to v1.10.2, github.com/bborbe/sentry to v1.10.0, github.com/bborbe/service to v1.10.10, github.com/bborbe/time to v1.27.11, github.com/onsi/gomega to v1.43.0

## v0.25.0

- feat: add create-only file write — `POST /api/v1/files/{path}?create_only=1` returns 409 Conflict instead of overwriting when the path is already occupied (`WriteFileIfAbsent`, atomic under the repo mutex)

## v0.24.3

- chore: update Go to 1.27.0 and github.com/bborbe/errors to v1.5.21, github.com/bborbe/http to v1.26.24, github.com/bborbe/log to v1.6.25, github.com/bborbe/run to v1.9.37, github.com/bborbe/sentry to v1.9.27, github.com/bborbe/service to v1.10.9, github.com/bborbe/time to v1.27.10

## v0.24.2

- chore: Bump golangci-lint to v2.13.1 and errcheck to v1.20.0, and move `gofmt -w` to run after golines in the `format` target so its wrapping is normalized before the gofmt lint check (Go 1.27 toolchain compatibility)

## v0.24.1

- update Go to 1.26.6 and update dependencies (GO-2026-6179, GO-2026-6180)

## v0.24.0

- feat: Add `/gc` (garbage collector) and `/setloglevel/{level}` admin endpoints to the probe route block, replacing the previous ad-hoc `curl` invocations for log level changes and manual GC triggering
- fix: Add `ctx.Done()` cancellation guard to `yamlMergeResolver.Resolve` and `markerResolver.Resolve` loops so both abort promptly when the caller cancels; the YAML resolver now also wraps failures with the failing path name

## v0.23.3

- chore: delete `tools.go` and remove tool-dependency pollution from `go.mod` — tool CLIs (golangci-lint, osv-scanner, counterfeiter, etc.) are no longer declared as module dependencies; versions stay pinned via `tools.env` and `go run pkg@$(VERSION)`; `go.mod` shrunk from 462 to 50 lines; five `replace` workarounds removed; `go-git` removed entirely

## v0.23.2

- fix(deps): bump go-git v5.19.1 → v5.19.2 (GHSA-hc8v-wwc9-vgxm CVSS 7.1, GHSA-qgq7-7hm3-q39j CVSS 6.3) and grpc v1.80.0 → v1.83.0 (GHSA-hrxh-6v49-42gf), plus the recurring bborbe/x/containerd/otel set — master precommit was red on osv-scanner and trivy

## v0.23.1

- fix(deps): bump x/text v0.39.0 (CVE-2026-56852) + Go 1.26.5 (GO-2026-5856); suppress unreachable/unfixable transitive CVEs (containerd, x/crypto/openpgp)

## v0.23.0

- chore: ignore 3 unfixable containerd indirect-dep CVEs (GO-2026-5064/5338/5622) in .osv-scanner.toml — no upstream fix, govulncheck-clean (unreachable); unblocks CI (master was red on the newly-published advisories)
- feat: add standalone Helm chart in helm/ — one git-rest instance per `vaults` entry (StatefulSet + Service, optional Secret + monitoring Alert CRs); `existingSecret` or inline secret; `make helm-publish` pushes it to OCI. Lets quant (and third parties) deploy `vault-obsidian-<name>` instances via Helm instead of raw manifests.

## v0.22.0

- feat: Add `git_rest_quarantined_files_total` unlabeled Prometheus counter for per-file quarantine events. The counter is registered at process start and pre-initialised to zero, so the time series is visible on `/metrics` before any quarantine event has occurred. Operators can `rate(git_rest_quarantined_files_total[5m])` to spot a sudden uptick of corrupt files in a served repo.
- feat: Add `quarantine_io_failed` label value to the existing `git_rest_resolver_failures_total{category}` counter (alongside the pre-existing `unsafe_path`). The bucket covers any I/O failure in the quarantine flow (read source, git rm source, mkdir destination, write destination, git add destination) — quarantine does not use `git mv` (git refuses to move conflicted files), so the label reflects what it actually counts.
- feat: Per-file quarantine in `resolveConflictMerge` — when the conflict resolver fails on a single file, the puller moves the file to `_conflicts/<path>.<unix-ts>.md` (or `.<ts>.quarantined` for non-`.md` files) and continues the merge, instead of aborting and wedging the pod. The merge commit message uses the fixed format `merge: resolved=[<sorted-paths>] quarantined=[<sorted-paths>]`. The pod only wedges if every conflicted path fails BOTH resolve and quarantine, or if `_conflicts/` already exists as a regular file in the repo. WARN log line names each quarantined path with the resolver error and the destination. Fixes the 2026-06-02 vault-obsidian-openclaw-0 incident (3.5h pod-wedge from a single corrupt-frontmatter file).

## v0.21.0

- feat: Add `YAMLMergeResolver` for conflict resolution on markdown files with YAML frontmatter. Deep-merges frontmatter keys (theirs wins on overlap), concatenates bodies, and stages the result. On YAML parse failure, missing frontmatter delimiter, file-write error, or `git add` failure, returns the existing `ErrConflictResolutionFailed` sentinel so the puller aborts the merge (no invalid file is ever committed).
- feat: Add `--vault-write` flag / `VAULT_WRITE_MODE` env (default `false`). When `true`, the pod uses `YAMLMergeResolver`; when `false`, behavior is unchanged (`MarkerResolver`). Selection is per-process; non-vault pods are unaffected.
- feat: Add `git_rest_resolver_failures_total{category}` Prometheus counter with the four labels `yaml_parse_failed`, `no_frontmatter`, `write_failed`, `git_add_failed` pre-initialised to zero. Operators can distinguish resolver failure modes without log scraping.
- Fixes agent vault scanner skipping markdown files whose frontmatter was clobbered by `<<<<<<<` markers (157 skips observed in prod the first minutes after `agent_controller_vault_scanner_skipped_files_total{reason="duplicate_frontmatter_invalid"}` went live).

## v0.20.1

- fix: Replace `git rebase` with `git merge` in the puller's diverged-history path. Non-overlapping concurrent writes now auto-merge into a single commit (no operator action). Same-line conflicts are delegated to a pluggable `ConflictResolver`; the default `MarkerResolver` commits the merge with `<<<<<<<` / `=======` / `>>>>>>>` markers intact so both versions survive. Resolver failure aborts the merge and returns `ErrConflictResolutionFailed`. Two new counters (`git_rest_merge_outcome_total`, `git_rest_conflict_paths_total`) track merge outcomes and conflict frequency. Entry-state recovery extended to abort leftover `.git/MERGE_HEAD` from interrupted merges. Fixes vault-obsidian-openclaw-0 52h desync incident (2026-05-12): the dropped `tasks/analyse-trades-2026-05-11.md` commit would have been preserved under conflict markers instead of silently discarded.

## v0.20.0

- feat: Add `ConflictResolver` interface and `MarkerResolver` implementation for pluggable merge conflict resolution; `ErrConflictResolutionFailed` sentinel for `errors.Is` detection
- feat: Add `git_rest_merge_outcome_total` (by result label: clean/resolved/aborted) and `git_rest_conflict_paths_total` Prometheus counters with `Metrics` interface methods `IncMergeOutcome`/`IncConflictPaths`

## v0.19.7

- fix: `Pull` now auto-recovers from abandoned-rebase (`.git/rebase-merge/` or `.git/rebase-apply/` present) and bare-detached-HEAD states on entry. Previously any path leaving HEAD detached permanently wedged the puller with "fatal: HEAD does not point to a branch" until manual `kubectl exec` recovery. New `ErrRepoUnrecoverable` sentinel returned for unrecoverable states (missing `refs/remotes/origin/HEAD`, failed `git rebase --abort`); callers use `errors.Is`. Recovery actions log at INFO with `"branch"` field. Fixes `vault-obsidian-openclaw-0` stuck 0/1 Running for 2d2h (prod incident 2026-05-12).

## v0.19.6

- fix: Install `tini` as PID 1 init reaper in Docker image to prevent zombie `[git] <defunct>` accumulation. With `/main` running as PID 1, grandchild processes spawned by `git` (ssh helpers, credential helpers) were reparented to `/main` on exit but never reaped — growing to ~18,000 zombies per pod after 3 days at `PULL_INTERVAL=30s` and blocking `k3s-killall.sh` node shutdown. `tini` reaps all orphaned children and forwards SIGTERM to `/main` for graceful shutdown (prod incident 2026-05-09, `vault-obsidian-trading-0`).

## v0.19.5

- Update Go runtime from 1.26.2 to 1.26.3
- Update core bborbe/* dependencies (errors, http, run, sentry, service, time)
- Update golangci-lint to v2.12.2 and osv-scanner to v2.3.8
- Replace jingyugao/rowserrcheck with golangci/rowserrcheck
- Add docs/verifying-specs.md for spec verification workflow

## v0.19.4

- fix: `WriteFile` and `DeleteFile` are now idempotent. Re-writing a file with identical content returns 200 and logs "no changes to commit" at INFO instead of returning 500 "nothing to commit, working tree clean". Re-deleting an already-absent file returns 200 instead of 404. Fixes CQRS retry loops in `bborbe/agent` task-controller that read the 500/404 as failure and retried up to 5 times (prod incident 2026-05-06, `vault-obsidian-openclaw-0`).

## v0.19.3

- fix: `PullStateCache.ReadinessStatus()` now returns 503 immediately on `*git.RebaseConflictError`, naming the conflict path in the body (`last pull failed: rebase conflict at <path>`). Transient errors (network, auth) retain the freshness-threshold approach. A subsequent successful pull restores readiness automatically.

## v0.19.2

- fix: Replace plain `git pull` with a deterministic 4-state sync (no-op / fast-forward / push / rebase+push). Divergence between local and remote is now auto-resolved via rebase without operator intervention. Rebase content conflicts return a typed `RebaseConflictError{Path}` — repo left for human inspection, no auto-abort. The `git_rest_git_operation_errors_total` counter gains a `conflict` label; rebase conflicts increment `{operation="rebase",conflict="true"}`. Fixes the "Need to specify how to reconcile divergent branches" forever-loop (prod incident 2026-05-04, `vault-obsidian-openclaw-0`).

## v0.19.1

- fix: Decouple `/readiness` from the pull mutex. Readiness now reads a `PullStateCache` written by the background puller — the handler never invokes a git subprocess. Before the first successful pull the probe returns 503 `no successful pull yet`; after a stale cache it returns 503 with the last pull error. Body never contains `context canceled`. Fixes false-NotReady during SSH timeouts (prod incident 2026-05-03, `vault-obsidian-openclaw-0`).

## v0.19.0

- feat: Introduce `PullStateCache` in `pkg/puller/pull_state.go` recording every pull outcome (success timestamp + last error) with a configurable freshness threshold; add `--pull-timeout` / `PULL_TIMEOUT` flag (default 60s) bounding each per-pull subprocess so a stalled SSH connection cannot hold the git mutex indefinitely

## v0.18.0

- feat: Optional shared-secret HTTP auth on `/api/v1/*` via `--gateway-secret` / `GATEWAY_SECRET`. Missing or wrong `X-Gateway-Secret` → 401; missing `X-Gateway-Initator` → 500. Probes (`/healthz`, `/readiness`, `/metrics`) remain unauthenticated. Empty secret (default) disables auth and logs a startup warning — no behavior change for existing deployments.

## v0.17.0

- feat: Add `NewGatewaySecretMiddleware` in `pkg/handler/` and `CreateGatewaySecretMiddleware` in `pkg/factory/` enforcing `X-Gateway-Initator` (500) and `X-Gateway-Secret` (401) header checks, stripping the secret before forwarding to the inner handler

## v0.16.0

- fix: `runGitCmd` now sets `GIT_SSH_COMMAND` for git network ops at startup, fixing the v0.15.0 bug where `syncOnStartup`'s pull/push failed with "Host key verification failed" because the SSH wrapper used by the periodic puller was not applied to the bootstrap path.
- feat: New `GIT_SSH_COMMAND` env var (and `--git-ssh-command` arg) for explicit SSH wrapper override. When unset, derives from `GIT_SSH_KEY` using the same format `pkg/git` already uses (`ssh -i <key> -o UserKnownHostsFile=/dev/null -o StrictHostKeyChecking=no`). Existing deployments need no config change.

## v0.15.0

- feat: Pull and push the configured remote at startup, after `recoverUntracked`. Closes the gap where recovery commits sat locally until the next API write (live incident 2026-04-28: `vault-obsidian-trading` recovered the orphan untracked file but readiness stayed 503 because the recovery commit was never pushed). No-op for local-only repos.

## v0.14.0

- feat: Auto-commit untracked files in the working tree on startup. Recovers from crashes between `os.WriteFile` and `git add` (e.g. OOM mid-write) without manual intervention. Push is deferred to the existing puller / next API call.

## v0.13.0

- feat: Auto-remove stale `*.lock` files in `.git/` on startup. Self-heals from prior crashes (OOM, signal kill) without manual intervention.

## v0.12.1

- docs: Rewrite README with features, quick start, configuration tables, and bootstrap modes
- docs: Add docs/api.md (full endpoint reference) and docs/deployment.md (standalone + K8s patterns)

## v0.12.0

- feat: Skip push and pull operations gracefully when no remote is configured

## v0.11.0

- feat: Add local repository initialization when no remote URL is configured

## v0.10.0

- feat: Add `--git-user-name` / `GIT_USER_NAME` and `--git-user-email` / `GIT_USER_EMAIL` flags; when set, configure `user.name` and `user.email` in the repository via `git config` on startup

## v0.9.0

- feat: Add `--git-remote-url` / `GIT_REMOTE_URL` flag; when set and repo has no `.git` directory, clone the remote on startup with parent directory creation via `os.MkdirAll`

## v0.8.0

- feat: Add SSH key support via `--git-ssh-key` / `GIT_SSH_KEY` flag; sets `GIT_SSH_COMMAND` on all git operations when key path is configured, with fast-fail validation that the key file exists at startup

## v0.7.1

- refactor: Replace `http.NewServeMux` with `gorilla/mux.NewRouter().SkipClean(true)` so path traversal attempts reach `validatePath` and return 400 Bad Request

## v0.7.0

- feat: Pre-initialize `HTTPRequestsTotal` counter for known method/path/status combinations to ensure time series are present before first request
- chore: Add missing `factory_suite_test.go` Ginkgo test suite bootstrap for `pkg/factory`

## v0.6.10

- fix: Add `ctx.Done()` cancellation check in `ListFiles` range loop to respect context cancellation for large repositories

## v0.6.9

- refactor: Fix file layout ordering in `pkg/metrics` and `pkg/git` — move counterfeiter directives directly above interfaces, reorder struct/constructor to follow Interface → Constructor → Struct → Methods pattern

## v0.6.8

- refactor: Inject `libtime.CurrentDateTimeGetter` into `pkg/git` to replace `time.Now()` calls; replace `time.Duration` with `libtime.Duration` in `pkg/puller` and `main.go`

## v0.6.7

- refactor: Replace `errors.Wrapf` calls without format verbs with `errors.Wrap` in `main.go` and `pkg/git/git.go`

## v0.6.6

- refactor: Convert all HTTP handlers from `http.Handler` with manual JSON error writing to `libhttp.WithError` + `libhttp.NewJSONErrorHandler` pattern; replace `writeJSONError`/`writeJSONOK` helpers with `libhttp.WrapWithStatusCode` and `libhttp.SendJSONResponse`; replace custom healthz handler with `libhttp.NewPrintHandler("OK")`; update factory functions to wrap handlers with `NewJSONErrorHandler`

## v0.6.5

- test: Add targeted tests for `pkg/git` error paths (invalid glob pattern, non-existent repo path, no-remote repo) and `pkg/handler.NewHealthzHandler` to bring `pkg/git` coverage to ≥80%

## v0.6.4

- refactor: Define `Metrics` interface in `pkg/metrics/` with `NewMetrics()` Prometheus-backed implementation; inject into `git.New()` and `NewMetricsMiddleware()` via constructor params, removing direct package-level var access from `pkg/git/`; normalize HTTP path labels to `/api/v1/files/{path}` to prevent unbounded cardinality; add `FakeMetrics` counterfeiter mock; pre-initialize `GitOperationErrors` counter for all known operations

## v0.6.3

- fix: Set ReadTimeout (60s), WriteTimeout (60s), and IdleTimeout (120s) on HTTP server to prevent slow-client resource exhaustion attacks

## v0.6.2

- refactor: Extract `filesDispatch` and `metricsMiddleware` from `main.go` into `pkg/handler/` as `NewFilesDispatchHandler` and `NewMetricsMiddleware`; add corresponding `CreateFilesDispatchHandler` and `CreateMetricsMiddleware` factory functions in `pkg/factory/`; add unit tests for both handlers

## v0.6.1

- refactor: Replace fragile `err.Error() == "http: request body too large"` string check with typed `errors.As(err, &maxBytesErr)` using `*http.MaxBytesError` in files_post handler

## v0.6.0

- feat: Add ErrInvalidPath sentinel error to pkg/git and update validatePath to wrap all validation failures with it, including new .git directory component check; update all three file handlers to use errors.Is(err, git.ErrInvalidPath) instead of string matching for 400 vs 500 routing

## v0.5.5

- chore: Add counterfeiter:generate directive to Puller interface and generate FakePuller mock in mocks/puller.go

## v0.5.4

- chore: Align main_test.go suite setup with canonical pattern (time.Local, format.TruncatedDiff, GinkgoConfiguration timeout, //go:generate directive, -mod=vendor)

## v0.5.3

- refactor: Replace errors.Wrapf with errors.Wrap for plain string messages (no format verbs) in pkg/git/git.go

## v0.5.2

- refactor: Replace flag-based main with service.Main pattern supporting CLI flags and environment variables via github.com/bborbe/service; add BuildInfoMetrics gauge git_rest_build_info; use libhttp.NewServer for graceful shutdown

## v0.5.1

- chore: Run full automated code review and generate fix prompts for Critical/Important findings

## v0.5.0

- feat: Add production Dockerfile and docker build/upload/clean/buca targets to Makefile; remove Makefile.docker

## v0.4.1

- refactor: Move Counterfeiter FakeGit mock from pkg/git/mocks/ to top-level mocks/ directory, update counterfeiter:generate annotation and all test imports

## v0.4.0

- feat: Implement git-rest HTTP server with file CRUD, periodic git pull, health/readiness probes, and Prometheus metrics

## v0.3.0

- feat: Add pkg/handler package with HTTP handlers for files CRUD, healthz, readiness, and JSON error helpers
- feat: Add pkg/factory package with Create* factory functions wiring handlers to git.Git

## v0.2.0

- feat: Add pkg/git package with Git interface, serialized shell operations, path validation, and Counterfeiter mock

## v0.1.0

- Initial project setup
- Add dark-factory config, spec, and definition of done
