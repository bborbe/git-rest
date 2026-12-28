---
status: completed
approved: "2026-12-28T10:58:01Z"
generating: "2026-12-28T11:03:08Z"
prompted: "2026-12-28T11:28:06Z"
verifying: "2026-12-28T12:17:25Z"
completed: "2026-12-28T12:17:31Z"
branch: dark-factory/periodic-incremental-repack
task: ac04204a-6e54-5d55-99d3-8b730ea26996
---

## Summary

- git-rest gains a periodic incremental repack: `--repack-interval` / `REPACK_INTERVAL` (default `0`, disabled) runs `git repack -d` every interval, packing the loose objects into a new pack and deleting the loose copies — no prune, no reflog, no pack-refs.
- The existing scheduled full `git gc` (`--gc-interval`, default `24h`) stays exactly as it is and keeps doing the prune and pack consolidation.
- The schedule is anchored on the marker `.git/git-rest-repack-last-run` (same semantics as `.git/git-rest-gc-last-run`), so a pod restart neither resets nor delays the repack past the interval.
- The helm chart renders `REPACK_INTERVAL` from a per-vault `repackInterval` value; unset renders no env var, so every existing deployment is unchanged.
- A new `repack` operation is measured in the existing `git_rest_git_operation_duration_seconds{operation="repack"}` histogram and `git_rest_git_operation_errors_total{conflict="",operation="repack"}` counter.

## Problem

The dev openclaw vault repo (`vault-obsidian-openclaw-0`, nuke-k3s-dev-worker-0, PVC `pvc-653d93ad-b5d5-4a2c-a445-06361ae8f168_dev_datadir-vault-obsidian-openclaw-0`) accumulates loose objects at ~1.15 GiB/h: measured 2026-12-28 10:26 UTC, 51,375 loose objects / 25,451,492 KiB, all created since the last gc's repack deleted the previous loose set at 2026-12-27 12:53:34 UTC (21.7 h earlier). Most of the volume is the 1.82 MB `tasks/` tree object (42,283 entries) rewritten on every git-rest commit (~520 commits/h).

The only collection today is the scheduled `git gc` every 24 h. Its cost on this repo is large: the one completed run (2026-12-26) took 4,105 s ≈ 68 min, its repack alone wrote a 788 MB pack in ~40 min, and the remaining `git prune`/reflog phases walk ~1.5 M objects. A 1 GiB peak at 1.15 GiB/h needs a collection every ≤ ~50 min, so shortening `--gc-interval` cannot hold that cadence: a 68-min gc would run back to back and re-create the CPU starvation fixed on 2026-12-09 (the task `git-rest's Back-to-Back git gc Starves the openclaw Vault and Stalls PR Reviews`). Re-enabling git's auto-maintenance (`gc.auto` / `gc.autoPackLimit`) is the same rejected mechanism.

`git repack -d` without `-a`/`-A` packs only the unpacked (loose) objects into a new pack and removes the packed loose objects. It runs no prune and no reflog expiry, so its cost tracks the loose volume (≤ ~0.6 GB per 30 min at the measured rate) rather than the whole object store.

## Goal

With `--repack-interval=30m`, git-rest runs one `git repack -d` per interval (anchored on `.git/git-rest-repack-last-run`), so the loose-object set never grows past ~half the interval's accumulation while the daily `git gc` still prunes and consolidates the packs. With `--repack-interval=0` (the default) no repack loop runs and the process behaves exactly as today. The helm chart lets a vault set its own interval through `vaults[].repackInterval`, rendering `REPACK_INTERVAL` only when set.

## Non-goals

- Changing `--gc-interval`, the `git gc` command, or the gc schedule.
- Changing `pack.threads` / `pack.windowMemory` / `pack.deltaCacheSize` (`ConfigurePackMemory`).
- Re-enabling git auto-maintenance (`gc.auto`, `maintenance.auto`).
- Changing the commit rate, write coalescing, or the vault layout.
- This spec's prompts do not change any `bborbe/nuke` file; the Rung-2/Rung-3 operator steps set `repackInterval: 30m` on the openclaw vault in the stage values file as part of the rollout.
- A full repack (`git repack -a`/`-A`) on the short interval — that stays the daily gc's job.
- A top-level chart-wide `repackInterval` default — only the per-vault `vaults[].repackInterval` is added; a global default can be added later when a consumer needs it.

## Assumptions

- `git repack -d` without `-a`/`-A` packs the loose objects into a new pack and deletes the loose copies of the packed objects; existing packs are left untouched.
- A repack may run concurrently with git-rest's own git commands (same as today's `GarbageCollect`, which runs outside the repository mutex): git writes the new pack to a temporary file and renames it, and concurrent commits add new loose objects that stay loose for the next run.
- The marker file `.git/git-rest-repack-last-run` lives inside `.git` and is never committed; its modification time is stamped before the repack starts, exactly like `.git/git-rest-gc-last-run`.
- The helm chart's `vaults[]` list already carries per-vault overrides (`pullTimeout`, `flushTimeout`), so a per-vault `repackInterval` follows the existing template pattern.
- The existing gc schedule semantics are documented in `docs/deployment.md` § Garbage collection; the repack loop mirrors them and AC6 extends that section.

## Acceptance Criteria

- [ ] **AC1 — Flag, env, default and log lines.** Evidence: `--help` lists `--repack-interval` with default `0`; `REPACK_INTERVAL=0` (or unset) logs `git-rest: scheduled repack disabled` at startup and runs no `git repack` (`fakeGit.RepackCallCount() == 0` in the disabled-interval spec); `REPACK_INTERVAL=30m` logs `git-rest: scheduled repack enabled interval=30m first_run_in=<d>`; a repack logs `git-rest: scheduled repack started` then `git-rest: scheduled repack finished`; a failed repack logs `git-rest: scheduled repack failed`; an unreadable marker logs `last repack time unreadable, waiting one interval`.
- [ ] **AC2 — One repack per interval, anchored on the marker.** Evidence: unit tests in `pkg/gc` (fake `Git`, fake clock) asserting `fakeGit.RepackCallCount()` and the marker mtime: with the fake clock advanced 3 intervals `RepackCallCount() == 3`; waits a full interval when the last repack just happened (`== 0`); runs at once when the last repack is older than the interval (`== 1`); waits only the remainder of the interval after a restart (`== 1`); waits a full interval when the marker time cannot be read (`== 0`); keeps running after a repack fails (a second call lands on the next tick).
- [ ] **AC3 — `Repack` runs `git repack -d` and removes the packed loose objects.** Evidence: integration test on a temp repository: commit files, assert `git count-objects -v` `count` > 0 and the pack count, run `Repack`, then `git count-objects -v` `count` is 0, the existing pack files are still present, and the pack count increased by exactly one.
- [ ] **AC4 — Chart renders `REPACK_INTERVAL` only when set.** Evidence: `helm template` with `vaults[0].repackInterval: 30m` renders `REPACK_INTERVAL` = `30m` on that vault's StatefulSet and not on a vault without it; with no `repackInterval` anywhere the env var is absent from every StatefulSet.
- [ ] **AC5 — The repack operation is measured.** Evidence: `repack` is added to the `init()` pre-initialisation of `git_rest_git_operation_errors_total` (with label `conflict=""`), so `/metrics` shows `git_rest_git_operation_errors_total{conflict="",operation="repack"} 0` before the first failure; after a repack `/metrics` carries `git_rest_git_operation_duration_seconds_count{operation="repack"}` ≥ 1 (the same shape as the existing `gc` operation, whose duration series is not pre-initialised); a failing repack increments `git_rest_git_operation_errors_total{conflict="",operation="repack"}`.
- [ ] **AC6 — Docs.** Evidence: `grep -n 'REPACK_INTERVAL' docs/deployment.md README.md` returns ≥ 1 line in each; `grep -n 'git repack -d' docs/deployment.md` returns ≥ 1 line; `docs/deployment.md` § Garbage collection states the default `0` and that the daily gc still prunes and consolidates; `grep -n 'repackInterval' helm/README.md` returns ≥ 1 line.
- [ ] **AC7 — The gc loop is unchanged.** Evidence: `git diff origin/master -- pkg/gc/gc.go | grep -E '^-[^-]'` returns 0 lines (no gc line removed or rewritten); `go test ./pkg/gc -ginkgo.focus 'gc'` passes with the gc specs actually run (the ginkgo summary reports the gc spec count > 0); `--gc-interval` still defaults to `24h`.
- [ ] **Post-Deploy (Rung-2):** on nuke dev the openclaw vault runs the released tag with `REPACK_INTERVAL` set to the configured interval, and the repack loop fires — evidence: `deploy_check` output equals `deploy_target`; `kubectlnukedev -n dev get statefulset/vault-obsidian-openclaw -o jsonpath='{.spec.template.spec.containers[0].env[?(@.name=="REPACK_INTERVAL")].value}'` prints `30m`; after one interval `kubectlnukedev -n dev logs vault-obsidian-openclaw-0 --since=1h | grep -c 'git-rest: scheduled repack finished'` returns ≥ 1; and `git -C <PVC> count-objects -v` `size` reads ≤ 1,048,576 KiB.
  - `deploy_check:` `spec=$(kubectlnukedev -n dev get statefulset/vault-obsidian-openclaw -o jsonpath='{.spec.template.spec.containers[0].image}'); pod=$(kubectlnukedev -n dev get pod vault-obsidian-openclaw-0 -o jsonpath='{.spec.containers[0].image}'); ready=$(kubectlnukedev -n dev get pod vault-obsidian-openclaw-0 -o jsonpath='{.status.conditions[?(@.type=="Ready")].status}'); [ "$spec" = "$pod" ] || { echo "spec $spec != pod $pod"; exit 1; }; [ "$ready" = "True" ] || { echo "pod not Ready"; exit 1; }; echo "${spec##*:}"`
  - `deploy_target:` `$(git -C ~/code/git-rest fetch -q --tags origin && git -C ~/code/git-rest describe --tags --abbrev=0 origin/master)`

## Verification

### Container-executable (runs inside the YOLO container at prompt time)

- `make precommit`
- `go test ./pkg/gc -ginkgo.focus 'Repack'` (the new specs are named `Repack …`)
- `go test ./pkg/git -ginkgo.focus 'Repack'` (case-sensitive: does not match `ConfigurePackMemory`)
- `helm template helm --set 'vaults[0].name=openclaw,vaults[0].repoUrl=x,vaults[0].repackInterval=30m'` (grep for `REPACK_INTERVAL`)

### Operator-executable (host, after merge — rung 1 per `docs/verifying-specs.md`)

- Build a fresh binary, init a temp repo with loose objects, run it with `--repack-interval=1s` and confirm `git count-objects -v` `count` drops to 0 and a new pack appears; confirm `/metrics` carries `git_rest_git_operation_duration_seconds_count{operation="repack"}` ≥ 1.

### Rung 2 (dev, after merge — the spec adds a CLI env var and a StatefulSet template change, per `docs/verifying-specs.md`)

- Publish the chart and the image: bump `helm/Chart.yaml` `version`, run `make helm-publish`; release through the repo's flow and run `VERSION=<released tag> make buca` (or `make build BUILD_TARGET=sun REF=<sha> VERSION=<tag>`) to publish `bborbe/git-rest:<tag>`.
- In `bborbe/nuke` (its own PR): bump `CHART_VERSION` and `VERSION` in `~/code/nuke/git-rest/Makefile`, and set `repackInterval: 30m` on the openclaw vault entry in `values-dev.yaml`; fast-forward the checkout (`git -C ~/code/nuke fetch && git -C ~/code/nuke merge --ff-only origin/master`), then `cd ~/code/nuke/git-rest && BRANCH=dev make apply`.
- `kubectlnukedev -n dev get statefulset vault-obsidian-openclaw -o jsonpath='{.spec.template.spec.containers[0].env[?(@.name=="REPACK_INTERVAL")].value}'` returns `30m`.
- After one interval, `kubectlnukedev -n dev logs vault-obsidian-openclaw-0 --since=1h | grep -c 'git-rest: scheduled repack finished'` returns ≥ 1, and `git -C <PVC> count-objects -v` `size` reads ≤ 1,048,576 KiB.
- Assert the Post-Deploy (Rung-2) AC before asserting anything else about the cluster.

### Rung 3 (prod, after merge — operator only)

- The same chart/image bump and `repackInterval: 30m` on the openclaw vault in `values-prod.yaml`, applied with `BRANCH=master` per `docs/verifying-specs.md` § Rung 3.

## Desired Behavior

1. **Flag and default.** `--repack-interval` / `REPACK_INTERVAL`, type `libtime.Duration`, default `0`. An interval ≤ 0 disables the loop: the runner logs `git-rest: scheduled repack disabled`, waits for the context to end and returns its error, and runs no `git repack`.
2. **Schedule.** Same anchoring as the gc runner: the delay before the first repack is the part of the interval not yet elapsed since the marker's modification time (zero when overdue); a marker that cannot be read costs one full interval; a marker that does not exist is created with the current time (first repack one full interval away); after each run the next tick is scheduled one interval after the previous tick; a failed repack is logged (`git-rest: scheduled repack failed`) and never ends the loop.
3. **Marker.** `.git/git-rest-repack-last-run`, stamped before the repack starts (the same `os.Chtimes` approach as `stampGarbageCollect`).
4. **Command.** `git repack -d` run in the repository path, outside the repository mutex, logged `git-rest: scheduled repack started` / `git-rest: scheduled repack finished`, and timed into `git_rest_git_operation_duration_seconds{operation="repack"}`; a failure increments `git_rest_git_operation_errors_total{conflict="",operation="repack"}`.
5. **Helm.** `vaults[].repackInterval` renders `- name: REPACK_INTERVAL` with the quoted value on that vault's StatefulSet; unset renders no env var.
6. **The gc loop is unchanged.** `--gc-interval` default `24h`, `GarbageCollect` still runs `git gc`, its tests and logs unchanged.

## Constraints

- No change to the gc loop, the gc marker, or the gc metrics.
- Errors are wrapped with `github.com/bborbe/errors`; logging uses `log/slog`; new code takes timestamps from the injected `libtime` getter, not `time.Now()` (existing `time.Now()` calls in `pkg/git` are out of scope); new Prometheus series are pre-initialised in `init()`; Interface → Constructor → Struct → Method.
- New unit tests use Ginkgo v2 / Gomega with Counterfeiter mocks (`docs/dod.md`); the `Git` interface gains `Repack(ctx)` and `LastRepack(ctx)` (the `FakeGit` mock is regenerated).
- No new runtime dependency.
- Default behaviour is unchanged: an unset flag and an unset chart value leave every existing deployment byte-identical.

## Failure Modes

| Trigger | Expected behaviour | Detection | Concurrency | Recovery | Reversibility |
|---|---|---|---|---|---|
| `git repack -d` fails (lock, disk full, killed) | logged `git-rest: scheduled repack failed`, loop keeps running, error counter incremented | WARN log; `git_rest_git_operation_errors_total{conflict="",operation="repack"}` | a concurrent commit/fetch holds a pack file | next tick retries after one interval | reversible — loose objects stay loose |
| A repack tick fires while the daily `git gc` runs (68 min, outside the repository mutex) | the repack either waits on git's pack lock or fails; a failure is logged and counted; the next tick retries | WARN log; `git_rest_git_operation_errors_total{conflict="",operation="repack"}` (no alert rule covers this counter — an operator reads `/metrics`) | daily `git gc` | next tick after the gc finishes | reversible — loose objects stay loose |
| Pod restarts mid-repack | the marker was stamped at start; the next pod waits the remainder of the interval when it is still within the interval, and runs at once when the last attempt is older than the interval | startup log `first_run_in` | n/a | retried at the next tick | reversible |
| No loose objects | `git repack -d` exits 0 and writes no pack; the marker still advances | INFO log `scheduled repack finished` | n/a | n/a | n/a |
| Repack runs while a commit lands | the new loose objects are not packed this run and stay loose for the next tick | n/a | concurrent commit | next tick packs them | n/a |
| Marker unreadable | wait one full interval, never an immediate repack | WARN log `last repack time unreadable, waiting one interval` | n/a | next pod or next interval | n/a |
| Marker mtime in the future (clock skew) | wait one full interval, never an immediate repack (same as `gc.go`'s `elapsed < 0` branch) | startup log `first_run_in` | n/a | next interval | n/a |
| Interval set to 0 or negative | loop disabled, no repack | startup log `scheduled repack disabled` | n/a | n/a | n/a |

## Security / Abuse Cases

- The marker path is `.git` + a constant name; no user input reaches it.
- No new HTTP route, no new input parsing.
- `git repack -d` is a local git command run with the same privileges as the existing `git gc`.

## Suggested Decomposition

| # | Prompt focus | Covers DBs | Covers ACs | Depends on |
|---|---|---|---|---|
| 1 | `Repack` + `LastRepack` on the `Git` interface (`pkg/git`), the `git repack -d` command, the marker stamp/read, the `repack` metric series and the `pkg/git` tests | DB3, DB4 | AC3, AC5 | — |
| 2 | The repack runner in `pkg/gc` (same anchoring as the gc runner) with the fake-clock tests | DB1, DB2, DB6 | AC1, AC2, AC7 | 1 |
| 3 | `main.go` flag/env wiring (`--repack-interval` / `REPACK_INTERVAL`, default `0`) and the `createRepacker` run.Func | DB1 | AC1 | 1, 2 |
| 4 | Helm chart: `vaults[].repackInterval` → `REPACK_INTERVAL`; `values.yaml`; chart README | DB5 | AC4 | — |
| 5 | Docs: `docs/deployment.md` § Garbage collection, the `README.md` flag table, `CHANGELOG.md` `## Unreleased` bullet | — | AC6 | 1–4 |

## Alternatives Considered

- **Shorten `--gc-interval`.** A full `git gc` measured 68 min on this repo; a ≤ 50 min cadence would run it back to back and re-create the CPU starvation of 2026-12-08. Rejected.
- **`gc.auto` / `gc.autoPackLimit`.** Re-enables git's own auto-maintenance, the mechanism that was disabled for the same reason. Rejected.
- **A repack CronJob.** Pays the same git cost from a second writer on the PVC, and adds a Kubernetes object that has to be kept in step with the vault's pod. Rejected.
- **`git repack -a -d` on the short interval.** A full repack of the whole object store every interval is the 68-min cost again. Rejected — the daily gc keeps that job.

## Do-Nothing Option

Keeping today's behaviour is not acceptable: the volume falls below the 14 % free bar every day before the daily gc (12.21 % at 2026-12-28 10:26 UTC with 24.3 GiB of loose objects), the `DiskOutOfSpace` alert is firing, and the day-12 SC3 read of the compaction task (2027-01-03) will fail unless the growth is bounded. The change is additive and off by default, so the only cost is the new flag and loop; the bound reaches the openclaw vault through the Rung-2/Rung-3 rollout, which sets `repackInterval: 30m` on that vault in the dev and prod values files — until that step lands the alert keeps firing and the volume keeps dipping below the bar daily.
