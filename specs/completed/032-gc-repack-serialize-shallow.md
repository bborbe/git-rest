---
status: completed
approved: "2026-12-30T14:02:01Z"
generating: "2026-12-30T14:06:05Z"
prompted: "2026-12-30T14:24:26Z"
verifying: "2026-12-30T15:57:11Z"
completed: "2026-12-30T15:57:16Z"
branch: dark-factory/gc-repack-serialize-shallow
task: cc971787-263f-5275-892b-65d06dfca4bd
---

## Summary

- The daily `git gc` (`GarbageCollect`) and the repack loop (`git repack -d` then `git prune --expire=<seconds>.seconds.ago`, `Repack`) run concurrently on the same repository. On a **shallow** repository (`.git/shallow` present) both `git repack -d` and `git prune` rewrite `.git/shallow` (`prune_shallow()`), and a git process that finds `.git/shallow` changed since it read it dies with `fatal: shallow file has changed since we read it`.
- Observed on the dev openclaw vault 2026-12-30: `scheduled gc started` 12:12:50 UTC; the repack loop's `git repack -d` finished 13:10:12.861 UTC and rewrote `.git/shallow`; the gc's `git prune --expire=2.weeks.ago` died 13:45:27 UTC: `scheduled gc failed error="exit status 128\ngit [gc]: fatal: shallow file has changed since we read it"`. The gc's repack phase had already consolidated 77 → 19 packs (size-pack 1,918,562 → 926,875 KiB) before the prune died.
- Fix: `GarbageCollect` and `Repack` are serialized on a dedicated maintenance mutex in the git client (not the operation mutex, so reads and writes continue while either runs), and `GarbageCollect` runs `git gc --no-prune` while the repack loop is enabled — the loop's own 15-minute prune supersedes the gc's 2-week prune, and dropping the gc's ~45-minute prune phase halves the time the repack loop is blocked.

## Problem

The openclaw vault repo is shallow: `.git/shallow` holds one boundary commit (`47f32ee097c46100efbe010c69c96f2def206421`), left by the 2026-12-22 history compaction. On git 2.43 (the worker's git):

- `git repack -d` calls `prune_shallow(PRUNE_QUICK)` (`builtin/repack.c:1517-1518`) and rewrites `.git/shallow` at the end of every run. Measured on the live repo: `.git/shallow` mtime `2026-12-30 13:10:12.861135152` — the instant the 13:10:07 repack loop tick's `git repack -d` returned.
- `git prune` calls `prune_shallow()` at the end (`builtin/prune.c:205-207`); `check_shallow_file_for_update` (`shallow.c:287-289`) compares the current `.git/shallow` against the stat captured when the process first read it (`shallow.c:82`) and dies when it changed.
- A scratch shallow clone on the worker (git 2.43) showed `.git/shallow` mtime changing after each of `git repack -d`, `git prune --expire=15.minutes.ago` and `git gc --no-prune`.

So the daily `git gc` — `git repack -a -d` (~45 min) then `git prune --expire=2.weeks.ago` (~45 min) — dies whenever the repack loop rewrites `.git/shallow` during either phase. With a ~70-minute repack cycle and a ~90-minute gc that is the normal case: the 2026-12-30 gc is the second consecutive daily gc that failed to complete (2026-12-29 was cut short by a pod replacement; 2026-12-30 died on the shallow check).

The task that depends on the daily gc reclaim — `Bound the openclaw Vault Repo's Loose-Object Growth So the nukedev Volume Stays Above the 14 Percent Bar`, SC2 — cannot start its 7-day window until a daily `git gc` completes.

## Goal

With the repack loop enabled (`--repack-interval` > 0), the daily `git gc` completes on a shallow repository while the repack loop keeps running: `GarbageCollect` and `Repack` never overlap, and `GarbageCollect` runs `git gc --no-prune`. With `--repack-interval` = 0 (the default) nothing changes: `git gc` runs with its prune as today.

## Do-Nothing Option

Keeping today's behaviour is not acceptable: the daily gc fails every day the repack loop writes `.git/shallow` during it (2 of the last 2 runs), the daily reclaim never completes, and the openclaw volume task's SC2 window never opens. The only steady-state alternatives are dropping the daily gc (pack consolidation stops; 77 packs / 1.9 GB pack dir before the gc's repack consolidated them to 19 packs / 0.93 GB) or disabling the repack loop (the 2026-12-28 SC1 failure: loose 2.4 GB). The cost of the change is one mutex and one `git gc` flag on two functions that already run outside the operation mutex.

Alternatives considered and rejected: **unshallow the repo** (restores the 44 GB history the 2026-12-22 compaction removed); **serialize on the operation mutex `g.mu`** (reads and writes would stop for the ~45-minute gc); **skip the gc when a repack runs** (with a 70-minute cycle the gc could be skipped indefinitely).

## Constraints

- The operation mutex `g.mu` is not taken by `GarbageCollect` or `Repack` — reads and writes continue while either runs (today's behaviour, must not regress).
- The gc and repack runners (`pkg/gc/gc.go`, `pkg/gc/repack.go`) are unchanged: schedule, markers (`.git/git-rest-gc-last-run`, `.git/git-rest-repack-last-run`), log lines and metrics labels stay as they are.
- `--repack-interval` default `0`, `--gc-interval` default `24h`, `--prune-expire` default `15m` and the `--prune-expire` validation stay as they are.
- With `--repack-interval` = 0, `git gc` runs exactly as today (no `--no-prune`).
- The metric `git_rest_git_operation_duration_seconds{operation="gc"}` keeps its name and labels; the gc error counter keeps counting a failed gc.
- Existing `pkg/git` and `pkg/gc` tests keep passing.

## Non-goals

- Unshallowing the repository or changing `.git/shallow`.
- Changing the repack interval, the prune expiry, the repack marker, or the gc interval/schedule.
- The lock path, pull/push, or any other git operation — those keep running without the maintenance mutex.
- Replacing the daily gc with the repack loop, or removing the gc's pack consolidation.
- Changing the gc's 2-week prune when the repack loop is disabled.

## Assumptions

- Plain `git fetch`/`git pull`/commit/push in a shallow repo do not rewrite `.git/shallow` (the boundary is fixed): the 2026-12-26 daily gc completed in 68 min while git-rest pulled and pushed every 30 s. Only `git repack -d` and `git prune` write it (measured above).
- `git gc --no-prune` skips the `git prune` step and keeps `git repack -a -d`, reflog expiry and pack-refs.
- The repack loop's `git prune --expire=<seconds>.seconds.ago` (default 15m) already removes unreachable loose objects; the gc's 2-week prune is redundant while the loop is enabled, and unreachable objects packed in old packs are dropped by the gc's `git repack -a -d`.
- `GarbageCollect` and `Repack` may wait for each other (the gc waits up to one repack cycle, ~45 min; a repack tick waits up to one gc, ~45 min with `--no-prune`) — both run in their own runner goroutines, so waiting is safe and a cancelled ctx ends the wait.
- The maintenance mutex is separate from the operation mutex `g.mu`, which neither `GarbageCollect` nor `Repack` takes today, so reads and writes continue while either runs.

## Desired Behavior

1. `GarbageCollect` and `Repack` never run concurrently on the same repository: while one holds the maintenance lock the other waits (honouring ctx), and each releases the lock when it returns — `Repack` holds it across both its `git repack -d` and its `git prune`.
2. While the repack loop is enabled (`--repack-interval` > 0), `GarbageCollect` runs `git gc --no-prune`; with `--repack-interval` = 0 it runs `git gc` exactly as today.
3. Neither `GarbageCollect` nor `Repack` takes the operation mutex `g.mu`: reads and writes continue while either runs.
4. A caller whose ctx ends while waiting for the maintenance lock returns the ctx error and does not run its git command.
5. The gc and repack runners (`pkg/gc`) are unchanged: the schedule, the markers and the log lines stay as they are.
6. `docs/deployment.md` § Garbage collection states that `GarbageCollect` and `Repack` are serialized, that `git gc` runs with `--no-prune` while the repack loop is enabled, and why (a shallow repository's `.git/shallow` is rewritten by `git repack`/`git prune`, and a concurrent rewrite makes the gc die with `fatal: shallow file has changed since we read it`).

## Suggested Decomposition

| # | Prompt focus | Covers DBs | Covers ACs | Depends on |
|---|---|---|---|---|
| 1 | git client: dedicated maintenance lock serializing `GarbageCollect` and `Repack` (ctx-aware wait, released on return; `Repack` holds it across repack and prune) | 1, 3, 4 | AC1 | — |
| 2 | `git gc` arguments: `--no-prune` when the repack loop is enabled; wire the repack interval from `main.go` into the git client | 2, 5 | AC2, AC4 | 1 |
| 3 | integration tests: shallow clone, concurrent gc + repack, 20-day-old unreachable object, argument rendering | 1, 2, 3, 4 | AC1, AC2, AC3 | 1, 2 |
| 4 | docs: `docs/deployment.md` § Garbage collection | 6 | AC5 | 2 |
| 5 | deploy verification (Rung 2): released tag on nuke dev, next daily gc completes | — | Post-Deploy (Rung-2) | 1–4 |

## Failure Modes

| Trigger | Expected behavior | Recovery | Detection | Reversibility | Concurrency |
|---|---|---|---|---|---|
| Daily gc starts while a repack tick is running | gc waits for the repack to finish, then runs `git gc --no-prune` | None needed | `scheduled gc started` then `scheduled gc finished` in the log | Reversible — lock only | Serialized on the maintenance lock |
| Repack tick fires while the gc is running | The tick waits for the gc to finish, then runs `git repack -d` + `git prune` | None needed | repack log lines follow the gc's | Reversible | Serialized |
| gc dies mid-run (pod restart, OOM) | The lock is released when the process exits; the next repack tick runs | None needed — the runner restarts on the next tick | pod restart, `scheduled gc failed` absent | Reversible | Lock is in-process only |
| ctx cancelled while waiting for the lock | The waiter returns `ctx.Err()` without running its command; the runner logs the failure and keeps looping | None needed | `scheduled gc failed` / `scheduled repack failed` with `context canceled` | Reversible | — |
| `--repack-interval` changed at restart (0 → >0 or back) | The next gc uses the new flag value (`--no-prune` only when > 0) | None needed | `git gc` arguments in the gc log | Reversible | — |
| Shallow file rewritten by something other than the repack loop during the gc | Not expected (pull/fetch/commit/push do not write `.git/shallow`); if it happens the gc fails with the same fatal and is retried the next day | Re-run the gc | `scheduled gc failed` with `shallow file has changed` | Reversible | — |

## Acceptance Criteria

- [ ] **AC1 — `GarbageCollect` and `Repack` never overlap.** Evidence: `go test ./pkg/git -ginkgo.focus 'GarbageCollect'` exits 0; the test wraps the client in a `git.Git` wrapper that records the start and end timestamp of each `GarbageCollect` and `Repack` call (the wrapper is the instrumentation the test uses), starts one of each concurrently on a scratch repository, and its failure message prints both intervals when they overlap or either call returns non-nil; a second test cancels the ctx of a caller waiting on the lock and asserts it returns `ctx.Err()` and its git command did not run.
- [ ] **AC2 — `git gc --no-prune` while the repack loop is enabled; plain `git gc` when it is not.** Evidence: on a scratch repo with a reachable loose commit and an unreachable loose object dated 20 days ago, with the repack loop enabled (`--repack-interval=30m`): after `GarbageCollect` the unreachable object still exists (`git cat-file -e <sha>` exits 0) and the reachable object is in a pack (`git count-objects -v` `in-pack` ≥ 1); the same repo with `--repack-interval=0`: after `GarbageCollect` the 20-day-old unreachable object is gone (`git cat-file -e <sha>` exits non-zero); `go test ./pkg/git -ginkgo.focus 'GarbageCollect'` exits 0 and prints the rendered `git gc` arguments (`gc --no-prune` with the loop enabled, `gc` without).
- [ ] **AC3 — the shallow race is fixed.** Evidence: `go test ./pkg/git -ginkgo.focus 'shallow'` exits 0; the test builds a shallow clone (`git clone --depth 1`), adds an unreachable loose object dated 20 days ago, runs `GarbageCollect` while `Repack` is called repeatedly for the duration of the gc, records each call's start/end through the wrapper of AC1, and fails with the offending text when either call returns an error (e.g. `fatal: shallow file has changed since we read it`) or a `Repack` call starts or ends between `GarbageCollect`'s start and return; after the test `git count-objects -v` exits 0.
- [ ] **AC4 — wiring and defaults.** Evidence: `--help` still shows `--repack-interval` default `0` and `--gc-interval` default `24h`; `go test ./pkg/git -ginkgo.focus 'GarbageCollect'` exits 0 and its rendered-argument assertion prints `--no-prune` for a client built with the repack interval 30m and no `--no-prune` for 0; `git diff origin/master -- pkg/gc/gc.go pkg/gc/repack.go` is empty.
- [ ] **AC5 — docs.** Evidence: `grep -n 'no-prune' docs/deployment.md` returns ≥ 1 line under `### Garbage collection`; `grep -n 'shallow file has changed' docs/deployment.md` returns ≥ 1 line; `grep -n 'serializ' docs/deployment.md` returns ≥ 1 line in that section.
- [ ] **Post-Deploy (Rung-2):** on nuke dev the openclaw vault runs the released tag and the next daily `git gc` completes with the repack loop running — evidence: `deploy_check` output equals `deploy_target`; `kubectlnukedev -n dev logs vault-obsidian-openclaw-0 --since=26h | grep -c 'scheduled gc finished'` ≥ 1 and no `scheduled gc failed` after it; `git_rest_git_operation_duration_seconds_count{app="vault-obsidian-openclaw",operation="gc"}` ≥ 1.
  - `deploy_check:` `spec=$(kubectlnukedev -n dev get statefulset/vault-obsidian-openclaw -o jsonpath='{.spec.template.spec.containers[0].image}'); pod=$(kubectlnukedev -n dev get pod vault-obsidian-openclaw-0 -o jsonpath='{.spec.containers[0].image}'); ready=$(kubectlnukedev -n dev get pod vault-obsidian-openclaw-0 -o jsonpath='{.status.conditions[?(@.type=="Ready")].status}'); [ "$spec" = "$pod" ] || { echo "spec $spec != pod $pod"; exit 1; }; [ "$ready" = "True" ] || { echo "pod not Ready"; exit 1; }; echo "${spec##*:}"`
  - `deploy_target:` `$(git -C ~/code/git-rest fetch -q --tags origin && git -C ~/code/git-rest describe --tags --abbrev=0 origin/master)`

## Verification

### Container-executable (runs inside the YOLO container at prompt time)

- `make precommit`
- `go test ./pkg/git -ginkgo.focus 'GarbageCollect|Repack'`
- `go test ./pkg/gc -ginkgo.focus 'gc|Repack'`

### Operator-executable (host, after merge — rung 1 per `docs/verifying-specs.md`)

- On a scratch shallow clone, run the built binary with `--repack-interval=1s`: `git gc` completes and the log shows no `scheduled gc failed`.

### Rung 2 (dev, after merge — required because the live-volume bound is the spec's acceptance criterion, per `docs/verifying-specs.md`)

- Publish the image: release through the repo's flow and run `VERSION=<released tag> make buca` (or `make build BUILD_TARGET=sun REF=<tag> VERSION=<tag>`).
- Bump `VERSION` in `~/code/nuke/git-rest/Makefile` (the chart is unchanged: the fix applies with the existing `repackInterval: 30m`), fast-forward `~/code/nuke-dev`, run `BRANCH=dev make mirror`, then `cd ~/code/nuke-dev/git-rest && BRANCH=dev make apply`, then `kubectlnukedev -n dev rollout restart statefulset/vault-obsidian-openclaw` and `kubectlnukedev -n dev rollout status statefulset/vault-obsidian-openclaw --timeout=120s`.
- Wait for the next daily gc (within 26 h): `kubectlnukedev -n dev logs vault-obsidian-openclaw-0 --since=26h | grep 'scheduled gc finished'` returns ≥ 1 line and no `scheduled gc failed` follows it; the `operation="gc"` counter is ≥ 1.

### Rung 3 (prod, after merge — operator only)

- The same apply with `BRANCH=master` for the prod stage, per `docs/verifying-specs.md` § Rung 3.
