---
status: completed
approved: "2026-12-28T16:19:39Z"
generating: "2026-12-28T16:40:03Z"
prompted: "2026-12-28T16:52:11Z"
verifying: "2026-12-28T17:29:44Z"
completed: "2026-12-28T17:29:50Z"
branch: dark-factory/repack-prune-unreachable
task: 9c17f095-e95c-52b8-a37a-719cfdedfa41
---

## Summary

- The periodic incremental repack added by spec 030 (`--repack-interval`, `git repack -d`) packs only **reachable** loose objects: unreachable loose objects — the dropped lock commits' trees — stay loose until the daily `git gc`'s `git prune --expire=2.weeks.ago`.
- git-rest gains a prune step in the repack: after `git repack -d`, `Repack` runs `git prune --expire=<seconds>.seconds.ago` (the expiry rendered from the duration in seconds, never a Go duration string — git's approxidate misparses `15m` as ~13 days ago and `30m` as now) so unreachable loose objects older than a short expiry are removed on the repack schedule.
- New flag `--prune-expire` / `PRUNE_EXPIRE` (default `15m`). It only runs when the repack loop runs (`--repack-interval` > 0, default `0`), so every existing deployment is unchanged.
- A new `prune` operation is measured in the existing git-operation duration histogram and error counter.

## Problem

git-rest v0.52.0 went live on the dev openclaw vault on 2026-12-28 14:25 UTC with `repackInterval: 30m`. The first post-repack reading (15:14:45 UTC) showed `git count-objects -v` `size` **2,427,032 KiB** (2.4 GB), far above the 1 GiB bound: 3,133 loose objects older than the repack start (1,664,337 KiB) were **not** in the new pack (0/3,133), and 25/25 sampled commits among them are unreachable from every ref — 38/40 sampled subjects `git-rest: lock …`, i.e. dropped lock commits, each leaving its 1.82 MB `tasks/` tree loose.

`git repack -d` without `-a`/`-A` packs only reachable loose objects (confirmed on a scratch repo: one unreachable loose commit survives `git repack -d`, count 4 → 1). The unreachable garbage accumulates at ~1 GB/h: Prometheus `git_rest_lock_attempts_total` over the last hour read `rejected` 704, `exhausted` 56, `won` 0 — every lock attempt is rejected and dropped. The daily `git gc`'s `git prune --expire=2.weeks.ago` leaves unreachable objects for two weeks, so the loose set never drops below ~1.6 GB and the 1 GiB bound cannot pass.

`git prune --dry-run --expire=15.minutes.ago` on the live repo measured **831.77 s ≈ 14 min** (15:37:46 → 15:51:38 UTC) — the reachability walk over 1.6 M objects is the cost. A prune on every 30-min repack tick is ~50 % duty on the 2-CPU container.

**git's `--expire` is approxidate, not a Go duration.** Measured on a temp repo (git 2.98.0, unreachable loose objects with mtime 20 minutes old): `--expire=15m` pruned 0/3 (parsed as ~13 days ago), `--expire=15m0s` pruned 0/3, `--expire=30m` pruned 3/3 (parsed as now), `--expire=900s` pruned 3/3, while `--expire=15.minutes.ago` and `--expire=900.seconds.ago` pruned exactly the old objects. The implementation must render the expiry as `<seconds>.seconds.ago` (or `@<unix-now-minus-expiry>`), never `duration.String()`.

## Goal

With the repack loop enabled (`--repack-interval=30m`), each repack tick also prunes unreachable loose objects older than `--prune-expire` (default `15m`, rendered to git as `<seconds>.seconds.ago`): the loose-object set stays bounded by one repack cycle of reachable growth plus one prune expiry of unreachable growth. With `--repack-interval=0` (the default) nothing changes.

## Non-goals

- Changing `git repack -d` (no `-a`/`-A`), the repack interval, the repack marker, or the daily `git gc` schedule.
- Reducing the lock-path garbage at source (the rejected lock attempts) — a separate lock-switch concern.
- Running the prune on its own interval or as a separate loop — it runs with the repack.
- This spec's prompts do not change any `bborbe/nuke` file: the default `15m` applies wherever the repack loop is already enabled; the Rung-2/Rung-3 operator steps bump the image pin (`VERSION`) as part of the rollout.

## Assumptions

- git's `--expire` takes an approxidate, not a Go duration: the code renders the expiry as `<seconds>.seconds.ago` (e.g. `900.seconds.ago`), and a unit test asserts the exact argument.
- `git prune --expire=<n>.seconds.ago` removes only unreachable loose objects older than `<n>` seconds; objects younger than the expiry (including in-flight lock commits) are kept.
- The prune runs outside the repository mutex, like `GarbageCollect` and `Repack`, so reads and writes continue while it walks the graph.
- The prune only runs when the repack loop is enabled (`--repack-interval` > 0); the prune flag alone does not start a loop.
- The existing `Repack` marker (`.git/git-rest-repack-last-run`) stays the schedule anchor; a prune failure is logged and never ends the loop.

## Acceptance Criteria

- [ ] **AC1 — Flag, env, default, validation and log lines.** Evidence: `--help` lists `--prune-expire` with default `15m`; `--repack-interval=30m --prune-expire=0` exits non-zero with a validation error; a repack tick logs `git-rest: scheduled repack prune started` then `git-rest: scheduled repack prune finished` (emitted from `pkg/git` `Repack`, which returns nil for a prune failure); a failing prune (induced by making the directory holding only the unreachable object read-only, so only `git prune` fails and `git repack -d` succeeds) logs `git-rest: scheduled repack prune failed` and the loop keeps running; with `--repack-interval=0 --prune-expire=15m` no prune runs (the old unreachable object survives `git cat-file -e` and no `operation="prune"` series increments).
- [ ] **AC2 — `Repack` runs `git repack -d` then `git prune --expire=<seconds>.seconds.ago`, and the cutoff is the expiry.** Evidence: integration test on a temp repository with three loose objects — a reachable commit, an unreachable loose object with mtime 20 minutes old, and an unreachable loose object with mtime 5 minutes old — and `--prune-expire=15m`: after `Repack`, `git count-objects -v` `count` is **1** (the 5-minute-old unreachable object survives), `git cat-file -e <young-sha>` exits 0, `git cat-file -e <old-sha>` exits non-zero, and the reachable object is in the pack (`git count-objects -v` `in-pack` ≥ 1); a second run with an unreachable object 20 minutes old and `--prune-expire=30m` keeps that object (`git cat-file -e <sha>` exits 0). Unit test on the rendered command argument: `--prune-expire=15m` renders `--expire=900.seconds.ago` (never `15m`/`15m0s`).
- [ ] **AC3 — The repack schedule and the gc loop are unchanged.** Evidence: `git diff origin/master -- pkg/gc/gc.go pkg/gc/repack.go | grep -E '^-[^-]'` returns 0 lines; the existing repack and gc specs still pass (`go test ./pkg/gc -ginkgo.focus 'Repack'` and `-ginkgo.focus 'gc'`); `--help` still shows `--repack-interval` default `0` and `--gc-interval` default `24h`.
- [ ] **AC4 — The prune operation is measured.** Evidence: `prune` is added to the `init()` pre-initialisation of `git_rest_git_operation_errors_total` (with label `conflict=""`); after a prune `/metrics` carries `git_rest_git_operation_duration_seconds_count{operation="prune"}` ≥ 1; a failing prune (induced by making the loose object's directory read-only) increments `git_rest_git_operation_errors_total{conflict="",operation="prune"}`.
- [ ] **AC5 — Docs.** Evidence: `grep -n 'PRUNE_EXPIRE' docs/deployment.md README.md` returns ≥ 1 line in each; `grep -n 'git prune' docs/deployment.md` returns ≥ 1 line; `docs/deployment.md` § Garbage collection states the default `15m`, the `<seconds>.seconds.ago` rendering, and the approxidate gotcha (never a Go duration string — `15m` parses as ~13 days ago, `30m` as now).
- [ ] **Post-Deploy (Rung-2):** on nuke dev the openclaw vault runs the released tag, the repack tick logs the prune, and the loose-object size stays ≤ 1,048,576 KiB across one repack cycle — evidence: `deploy_check` output equals `deploy_target`; `kubectlnukedev -n dev logs vault-obsidian-openclaw-0 --since=1h | grep -c 'scheduled repack prune finished'` returns ≥ 1 and the prune metric `git_rest_git_operation_duration_seconds_count{operation="prune"}` ≥ 1; `ssh nuke-k3s-dev-worker-0.hm.benjamin-borbe.de 'sudo git -C /var/lib/rancher/k3s/storage/pvc-653d93ad-b5d5-4a2c-a445-06361ae8f168_dev_datadir-vault-obsidian-openclaw-0 count-objects -v'` sampled every 5 minutes for 35 minutes (7 samples spanning one repack tick) reads `size` ≤ 1,048,576 KiB at every sample.
  - `deploy_check:` `spec=$(kubectlnukedev -n dev get statefulset/vault-obsidian-openclaw -o jsonpath='{.spec.template.spec.containers[0].image}'); pod=$(kubectlnukedev -n dev get pod vault-obsidian-openclaw-0 -o jsonpath='{.spec.containers[0].image}'); ready=$(kubectlnukedev -n dev get pod vault-obsidian-openclaw-0 -o jsonpath='{.status.conditions[?(@.type=="Ready")].status}'); [ "$spec" = "$pod" ] || { echo "spec $spec != pod $pod"; exit 1; }; [ "$ready" = "True" ] || { echo "pod not Ready"; exit 1; }; echo "${spec##*:}"`
  - `deploy_target:` `$(git -C ~/code/git-rest fetch -q --tags origin && git -C ~/code/git-rest describe --tags --abbrev=0 origin/master)`

## Verification

### Container-executable (runs inside the YOLO container at prompt time)

- `make precommit`
- `go test ./pkg/gc -ginkgo.focus 'Repack'`
- `go test ./pkg/git -ginkgo.focus 'Repack'`

### Operator-executable (host, after merge — rung 1 per `docs/verifying-specs.md`)

- Build a fresh binary, init a temp repo with a reachable loose commit and an old unreachable loose commit, run with `--repack-interval=1s --prune-expire=1m`: `git count-objects -v` `count` drops to 0; `/metrics` carries `operation="prune"` ≥ 1.

### Rung 2 (dev, after merge — required because the live-volume bound is the spec's acceptance criterion, per `docs/verifying-specs.md`)

- Publish the image: release through the repo's flow and run `VERSION=<released tag> make buca` (or `make build BUILD_TARGET=sun REF=<tag> VERSION=<tag>`).
- Bump `VERSION` in `~/code/nuke/git-rest/Makefile` (the chart is unchanged: the prune default applies with the existing `repackInterval: 30m`), fast-forward `~/code/nuke-dev`, run `BRANCH=dev make mirror`, then `cd ~/code/nuke-dev/git-rest && BRANCH=dev make apply`, then `kubectlnukedev -n dev rollout restart statefulset/vault-obsidian-openclaw` and `kubectlnukedev -n dev rollout status statefulset/vault-obsidian-openclaw --timeout=120s`.
- `kubectlnukedev -n dev logs vault-obsidian-openclaw-0 --since=1h | grep -c 'scheduled repack prune finished'` ≥ 1 and the prune metric ≥ 1; `git count-objects -v` `size` sampled across one repack cycle reads ≤ 1,048,576 KiB.

### Rung 3 (prod, after merge — operator only)

- The same apply with `BRANCH=master` for the prod stage, per `docs/verifying-specs.md` § Rung 3.

## Desired Behavior

1. **Flag and default.** `--prune-expire` / `PRUNE_EXPIRE`, type `libtime.Duration`, default `15m`. A value ≤ 0 is rejected at startup when `--repack-interval` > 0 (validation error; no silent skip).
2. **Repack order.** `Repack` runs `git repack -d`, then `git prune --expire=<seconds>.seconds.ago`; each step is timed into its own operation (`repack`, `prune`) and its own error counter.
3. **Rendering.** The expiry is rendered as `<seconds>.seconds.ago` from the duration's seconds (e.g. `15m` → `900.seconds.ago`), never a Go duration string.
4. **No prune loop.** The prune runs only inside a repack tick; `--repack-interval=0` means no repack and no prune.
5. **Failure.** `pkg/git` `Repack` logs `git-rest: scheduled repack prune started` / `finished` / `failed`; a prune failure increments `git_rest_git_operation_errors_total{conflict="",operation="prune"}`, returns nil (the runner logs `scheduled repack finished`), and never ends the loop or rolls back the repack.
6. **The gc loop is unchanged.** `--gc-interval` default `24h`, `GarbageCollect` still runs `git gc`.

## Constraints

- No change to the gc loop, the gc marker, the repack interval, or the repack marker.
- Errors wrapped with `github.com/bborbe/errors`; `log/slog`; injected `libtime` getter; `prune` added to the `init()` pre-initialised operations list; Interface → Constructor → Struct → Method.
- Ginkgo v2 / Gomega tests with Counterfeiter mocks (`docs/dod.md`).
- No new runtime dependency; no new chart value; no nuke values change.

## Failure Modes

| Trigger | Expected behaviour | Detection | Concurrency | Recovery | Reversibility |
|---|---|---|---|---|---|
| `git prune` fails (lock, killed) | logged `git-rest: scheduled repack prune failed`, error counter incremented, loop keeps running | WARN log; `git_rest_git_operation_errors_total{conflict="",operation="prune"}` | a concurrent commit/fetch holds an object lock | next repack tick retries | reversible — unreachable objects stay loose |
| Expiry argument misparsed by git (Go duration instead of approxidate) | the code renders `<seconds>.seconds.ago` and a unit test asserts the argument; if a regression reintroduces a Go duration string, `15m` leaves old objects unpruned and `30m` prunes fresh objects | the rendered argument in the prune log; the temp-repo test pins object ages | n/a | fix the rendering; a misparse that pruned fresh objects is **irreversible** (in-flight lock commits lost) | **irreversible** when `--expire=30m` parses as now |
| Prune longer than the repack interval (measured ~14 min for 30m) | the runner resets its timer after `runOnce`, so the next tick is delayed by the prune's duration | `git_rest_git_operation_duration_seconds_bucket{operation="prune"}`; started/finished log timing | next tick delayed; pod restart mid-prune | next tick after the prune returns | reversible |
| Pod restarts mid-prune | the repack marker was stamped at start; the next pod waits the remainder of the interval, then retries | startup log `first_run_in` | n/a | retried at the next tick | reversible |
| Clock skew (pod clock ahead of the objects' mtime) | a forward-skewed clock makes the expiry look older → fresh objects pruned; the pod clock is synced by the cluster | the rendered `--expire` argument; object mtimes | in-flight commits | none — irreversible | **irreversible** if the clock is far ahead |
| Resource pressure (prune walks ~1.6 M objects on a 2-CPU container, deletes files) | the prune may be killed or slow; the loop continues; the pod's memory limit is unchanged | `git_rest_git_operation_duration_seconds_bucket{operation="prune"}`; pod restarts | a concurrent commit/fetch | next tick retries | reversible |
| Unreachable object younger than the expiry | kept (not pruned) | `count` includes it until the next expiry window | in-flight commits | pruned on a later tick | n/a |

## Security / Abuse Cases

- The prune path is a fixed git command with a rendered duration argument; no user input reaches it.
- No new HTTP route.
- `git prune` runs with the same privileges as `git gc` / `git repack -d`.

## Suggested Decomposition

| # | Prompt focus | Covers DBs | Covers ACs | Depends on |
|---|---|---|---|---|
| 1 | `Repack` prune step (`git prune --expire=<seconds>.seconds.ago`) + `--prune-expire` flag and rendering in `pkg/git`, the `prune` metric series and the `pkg/git` tests | DB1, DB2, DB3, DB4, DB5, DB6 | AC1, AC2, AC3, AC4 | — |
| 2 | Docs: `docs/deployment.md` § Garbage collection and the `README.md` flag table; `CHANGELOG.md` `## Unreleased` bullet | — | AC5 | 1 |

## Alternatives Considered

- **Pass the Go duration string to `--expire`** — git's approxidate misparses it (`15m` → ~13 days ago, `30m` → now); rejected by the measured temp-repo test.
- **Prune every 30 min from a separate loop** — extra knob and loop for no benefit; the prune belongs to the repack tick.
- **Prune with the daily gc's 2-week expiry** — leaves the unreachable residue for two weeks (the defect this fixes).
- **Fix the lock path's rejected attempts at source** — a separate lock-switch concern; the bound must hold regardless of where the garbage comes from.
- **`git repack -a -d`** — packs reachable objects into one pack but leaves loose unreachable objects; no prune.

## Do-Nothing Option

Keeping today's behaviour is not acceptable: the deployed 30-min `git repack -d` loop leaves the loose set at ~2.4–2.7 GB (measured 2026-12-28 15:14–15:37 UTC) — over the 1 GiB bound — and the unreachable garbage grows ~1 GB/h, so the volume would fall back below the 14 % free bar within days.
