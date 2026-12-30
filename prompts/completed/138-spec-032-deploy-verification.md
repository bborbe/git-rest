---
status: completed
spec: [032-gc-repack-serialize-shallow]
summary: Added the rung-2 deploy verification recipe for the shallow-vault daily gc on the openclaw vault to docs/verifying-specs.md with deploy steps, fail-loud deploy gate, evidence assertions, rung-3 note, and no-fabricated-evidence statement.
execution_id: cc971787-263f-5275-892b-65d06dfca4bd-exec-138-spec-032-deploy-verification
dark-factory-version: dev
created: "2026-12-30T14:40:00Z"
queued: "2026-12-30T14:50:02Z"
started: "2026-12-30T15:40:26Z"
completed: "2026-12-30T15:57:11Z"
branch: dark-factory/gc-repack-serialize-shallow
task: cc971787-263f-5275-892b-65d06dfca4bd
---

# Record the rung-2 deploy verification recipe for the shallow-vault daily gc

<summary>
- The verification guide gains a replayable rung-2 recipe for the openclaw vault's daily garbage collection on a shallow repository.
- The recipe carries a fail-loud deploy gate that compares the pod's image tag with the newest release tag and aborts on a mismatch.
- It lists the deploy steps (publish the image, bump the version pin, mirror, apply to dev, restart the StatefulSet).
- It lists the evidence assertions: a completed daily gc in the pod log, no failed gc after it, the gc running with `--no-prune`, and the gc operation counter at least one.
- It states the 26-hour wait for the next daily gc and the rung-3 prod promotion as a separate step.
- It states that a run against a pod whose deploy gate fails is not evidence and that no evidence may be fabricated.
- No Go code, test, chart or deployment manifest changes in this prompt.
</summary>

<objective>
Record the rung-2 (dev) deploy verification of spec `032-gc-repack-serialize-shallow` (Post-Deploy Rung-2 in the spec's Acceptance Criteria; Verification § Rung 2) as a replayable recipe in `docs/verifying-specs.md`: the openclaw vault on nuke dev runs the released tag and its next daily `git gc` completes while the repack loop keeps running.
</objective>

<context>
Read `docs/dod.md` for the project Definition of Done, then read these before changing anything.

- `specs/in-progress/032-gc-repack-serialize-shallow.md` — Summary, Problem, Goal, Desired Behavior 1–6, Acceptance Criteria (`Post-Deploy (Rung-2)` with `deploy_check:` / `deploy_target:`), Verification (§ Rung 2 and § Rung 3).
- `docs/verifying-specs.md` — the whole file. The new subsection goes inside `## Rung 2: dev cluster e2e`, immediately after the existing `### Rung 2 recipe: the GKE agent vault (`vault-obsidian-agent`)` subsection (which ends with the sentence `Rung 3 (prod promotion and verifying the prod symptom) is a separate task for this spec and is deliberately not covered here.`) and before the `## Rung 3: prod cluster e2e` heading. Note the existing deploy-gate and `wget`/busybox conventions there.
- `docs/deployment.md` § Garbage collection — the documented behaviour the recipe exercises (prompt 4 added it; do not edit it here).
- `pkg/git/git.go` — `GarbageCollect` (maintenance lock, `gcArgs()` returning `gc --no-prune` while the repack loop is enabled, the `git-rest: git gc starting` log line) and `Repack` (maintenance lock held across `git repack -d` and `git prune`).
- `main.go` — `RepackInterval` (`--repack-interval` / `REPACK_INTERVAL`, default `0`) and `GCInterval` (`--gc-interval` / `GC_INTERVAL`, default `24h`), `createGarbageCollector` and `createRepacker`.

Coding guides (in-container paths):

- `/home/node/.claude/plugins/marketplaces/coding/docs/documentation-guide.md`
- `/home/node/.claude/plugins/marketplaces/coding/docs/go-precommit.md`
</context>

<requirements>

## 1. Add the rung-2 recipe to `docs/verifying-specs.md`

In `docs/verifying-specs.md`, inside `## Rung 2: dev cluster e2e`, immediately after the `### Rung 2 recipe: the GKE agent vault (`vault-obsidian-agent`)` subsection and before the `## Rung 3: prod cluster e2e` heading, add a new subsection titled exactly:

```
### Rung 2 recipe: daily gc on a shallow vault with the repack loop enabled (openclaw)
```

It must contain, in this order:

1. **Scope paragraph.** State that this is the rung-2 verification of spec 032: the `vault-obsidian-openclaw` vault on nuke dev is a shallow repository (`.git/shallow` present since the 2026-12-22 history compaction) running with the repack loop enabled (`repackInterval: 30m` in the chart values; the chart is unchanged), and the recipe proves the next daily `git gc` completes instead of dying with `fatal: shallow file has changed since we read it`. State that the fix serializes `GarbageCollect` and `Repack` on a maintenance mutex and runs `git gc --no-prune` while the repack loop is enabled.

2. **Deploy steps** in a fenced `bash` block, from the spec's Verification § Rung 2:
   - publish the image through the repo's release flow and run `VERSION=<released tag> make buca` (or `make build BUILD_TARGET=sun REF=<tag> VERSION=<tag>`);
   - bump `VERSION` in `~/code/nuke/git-rest/Makefile` to the released tag (the chart is unchanged — the existing `repackInterval: 30m` applies);
   - fast-forward `~/code/nuke-dev`, run `BRANCH=dev make mirror`, then `cd ~/code/nuke-dev/git-rest && BRANCH=dev make apply`, then `kubectlnukedev -n dev rollout restart statefulset/vault-obsidian-openclaw` and `kubectlnukedev -n dev rollout status statefulset/vault-obsidian-openclaw --timeout=120s`.

3. **Fail-loud deploy gate** in a fenced `bash` block, copied from the spec's `Post-Deploy (Rung-2)` AC:

   ```bash
   # deploy_check: the image the pod is running must equal the StatefulSet's
   # image and the pod must be Ready; a mismatch aborts.
   spec=$(kubectlnukedev -n dev get statefulset/vault-obsidian-openclaw -o jsonpath='{.spec.template.spec.containers[0].image}')
   pod=$(kubectlnukedev -n dev get pod vault-obsidian-openclaw-0 -o jsonpath='{.spec.containers[0].image}')
   ready=$(kubectlnukedev -n dev get pod vault-obsidian-openclaw-0 -o jsonpath='{.status.conditions[?(@.type=="Ready")].status}')
   [ "$spec" = "$pod" ] || { echo "spec $spec != pod $pod"; exit 1; }
   [ "$ready" = "True" ] || { echo "pod not Ready"; exit 1; }
   echo "${spec##*:}"

   # deploy_target: the newest release tag on origin/master
   $(git -C ~/code/git-rest fetch -q --tags origin && git -C ~/code/git-rest describe --tags --abbrev=0 origin/master)
   ```

   State that `deploy_check` output must equal `deploy_target`; a mismatch means the pod is not running the released tag and the run is not evidence.

4. **Evidence assertions**, as a bullet list with the exact commands, after waiting for the next daily gc (within 26 h — the gc interval is `24h`):
   - Completed gc: `kubectlnukedev -n dev logs vault-obsidian-openclaw-0 --since=26h | grep -c 'scheduled gc finished'` returns `>= 1`.
   - No failed gc after it:

     ```bash
     LOGS=$(kubectlnukedev -n dev logs vault-obsidian-openclaw-0 --since=26h)
     LAST_FINISHED=$(echo "$LOGS" | grep -n 'scheduled gc finished' | tail -1 | cut -d: -f1)
     echo "$LOGS" | grep -n 'scheduled gc failed' | cut -d: -f1 | awk -v last="$LAST_FINISHED" '$1 > last {bad=1} END {exit bad}'
     ```

     State that the command exits 0 when no `scheduled gc failed` line follows the last `scheduled gc finished` line, and that a `scheduled gc failed` containing `shallow file has changed` is the regression this recipe exists to catch.
   - The gc ran with `--no-prune`: `kubectlnukedev -n dev logs vault-obsidian-openclaw-0 --since=26h | grep 'git-rest: git gc starting' | tail -1` shows `args="gc --no-prune"`.
   - The gc counter: `git_rest_git_operation_duration_seconds_count{app="vault-obsidian-openclaw",operation="gc"}` is `>= 1`. State that the `app` label is attached by the Prometheus scrape configuration, not by git-rest, so the labelled series is read from Prometheus; on the pod itself read `kubectlnukedev -n dev exec vault-obsidian-openclaw-0 -- wget -qO- http://localhost:9090/metrics | grep 'git_rest_git_operation_duration_seconds_count.*operation="gc"'` (busybox `wget` is the HTTP client in the pod; there is no `curl`).

5. **Rung 3.** State that rung 3 repeats the same apply with `BRANCH=master` for the prod stage, per `docs/verifying-specs.md` § Rung 3.

6. **No fabricated evidence.** State that a run against a pod whose deploy gate fails is not evidence, and that the recipe must be re-run after the correct release is deployed. State that this recipe is operator-side: it is run on the host with `kubectlnukedev` and cluster credentials, not inside the dark-factory container.

Use fenced `bash` blocks for every command list. Use the `${VAR}` brace form in any shell snippet that appends `:path` or `:refs/...` to a variable — in zsh, `"$VAR:suffix"` is mangled by the `:t` / `:r` modifiers.

Do NOT remove, reword, reorder or condense any existing content in `docs/verifying-specs.md`, including the GKE agent-vault recipe and the rung-3 section.

## 2. Out of scope

2.1 Do NOT edit any Go file, test, `docs/deployment.md`, `docs/api.md`, `README.md`, `CHANGELOG.md`, `helm/`, `specs/` or `main.go`.

2.2 Do NOT attempt to run any `kubectl*`, `docker`, `make buca`, `make mirror`, `dark-factory` or cluster command — the container has no cluster access; the deliverable is the documented, replayable recipe. Do not fabricate probe results.

## 3. Self-check before finishing

Run every command in `<verification>` from the repo root and confirm each result. Then walk each requirement above against the change: the recipe carries the scope paragraph, the deploy steps, the fail-loud deploy gate (`deploy_check` / `deploy_target`), all four evidence assertions, the rung-3 note and the no-fabricated-evidence statement. Confirm the existing GKE agent-vault recipe and the rung-3 section are byte-identical to before.
</requirements>

<constraints>
- Docs-only change: only `docs/verifying-specs.md` changes in this prompt.
- Copied from the spec: Post-Deploy (Rung-2) evidence is `deploy_check` output equals `deploy_target`; `kubectlnukedev -n dev logs vault-obsidian-openclaw-0 --since=26h | grep -c 'scheduled gc finished'` >= 1 and no `scheduled gc failed` after it; `git_rest_git_operation_duration_seconds_count{app="vault-obsidian-openclaw",operation="gc"}` >= 1.
- Copied from the spec: Rung 3 is the same apply with `BRANCH=master` for the prod stage, per `docs/verifying-specs.md` § Rung 3.
- Copied from the spec: the chart is unchanged (the fix applies with the existing `repackInterval: 30m`); do NOT document a chart or flag change.
- Copied from the spec: the gc and repack runners (`pkg/gc`) are unchanged: the schedule, the markers and the log lines stay as they are.
- Do NOT remove, reword, reorder or condense any existing content in `docs/verifying-specs.md`; the new subsection is ADDED alongside the existing recipes.
- Do NOT embed any `kubectl*`, `docker`, `make buca`, `make mirror`, `dark-factory` or `git push` command in this prompt's own `<verification>` block — those belong in the documentation prose only, where an operator reads them. This prompt's `<verification>` uses filesystem checks only.
- Do NOT attempt to run any cluster command or fabricate evidence; the container has no cluster access.
- Do NOT commit — dark-factory handles git.
- There is no repo-root `CLAUDE.md` in this worktree (`.gitignore` lists `/CLAUDE.md`); the project conventions are restated in these constraints.
</constraints>

<verification>
Run from the repository root inside the container:

```
awk '/^### Rung 2 recipe: daily gc on a shallow vault with the repack loop enabled \(openclaw\)$/{f=1} /^## Rung 3: prod cluster e2e$/{f=0} f' docs/verifying-specs.md > /tmp/rung2-recipe.txt
grep -q 'deploy_check' /tmp/rung2-recipe.txt
grep -q 'deploy_target' /tmp/rung2-recipe.txt
grep -q 'scheduled gc finished' /tmp/rung2-recipe.txt
grep -q 'scheduled gc failed' /tmp/rung2-recipe.txt
grep -q 'no-prune' /tmp/rung2-recipe.txt
grep -q 'git_rest_git_operation_duration_seconds_count' /tmp/rung2-recipe.txt
grep -q 'BRANCH=master' /tmp/rung2-recipe.txt
```

Each `grep` must exit 0 and `/tmp/rung2-recipe.txt` must be non-empty.

Confirm the existing recipes and rung-3 section still exist:

```
grep -q '^### Rung 2 recipe: the GKE agent vault (`vault-obsidian-agent`)$' docs/verifying-specs.md
grep -q '^## Rung 3: prod cluster e2e$' docs/verifying-specs.md
```

Confirm no other file changed (prompt 4 is already committed at HEAD):

```
git diff --exit-code HEAD -- pkg/ main.go helm/ README.md docs/api.md docs/deployment.md CHANGELOG.md
```

That command must print nothing.
</verification>
