---
status: completed
summary: Split the memory breach decision into a pure exceedsThreshold function that checks the Go heap against MEM_REPORT_THRESHOLD_MIB and non-reclaimable anon memory against 80% of memory.max, so page cache no longer triggers the warning
execution_id: git-rest-page-cache-threshold-exec-112-memprof-page-cache-threshold
dark-factory-version: v0.201.3
created: "2026-12-12T16:45:39Z"
queued: "2026-12-12T16:45:39Z"
started: "2026-12-12T19:40:40Z"
completed: "2026-12-12T19:46:11Z"
cancelled: "2026-12-12T18:43:19Z"
---

# Stop the memory reporter warning on reclaimable page cache

<summary>
- The memory reporter stops treating a healthy container as a memory problem.
- Page cache no longer triggers the warning, because the kernel reclaims it under pressure.
- A real Go heap runaway still warns, exactly as before.
- A real non-reclaimable cgroup breach — the process plus any git child process — still warns.
- A cgroup whose non-reclaimable memory grows toward a large limit still warns, because that is what precedes an OOM.
- A container with no memory limit never warns just because no limit is set.
- A small cgroup filled with page cache stays silent, which it does not today.
- Every field the warning already logs is still logged, and its message text is unchanged, so existing log searches keep working.
</summary>

<objective>
Make `memory threshold exceeded` mean something again. The reporter compares the container's cgroup usage — which includes reclaimable page cache — against a fixed 256 MiB, so on a vault repo (hundreds of megabytes of page cache from reading git objects) it fires on every 30-second tick on a completely healthy pod, about 120 lines per hour per pod. A permanently-red warning is worse than no warning: a genuine memory regression becomes indistinguishable from steady-state noise. The limit itself is already adequate (1536 MiB, raised in `bborbe/nuke` and verified against live state) — this prompt fixes the measurement, not the limit. One deliberate behaviour change on a small-limit deployment: with a `100Mi` limit the old fixed threshold could never fire, while the new anon leg fires at 80 MiB of non-reclaimable memory. That is the pre-OOM signal the reporter exists for, not page-cache noise — say so where the prompt asks you to document the flag.
</objective>

<context>
Read `docs/dod.md` for the project's Definition of Done, then these before changing anything.

- `pkg/memprof/reporter.go` — the whole file. `report` holds the guard to replace; `readCgroupMemory` and `readUintFromFile` hold the cgroup reading, whose `maxBytes == 0` behaviour for cgroup v2's literal `max` is load-bearing. The `New` doc comment (above `New`) already states the design intent: the heap and the cgroup "fail independently", and the cgroup figure "includes page cache, so a container can sit at its limit with a tiny heap". That intent is right; only the comparison against a single fixed byte budget is wrong.
- `pkg/memprof/export_test.go` — the existing test seam: a `var (...)` block exporting package internals plus `*ForTest` wrappers. Follow that shape.
- `pkg/memprof/reporter_test.go` — the existing suite style (Ginkgo/Gomega, `Describe`/`DescribeTable`). Follow it.
- `main.go` — `MemReportThreshold` flag definition and the block that constructs the reporter from it.
- `docs/deployment.md` — its resource section records a `100Mi` baseline; the chart default is `256Mi` in `helm/values.yaml`. Both are smaller than the fixed threshold, so they are the cases a naive fix breaks; the test table below pins them.

Coding guides (in-container paths):

- `/home/node/.claude/plugins/marketplaces/coding/docs/changelog-guide.md` — `## Unreleased` heading and `fix:` prefix rules.
</context>

<constraints>
- Do not change the `New(interval time.Duration, thresholdBytes uint64, topN int)` signature. `main.go` and the tests call it, and a signature change is not part of this fix.
- Do not remove or rename any field already emitted on the `git-rest: memory threshold exceeded` line. Operators and saved log queries depend on those names — `cgroup_current_bytes`, `cgroup_file_bytes` and `cgroup_inactive_file_bytes` in particular are how the page-cache split is read afterwards.
- Do not change `readCgroupMemory`, `readUintFromFile` or `parseUint`. In particular keep `maxBytes == 0` for cgroup v2's `max`: `cgroup_max_bytes` is logged from it and the new limit leg is guarded on it.
- The cgroup legs must never compare `memory.current` against a budget. `memory.current` includes reclaimable page cache; using it as the trigger at any budget re-creates the defect this prompt exists to remove, and it regresses the `100Mi` / `256Mi` configurations in `docs/deployment.md` and the chart default from silent to noisy.
- Do not change the warning's message text or the `topSites` / `topProcesses` reporting that follows it.
- Do not touch `bborbe/nuke` or any cluster state; this repo only.
- Do not commit or push; the daemon owns the commit.
</constraints>

<requirements>

## 1. Split the breach decision out of `report` (`pkg/memprof/reporter.go`)

1.1 Add a package-level constant next to the `reporter` struct:

```go
// cgroupBreachPercent is the fraction of memory.max at which the cgroup leg
// fires. Non-reclaimable memory approaching the limit is what precedes an OOM;
// page cache is reclaimed instead, so it is not measured against this budget.
const cgroupBreachPercent = 80
```

1.2 Add a package-level function that decides whether to report. It must be a pure function of its arguments — no reads, no receiver — so the test seam can drive it:

```go
// exceedsThreshold reports whether memory has reached a level worth logging.
// Two conditions are checked, each against its own budget:
//   - heapInuse >= thresholdBytes: a runaway Go allocation.
//   - max > 0 && anon*100 >= max*cgroupBreachPercent: non-reclaimable memory is
//     close to memory.max, the condition that precedes an OOM. The anon figure
//     covers any git child process (repack, gc) as well as the process's own heap.
//
// memory.current is deliberately not compared against any budget: it includes
// reclaimable page cache, so on a repo-sized working set it sits above any fixed
// byte budget even when the process is healthy, and on a small cgroup it fills
// the limit without the process being at risk.
func exceedsThreshold(heapInuse, anon, max, thresholdBytes uint64) bool
```

1.3 In `report`, replace the guard

```go
if max(ms.HeapInuse, cg.currentBytes) < r.thresholdBytes {
	return
}
```

with

```go
if !exceedsThreshold(ms.HeapInuse, cg.anonBytes, cg.maxBytes, r.thresholdBytes) {
	return
}
```

1.4 Update the `New` doc comment so it describes the conditions above instead of "the Go heap in use or the container's cgroup usage reaches thresholdBytes". Keep the reasoning for checking more than one signal — it is still true — but drop the literal word "Both", which would no longer match the code.

1.5 Leave the `slog.WarnContext` call and both follow-on loops (`topSites`, `topProcesses`) exactly as they are.

## 2. Test seam (`pkg/memprof/export_test.go`)

2.1 Add `ExceedsThreshold = exceedsThreshold` to the existing `var (...)` block, with a short comment in the same voice as its neighbours.

## 3. Tests (`pkg/memprof/reporter_test.go`)

3.1 Add a `DescribeTable` over `ExceedsThreshold` covering at least these cases. Express sizes as `uint64(n) * 1024 * 1024` so the arithmetic is readable.

| Case | heapInuse | anon | max | threshold | want |
|---|---|---|---|---|---|
| page cache heavy, healthy | 6 MiB | 25 MiB | 1536 MiB | 256 MiB | `false` |
| Go heap breach | 300 MiB | 25 MiB | 1536 MiB | 256 MiB | `true` |
| non-reclaimable memory approaching memory.max | 6 MiB | 1300 MiB | 1536 MiB | 256 MiB | `true` |
| child process breach on a small cgroup | 6 MiB | 90 MiB | 100 MiB | 256 MiB | `true` |
| page cache fills a small limit (docs baseline 100Mi) | 6 MiB | 25 MiB | 100 MiB | 256 MiB | `false` |
| page cache fills the chart default (256Mi) | 6 MiB | 25 MiB | 256 MiB | 256 MiB | `false` |
| no limit set | 6 MiB | 25 MiB | 0 | 256 MiB | `false` |
| heap breach, no limit set | 300 MiB | 25 MiB | 0 | 256 MiB | `true` |
| anon at 79 % of max | 6 MiB | 790 MiB | 1000 MiB | 256 MiB | `false` |
| anon at 80 % of max | 6 MiB | 800 MiB | 1000 MiB | 256 MiB | `true` |

Rows one, five and six are the regression this prompt exists for: a cgroup dominated by page cache must stay silent at a large limit and at both small configurations. Row seven guards the `maxBytes == 0` case — a zero must not read as "100 % full".

3.2 Every existing test in the package must still pass unchanged.

## 4. Flag help (`main.go`)

4.1 Update the `MemReportThreshold` usage string so it says what the value now means: the Go heap budget in MiB, with the cgroup limit leg measured as a percentage of `memory.max` instead. Do not change the field name, the env var, the arg name or the default.

4.2 In `docs/deployment.md` § Resources, after the `100Mi` block, add one sentence: the memory reporter logs a breakdown when the Go heap exceeds `MEM_REPORT_THRESHOLD_MIB` or non-reclaimable cgroup memory (`anon`) reaches 80 % of `memory.max`, so a small-limit deployment warns as the process approaches its limit, not when page cache fills it. Do not restructure that section.

## 5. Changelog (`CHANGELOG.md`)

5.1 Insert a `## Unreleased` section above `## v0.48.2` (the current top released section), after the SemVer preamble, unless one already exists. Add exactly one bullet:

```
- fix: stop the memory reporter warning on reclaimable page cache
```

Do not add any other bullet and do not touch a released section.
</requirements>

<verification>
Run from the repo root inside the container. All must exit 0.

- `ROOTDIR=/workspace make test` — the Go suite passes, including the new table. `ROOTDIR` is passed explicitly because this prompt runs in a worktree with `hideGit=true`, which masks `.git` and leaves the Makefile's `ROOTDIR ?= $(shell git rev-parse --show-toplevel)` empty.
- `ROOTDIR=/workspace make precommit` — format, generate, lint and test all clean.
- `! grep -qF 'max(ms.HeapInuse, cg.currentBytes) < r.thresholdBytes' pkg/memprof/reporter.go` — the old guard is gone, not merely supplemented. A change that adds the new call while leaving the old guard in place passes every other assertion and still warns on page cache.
- `grep -cF 'exceedsThreshold(ms.HeapInuse, cg.anonBytes, cg.maxBytes, r.thresholdBytes)' pkg/memprof/reporter.go` — prints `1`. All four parameters are `uint64`, so a transposed call compiles and passes the table; this assertion is what pins the wiring.
- `grep -cF 'cgroupBreachPercent' pkg/memprof/reporter.go` — prints at least `2` (declaration + use).
- `grep -cF 'ExceedsThreshold = exceedsThreshold' pkg/memprof/export_test.go` — prints `1`.
- `grep -cF 'MEM_REPORT_THRESHOLD_MIB' docs/deployment.md` — prints at least `1`; requirement 4.2 documented the flag.
- `grep -cF 'git-rest: memory threshold exceeded' pkg/memprof/reporter.go` — prints `1`; the message text was not reworded.
- `grep -cF 'page cache heavy, healthy' pkg/memprof/reporter_test.go` — prints `1`. Asserting the case name, not the phrase "page cache", so a comment cannot satisfy it.
- `grep -cF 'cgroup_anon_bytes' pkg/memprof/reporter.go` — prints `1`; the logged field was not removed.
- `grep -c '^## Unreleased$' CHANGELOG.md` — prints `1`.

Before you finish, re-run the commands above and confirm each one passes, then walk requirement 3.1's table case by case against the implementation.
</verification>
