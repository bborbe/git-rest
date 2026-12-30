# Verifying Specs in git-rest

Project-specific extension of the generic `dark-factory:verify-spec` workflow. When a spec moves to `verifying` (all prompts completed, autoRelease tagged), walk it through three rungs before `dark-factory spec complete`.

The principle from `~/.claude/plugins/marketplaces/dark-factory/docs/spec-verification.md` applies: **tests passing ≠ feature works**. Find live evidence at every rung.

## The three rungs

| Rung | Where | What it catches | When sufficient |
|---|---|---|---|
| 1. Local binary against temp repo | host, fresh `go build`, ephemeral repo + bound port | HTTP semantics, file-on-disk + git-commit side effects, command/arg validation, idempotent retries | Pure-server specs (no k8s manifest change, no operator-visible behavior shift in prod) |
| 2. Dev cluster e2e | dev k8s, deployed image consumed by `vault-obsidian-{openclaw,personal,trading}` | Real PVC, real SSH key/git remote, agent-task-controller round-trip, cross-pod retry semantics | Anything that depends on the StatefulSet template, cron pull cadence, or in-cluster networking |
| 3. Prod cluster e2e | prod k8s | Real-traffic behavior at production scale (vault commits across workdays) | Specs that change throughput-sensitive paths or operator-visible behavior |

Rule of thumb: **always rung 1**. Rung 2 if anything in the Dockerfile or the StatefulSet env contract changed. Rung 3 promotes immediately after rung 2 passes — no mandatory soak. git-rest is small, the change set per spec is well-bounded, and rollback is fast (revert the `VERSION` pin in `$HOME/code/nuke/git-rest/Makefile` + re-apply). If dev passes, prod follows.

## Rung 1: local binary against a temp repo

git-rest is a single binary serving an HTTP API against a single git repo on disk. Build a fresh binary, point it at a throwaway repo, and exercise the API directly with `curl`.

```bash
# 1. Build fresh from current source
cd $HOME/code/git-rest
go build -o /tmp/git-rest-verify .

# 2. Init temp repo
REPO=/tmp/git-rest-verify-repo && rm -rf "$REPO" && mkdir -p "$REPO"
cd "$REPO" && git init -q -b main
git config user.email verify@local && git config user.name verify
git commit -q --allow-empty -m init

# 3. Start server in background on a non-default port
/tmp/git-rest-verify -listen=:18444 -repo="$REPO" -pull-interval=24h -v=1 &
sleep 1

# 4. Drive the API with curl, asserting HTTP status + git side-effects
curl -s -w 'HTTP %{http_code}\n' -o /dev/null \
  -X POST -d 'hello' http://localhost:18444/api/v1/files/test.md
git -C "$REPO" log --oneline

# 5. Cleanup
pkill -f /tmp/git-rest-verify
rm -rf "$REPO" /tmp/git-rest-verify
```

What to assert per spec category:

| Spec touches | Assert |
|---|---|
| HTTP status semantics (e.g. spec-007 idempotent writes) | `HTTP 200`/`HTTP 404`/`HTTP 500` matches the spec's table; replay the spec's exact `## Reproduction` curl |
| File-on-disk side effects | File present/absent + content via `cat $REPO/path` |
| Git commit semantics | `git -C $REPO log --oneline` shows expected commits AND no spurious ones |
| Path validation | Test invalid paths (`../`, `/..`, absolute) return 400 |
| New CLI arg / env var | Pass via `-flag` and `ENV_VAR=...`; verify behavior changes; verify default unchanged |
| `git pull` cadence (e.g. spec-006 readiness) | Use a remote-clone fixture; observe pull cycles; cycle adjustments via `-pull-interval` |

### Rung 1 recipe: dirty working tree + moved remote

The shape: the served repo's working tree holds uncommitted changes to tracked files while the remote has moved. `git merge --ff-only` refuses rather than clobbering the working tree, so the pull aborts with `fast-forward merge failed`. This is **recoverable state, not a terminal one** — a healthy puller must report ready and heal the tree on its own.

> **The ordering below is a hard requirement, not an incidental detail.** The binary must boot against a **clean, level clone**; the remote is advanced and the tree dirtied only afterwards. Booting with the dirty state already present produces a false negative: the boot path's `recoverUntracked` runs `git add -A && git commit` on any `??` line (which stages tracked edits too), and `syncOnStartup` performs a raw `git pull` before the HTTP server serves. Either one clears the condition before the puller's first cycle, so the pull takes the committed-divergence route instead and the dirty-tree fast-forward failure never happens.

```bash
set -e
BASE=/tmp/git-rest-repro && rm -rf "$BASE" && mkdir -p "$BASE" && cd "$BASE"

# 1. Bare origin. tasks/doomed.md and .gitignore are tracked HERE, at the
#    merge-base: the staged deletion in step 5 then needs no commit of its own
#    (a commit would move HEAD off the merge-base and route the pull into the
#    diverged, out-of-scope path), and .gitignore survives the post-rescue
#    `git clean -fd` that would otherwise delete it and un-ignore secrets.env.
#    The branch is named explicitly so the recipe replays on a machine whose
#    push guardrail gates `master`.
git init -q --bare -b test/repro origin.git
git clone -q origin.git seed && cd seed
git config user.email repro@local && git config user.name repro
mkdir -p tasks && printf 'line one\n' > tasks/x.md && printf 'gone\n' > tasks/doomed.md
printf 'secrets.env\n' > .gitignore
git add -A && git commit -q -m init
BRANCH=$(git rev-parse --abbrev-ref HEAD) && git push -q origin "$BRANCH"
cd "$BASE"

# 2. Work clone — the repo the puller serves. Its remote is LEVEL at this point.
git clone -q origin.git work && cd work
git config user.email repro@local && git config user.name repro

# 3. Boot the puller FIRST, against the clean, level clone.
cd $HOME/code/git-rest && go build -o /tmp/git-rest-repro-bin .
/tmp/git-rest-repro-bin -listen=:18445 -repo="$BASE/work" -pull-interval=10s -v=1 > "$BASE/run.log" 2>&1 &
sleep 3

# 4. NOW advance the remote, so the incoming commit touches tasks/x.md.
cd "$BASE/seed" && printf 'line one\nline two\n' > tasks/x.md
git add -A && git commit -q -m "remote touches x" && git push -q origin "$BRANCH"

# 5. NOW dirty the tree, four ways at once. No commit here: HEAD must stay at
#    the merge-base or the puller takes the diverged path instead.
#      - a TRACKED edit colliding with the incoming commit (this causes the abort)
#      - an UNTRACKED file that does not collide (the rescue must preserve it)
#      - a STAGED DELETION of a tracked file (the rescue must capture it)
#      - an IGNORED file, which the rescue must NOT capture
cd "$BASE/work" && printf 'line one\nLOCAL UNCOMMITTED EDIT\n' > tasks/x.md
printf 'scratch\n' > tasks/scratch.md
printf 'secret\n' > secrets.env
git rm -q tasks/doomed.md

# Guard the premise the fix depends on: local must still be at the merge-base.
echo "mergebase: $(git merge-base HEAD "origin/$BRANCH" | cut -c1-8)  HEAD: $(git rev-parse --short HEAD)"
git status --porcelain

# 6. Wait one pull interval, then read readiness AND the counter. Both must be
#    read while this process is alive — the counter is per-process.
sleep 12
curl -s -o /dev/null -w 'readiness HTTP %{http_code}\n' http://localhost:18445/readiness
curl -s http://localhost:18445/metrics | grep '^git_rest_pull_rescues_total'

# 7. Teardown. Every AC below re-runs this recipe on the same port, so each run
#    must start from a clean process — a survivor keeps answering :18445 and
#    returns stale evidence.
kill "$(pgrep -f /tmp/git-rest-repro-bin)" 2>/dev/null || true
```

Assertions:

- **Tree clean:** `git -C "$BASE/work" status --porcelain` returns 0 lines.
- **Level again:** `git -C "$BASE/work" rev-parse HEAD` equals `git -C "$BASE/work" rev-parse origin/"$BRANCH"`.
- **Ready:** `curl -s -o /dev/null -w '%{http_code}' http://localhost:18445/readiness` returns `200`.
- **Exactly one rescue ref, legally named:** `git -C "$BASE/work" ls-remote --heads origin 'refs/heads/rescue/*'` returns exactly 1 ref matching `| grep -Eq 'refs/heads/rescue/[0-9]{8}T[0-9]{6}Z$'`.
- **Counted:** `curl -s localhost:18445/metrics | grep '^git_rest_pull_rescues_total'` reads `1`, asserted **while the process is still alive**. The counter is per-process and pre-initialised to 0 in `init()`, so the assertion is the absolute value, not a delta across restarts.

Then derive the ref from the **authoritative remote** (not from a tracking ref) and assert all four rescue-branch contents:

```bash
REF=origin/$(git -C "$BASE/work" ls-remote --heads origin 'refs/heads/rescue/*' | awk '{print $2}' | sed 's#refs/heads/##')

# The tracked edit and the untracked file are both in the rescue tree.
git -C "$BASE/work" show "${REF}:tasks/x.md"          # contains LOCAL UNCOMMITTED EDIT
git -C "$BASE/work" show "${REF}:tasks/scratch.md"    # contains scratch

# The staged deletion is a tree-vs-parent diff, and the path is ABSENT from the
# rescue tree (the tree is built from a temporary index where `git add -A`
# applied the deletion). Asserting `git show "${REF}:tasks/doomed.md"` would
# fail a correct implementation.
git -C "$BASE/work" diff --name-status "${REF}^" "${REF}" | grep -qE '^D\tasks/doomed\.md$'   # exits 0
git -C "$BASE/work" ls-tree -r --name-only "${REF}" | grep -c 'tasks/doomed\.md'               # 0

# The .gitignore'd file is excluded by construction.
git -C "$BASE/work" ls-tree -r --name-only "${REF}" | grep -cE 'secrets\.env$'                 # 0
```

The brace form `${REF}` is required: in zsh, `"$VAR:tasks/x.md"` is mangled by the `:t` / `:r` modifiers.

Negative probes. Three of them pin "only a dirty-tree failure is rescued":

- **(a) Clean tree, successful fast-forward.** Run the recipe with step 5 skipped: `git -C "$BASE/work" ls-remote --heads origin 'refs/heads/rescue/*'` returns 0 lines and `git_rest_pull_rescues_total` reads `0`.
- **(b) Clean tree, `merge --ff-only` fails for an environmental reason.** Run the recipe through step 4 with step 5 skipped — the remote **must** be ahead, or `localSHA == remoteSHA` returns before any merge is attempted. Then `touch "$BASE/work/.git/index.lock"` **while the binary runs** (booting with the lock present does not work: `main.go`'s `cleanupStaleLocks` deletes every `*.lock` under `.git` at startup) and wait one pull interval. Assert: 0 rescue refs, `git_rest_pull_rescues_total` reads `0`, and `grep -c 'fast-forward merge failed' "$BASE/run.log"` returns ≥1. This probe is constructible and definitively not a dirty tree, which is what pins the "every other cause" clause.
- **(c) `git status` itself fails.** Same setup as (b), with `chmod 000 "$BASE/work/.git/index"` in place of the lock, then the same three assertions.

Two more negatives close the mechanism:

- **(d) A rejected rescue push never resets.** Install a `pre-receive` hook in `origin.git` that exits 1 for `refs/heads/rescue/*`, **and point that repo at its own hooks directory** with `git -C "$BASE/origin.git" config core.hooksPath hooks` — a global `core.hooksPath` makes git ignore the per-repo `hooks/` directory entirely, so without that line the hook silently no-ops, the push succeeds, the implementation correctly resets, and this probe false-fails against correct code. Then run the recipe and assert: `git -C "$BASE/work" status --porcelain` still lists `tasks/x.md` as ` M` (the edit is still in the working tree, not discarded), `git -C "$BASE/work" rev-parse HEAD` is unchanged, and the log contains `rescue push failed, leaving repo for inspection`.
- **(e) The committed-divergence path is unchanged.** With a committed local divergence (no dirty file) against a moved remote, the two commits still merge — `git -C "$BASE/work" log --oneline` contains both subjects — and `ls-remote --heads origin 'refs/heads/rescue/*'` returns 0 lines.

Spec 014's `## Reproduction` is the authoritative form of this recipe; the version above is a condensation of it. The rung-2 section below is the next rung for this shape.

### Rung 1 recipe: modify/delete conflict and upstream drain

The shape: a `git merge` that produces `CONFLICT (modify/delete):` is invisible to a conflict-path parser that matches only the content-conflict form. The conflict list comes back empty, the resolver is never reached, and the pull returns **without running `git merge --abort`** — the repository is left mid-merge, `/readiness` answers non-200, and every write fails with `Committing is not possible because there are unmerged files`. The recipe below manufactures exactly this shape by hand: its `git rm` on the original path leaves that path *deleted in HEAD* while it still exists upstream, and a later upstream edit to the canonical produces the modify/delete conflict. The failure is not exotic — it is what a quarantined vault reaches on its next upstream edit — and a puller must either resolve or abort it, never return mid-merge.

> **The ordering below is a hard requirement, not an incidental detail.** The binary must boot against a **clean, level clone**; the divergence is formed only afterwards, **within one pull interval**. The puller's ticker has **no immediate first tick**, so the first pull happens one interval after boot. Booting with the divergence already present lets the boot path's raw `git pull` consume it, the merge path is never exercised, and the reproduction passes vacuously. This is the same trap spec 014's recipe documents, for a different symptom.

> **Run the recipe from the worktree that holds the fix.** The build step compiles `${REPO_UNDER_TEST}`, whose default is `$(git rev-parse --show-toplevel)` — the tree you invoke the recipe from. Building the main checkout on master replays the **unfixed** binary and fails every assertion falsely.

Fixture A — modify/delete conflict on a canonical:

```bash
set -e
# Run this recipe FROM THE WORKTREE THAT HOLDS THE FIX. Step 3 builds
# "$REPO_UNDER_TEST", and the default resolves to the tree you invoke this from —
# building the main checkout on master would replay the UNFIXED binary and fail
# every assertion falsely.
REPO_UNDER_TEST="${REPO_UNDER_TEST:-$(git rev-parse --show-toplevel)}"
BASE=/tmp/git-rest-md-repro && rm -rf "$BASE" && mkdir -p "$BASE" && cd "$BASE"

# 1. Bare origin. tasks/doomed.md is tracked HERE, at the merge-base, so the local
#    deletion in step 5 is a plain deletion of an existing path and the remote edit
#    in step 4 is a plain modification of the same path.
git init -q --bare -b test/repro origin.git
git clone -q origin.git seed && cd seed
git config user.email repro@local && git config user.name repro
mkdir -p tasks && printf 'line one\n' > tasks/doomed.md
git add -A && git commit -q -m init
BRANCH=$(git rev-parse --abbrev-ref HEAD) && git push -q origin "$BRANCH"
cd "$BASE"

# 2. Work clone — the repo the puller serves. Its remote is LEVEL at this point.
git clone -q origin.git work && cd work
git config user.email repro@local && git config user.name repro

# 3. Boot the puller FIRST, against the clean, level clone.
cd "${REPO_UNDER_TEST}" && go build -o /tmp/git-rest-md-repro-bin .
/tmp/git-rest-md-repro-bin -listen=:18445 -repo="$BASE/work" -pull-interval=10s -v=1 > "$BASE/run.log" 2>&1 &
sleep 3

# 4. NOW advance the remote: the upstream side MODIFIES tasks/doomed.md.
cd "$BASE/seed" && printf 'line one\nUPSTREAM EDIT\n' > tasks/doomed.md
git add -A && git commit -q -m "remote modifies doomed" && git push -q origin "$BRANCH"

# 5. NOW delete it locally — the shape the quarantine flow produces (git rm on the
#    original path). A commit is required: HEAD must differ from the merge-base or
#    the puller takes the fast-forward path and never merges. Steps 4 and 5 must both
#    finish inside one pull interval, or a tick fast-forwards between them.
cd "$BASE/work" && git rm -q tasks/doomed.md && git commit -q -m "local deletes doomed"
echo "mergebase: $(git merge-base HEAD "origin/$BRANCH" | cut -c1-8)  HEAD: $(git rev-parse --short HEAD)"
git status --porcelain

# 6. Wait one pull interval, then read the merge state AND readiness.
sleep 12
echo "MERGE_HEAD: $(test -e "$BASE/work/.git/MERGE_HEAD" && echo present || echo absent)"
git -C "$BASE/work" status --porcelain
curl -s -o /dev/null -w 'readiness HTTP %{http_code}\n' http://localhost:18445/readiness

# 7. Teardown. Every assertion below re-runs this recipe on the same port, so each run
#    must start from a clean process — a survivor keeps answering :18445 with stale evidence.
kill "$(pgrep -f /tmp/git-rest-md-repro-bin)" 2>/dev/null || true
```

Fixture A assertions, after the one-interval wait:

- **Never left mid-merge:** `test ! -e "$BASE/work/.git/MERGE_HEAD"` exits 0.
- **Tree clean:** `git -C "$BASE/work" status --porcelain` prints 0 lines.
- **Upstream version restored:** `git -C "$BASE/work" show HEAD:tasks/doomed.md` contains `UPSTREAM EDIT`.
- **Path present exactly once:** `git -C "$BASE/work" ls-tree -r --name-only HEAD | grep -c 'tasks/doomed.md'` prints `1`.
- **Resolved, not quarantined:** `git -C "$BASE/work" log -1 --format=%s` matches `^merge: resolved=\[tasks/doomed\.md\] quarantined=\[\]$`.
- **Level again:** `git -C "$BASE/work" rev-parse HEAD` equals `git -C "$BASE/work" rev-parse origin/"$BRANCH"`.

Replay fixture A **twice**: once with `-vault-write=false` (the marker resolver) and once with `-vault-write=true` (the YAML merge resolver). In both runs `find "$BASE/work/_conflicts" -type f 2>/dev/null | wc -l` must print `0`. The YAML-resolver run is the **discriminating** one: the version git leaves in the tree for a modify/delete conflict carries no conflict markers, so a resolution that merely delegates to the YAML merge resolver quarantines the path instead of restoring it — the marker-resolver run alone cannot tell a fix from a quarantine.

Fixture B — upstream drain of a `_conflicts/` entry:

```bash
set -e
# Same rule as fixture A: run from the worktree holding the fix.
REPO_UNDER_TEST="${REPO_UNDER_TEST:-$(git rev-parse --show-toplevel)}"
BASE=/tmp/git-rest-drain-repro && rm -rf "$BASE" && mkdir -p "$BASE" && cd "$BASE"

# 1. Bare origin carrying a quarantined file, committed at the merge-base.
git init -q --bare -b test/repro origin.git
git clone -q origin.git seed && cd seed
git config user.email repro@local && git config user.name repro
mkdir -p "_conflicts/25 Tasks"
printf -- '---\ntitle: a\n---\nbody\n' > "_conflicts/25 Tasks/Prev A.1791388434.md"
git add -A && git commit -q -m init
BRANCH=$(git rev-parse --abbrev-ref HEAD) && git push -q origin "$BRANCH"
cd "$BASE"

# 2. Work clone — level at this point.
git clone -q origin.git work && cd work
git config user.email repro@local && git config user.name repro

# 3. Boot the puller FIRST, against the clean, level clone.
cd "${REPO_UNDER_TEST}" && go build -o /tmp/git-rest-drain-repro-bin .
/tmp/git-rest-drain-repro-bin -listen=:18446 -repo="$BASE/work" -pull-interval=10s -v=1 > "$BASE/run.log" 2>&1 &
sleep 3

# 4. NOW the operator drains origin: the upstream side DELETES the _conflicts/ entry.
cd "$BASE/seed" && git rm -q "_conflicts/25 Tasks/Prev A.1791388434.md"
git commit -q -m "operator drains the quarantine" && git push -q origin "$BRANCH"

# 5. NOW the replica's own local change to the same quarantined path, committed so
#    HEAD diverges from origin. Steps 4 and 5 must both finish inside one interval.
cd "$BASE/work"
printf -- '---\ntitle: a\n---\nLOCAL REPLICA EDIT\n' > "_conflicts/25 Tasks/Prev A.1791388434.md"
git commit -q -am "local replica touches the quarantine"
LOCAL_SHA=$(git rev-parse HEAD)
git rev-parse --short HEAD "origin/$BRANCH"

# 6. Wait one pull interval, then read readiness, the merge state and the counters.
sleep 12
curl -s -o /dev/null -w 'readiness HTTP %{http_code}\n' http://localhost:18446/readiness
curl -s http://localhost:18446/metrics | grep -E '^git_rest_(quarantined_backlog|resolver_failures_total\{category="nested_source"\})'
echo "MERGE_HEAD: $(test -e "$BASE/work/.git/MERGE_HEAD" && echo present || echo absent)"
git -C "$BASE/work" status --porcelain

# 7. Teardown.
kill "$(pgrep -f /tmp/git-rest-drain-repro-bin)" 2>/dev/null || true
```

Fixture B assertions, after the one-interval wait:

- **The drained path is gone:** `test ! -e "$BASE/work/_conflicts/25 Tasks/Prev A.1791388434.md"` exits 0.
- **Absent from HEAD:** `git -C "$BASE/work" ls-tree -r --name-only HEAD | grep -c 'Prev A.1791388434'` prints `0`.
- **Tree clean:** `git -C "$BASE/work" status --porcelain` prints 0 lines.
- **Level again:** `git -C "$BASE/work" rev-parse HEAD` equals `git -C "$BASE/work" rev-parse origin/"$BRANCH"`.
- **Ready:** `curl -s -o /dev/null -w '%{http_code}' http://localhost:18446/readiness` prints `200`.
- **Backlog drained:** `curl -s http://localhost:18446/metrics | grep '^git_rest_quarantined_backlog'` prints `git_rest_quarantined_backlog 0`.
- **No content discarded:** `git -C "$BASE/work" merge-base --is-ancestor "${LOCAL_SHA}" HEAD` exits 0 — the local commit is a parent of the merge, so its content stays reachable in history.
- **The drain does not trip the nesting guard:** `git_rest_resolver_failures_total{category="nested_source"}` read after the pull equals the reading taken **before** the pull (delta 0). The pre-pull reading must be taken in the same process lifetime as the post-pull one — the counter is per-process.
- **The drain is visible to an operator:** `$BASE/run.log` contains one INFO record naming `_conflicts/25 Tasks/Prev A.1791388434.md` and containing the substring `upstream deletion`.

Fixture C — the shape spec 023 fixed (an already-quarantined path is kept local):

Same fixture as B, except step 4 **modifies** the `_conflicts/` path on the remote with **invalid YAML** frontmatter (`---\ntitle: [unclosed\n---\nREMOTE CHANGE\n`) and step 5 modifies it locally with valid frontmatter (`---\ntitle: a\n---\nLOCAL CHANGE\n`) — a content conflict in which both sides changed the path and the resolver cannot merge the remote side. Run the puller with `-vault-write=true`, the deployed configuration for the personal and openclaw vaults (`values-dev.yaml` sets `writeMode: true`), which selects the YAML merge resolver.

Assertions:

- `/readiness` is `200`.
- `git_rest_resolver_failures_total{category="nested_source"}` increases by exactly 1 across the one pull: read it before and after in the same process lifetime — the counter is per-process. The path is skipped once, not rejected once per interval.
- `git_rest_merge_outcome_total{result="aborted"}` is unchanged across the pull.
- No path exists at `_conflicts/_conflicts`.
- `git -C "$BASE/work" status --porcelain` prints 0 lines — the merge committed, so the worktree is clean because the local version was staged into the merge, not because an abort restored the tree.
- The log carries a WARN naming the nested path, and no WARN containing `aborting merge`.

A recipe run that makes fixture C abort again — readiness non-200, `nested_source` climbing per interval, no merge commit — is a regression.

Teardown: fixture A shares `:18445` with spec 014's recipe, so each run must start from a clean process — a survivor keeps answering the port and returns stale evidence. Both fixtures kill their binary by name, `kill "$(pgrep -f /tmp/git-rest-md-repro-bin)" 2>/dev/null || true` and `kill "$(pgrep -f /tmp/git-rest-drain-repro-bin)" 2>/dev/null || true`, before the next run.

Spec 015's `## Reproduction` is the authoritative form of this recipe; the version above is a condensation of it. It carries **no `Post-Deploy` marker**: it is rung 1 against a locally built binary, matching the `Rung 1` entry in spec 015's `## Verification`. The released-image `docker run` replay and the dev and prod cluster rungs stay on spec 015's operator verification ladder.

For specs whose ACs include a Reproduction section (`kind: bug` specs always do), replay the EXACT reproduction commands. Their HTTP status codes are the contract.

## Rung 2: dev cluster e2e

git-rest runs as `vault-obsidian-openclaw`, `vault-obsidian-personal`, and `vault-obsidian-trading` in the dev cluster (consumed by the agent-task-controller and the dark-factory pipelines).

Pre-conditions:
- Master is at the autoRelease tag for the spec (`git describe --tags --abbrev=0` matches the CHANGELOG entry's version)
- Image `bborbe/git-rest:vX.Y.Z` is pushed to docker.io (autoRelease only tags + pushes commits; image build is `make buca` from the git-rest repo — same flow as `[[git-rest - Deploy New Version]]` runbook in Personal vault)
- The `VERSION` pin in `$HOME/code/nuke/git-rest/Makefile` is bumped to the released tag and merged

Apply + verify:

```bash
cd $HOME/code/nuke && git pull && cd git-rest && BRANCH=dev make apply

# Force-restart pods (the StatefulSet template uses `random:` annotation but a manual restart guarantees fresh pull)
kubectlnukedev -n dev rollout restart statefulset/vault-obsidian-openclaw
kubectlnukedev -n dev rollout restart statefulset/vault-obsidian-personal
kubectlnukedev -n dev rollout restart statefulset/vault-obsidian-trading

kubectlnukedev -n dev rollout status statefulset/vault-obsidian-openclaw --timeout=120s
kubectlnukedev -n dev rollout status statefulset/vault-obsidian-personal --timeout=120s
kubectlnukedev -n dev rollout status statefulset/vault-obsidian-trading --timeout=120s

# Verify image + readiness
kubectlnukedev -n dev get pod vault-obsidian-{openclaw,personal,trading}-0 \
  -o jsonpath='{range .items[*]}{.metadata.name}{"\t"}{.spec.containers[0].image}{"\t"}{.status.conditions[?(@.type=="Ready")].status}{"\n"}{end}'
```

Then drive **real traffic** through the deployed pods. For most git-rest specs, the agent-task-controller is the canonical client. To exercise it:

```bash
# Trigger a build watcher poll → controller publishes → vault-obsidian-openclaw writes
kubectlnukedev -n dev exec maintainer-watcher-github-build-0 -- rm -f /data/cursor.json
kubectlnukedev -n dev exec maintainer-watcher-github-build-0 -- wget -qO- http://localhost:9090/trigger
sleep 6

# Verify controller ↔ vault-server interaction (no retry spam, single-line success)
kubectlnukedev -n dev logs agent-task-controller-0 --since=30s \
  | grep -E "create-task|update|attempt|consume"

# For bug specs, the canonical assertion is "the regression doesn't reproduce":
kubectlnukedev -n dev logs agent-task-controller-0 --since=30m \
  | grep -c "failed after 5 attempts"   # spec-007: must be 0 in steady state
```

The vault server's own logs are useful for white-box verification (see what HTTP status it returned per request):

```bash
kubectlnukedev -n dev logs vault-obsidian-openclaw-0 --since=5m \
  | grep -E "POST|status="
```

### Rung 2 recipe: the GKE agent vault (`vault-obsidian-agent`)

The nuke-hosted `vault-obsidian-{openclaw,personal,trading}` vaults are described above. The **agent vault** is a different deployment: a hand-written StatefulSet in namespace `agent` on GKE, reached with `kubectldev -n agent` on dev and `kubectlprod -n agent` on prod. The two are different clusters — the `kubectlnuke{dev,prod}` wrappers do not reach the agent vault.

**The repo inside the agent pod is `/data`, not `/data/repo`.** `vault-obsidian-agent-sts.yaml` sets `REPO` to `/data` and mounts the PVC at `mountPath: /data` with `subPath: repo`. `subPath` selects a directory *within the volume*; it is not appended to the container path, so the clone lands at `/data` and `git -C /data/repo` fails with `fatal: not a git repository` even on a correct deploy.

**The dev image is not built from this repo's working tree.** `agent/git-rest/Dockerfile` in `seibert-data/agent` is a one-line mirror (`FROM docker.io/bborbe/git-rest:<pinned tag>`), so `BRANCH=dev make buca` there re-tags whatever that pin names, and `--build-arg BUILD_GIT_COMMIT` on that path is inert because the mirror's Dockerfile declares no `ARG`. Getting a change onto dev therefore requires publishing a new git-rest image **and** moving that pin. Four steps, in order:

```bash
# 1. Publish the new git-rest image from the source repo. The `build` target is
#    gated by `check-version-tag`, which refuses any $(VERSION) whose tag is not
#    exactly at HEAD, so an untagged working tree needs ALLOW_UNTAGGED_BUILD=1.
cd $HOME/code/git-rest
VERSION=dev ALLOW_UNTAGGED_BUILD=1 make buca     # publishes docker.io/bborbe/git-rest:dev

# 2. Move the one-line mirror's FROM pin to the tag published in step 1:
#      FROM docker.io/bborbe/git-rest:dev
cd $HOME/code/sm-octopus/agent/git-rest

# 3. Rebuild the mirror image. This Makefile includes ../Makefile.docker, which is
#    where `buca` lives. (`vault/obsidian-agent/`'s Makefile does NOT include
#    Makefile.docker, so it carries no `buca` target — it is only where the
#    StatefulSet manifest lives.)
BRANCH=dev make buca

# 4. Restart the StatefulSet. Its image is the floating `git-rest:dev` tag and it
#    sets imagePullPolicy: Always, so a restart suffices — no manifest edit needed.
kubectldev -n agent rollout restart statefulset/vault-obsidian-agent
```

> **Step 2 MUST be reverted.** The pin move is a deliberate temporary deviation from the mirror's version-pin convention. The same Dockerfile also serves the **prod mirror** (`BRANCH=master make buca`), so a pin left at `:dev` would build the prod image from the dev tag. Restoring it to a released `vX.Y.Z` tag belongs to the prod-promotion task, not to a pre-merge verification.

Post-deploy assertions, after one pull interval:

```bash
kubectldev -n agent get pod vault-obsidian-agent-0 -o jsonpath='{.status.conditions[?(@.type=="Ready")].status}'   # True
kubectldev -n agent exec vault-obsidian-agent-0 -- git -C /data rev-parse HEAD                                     # equals origin/master
kubectldev -n agent logs vault-obsidian-agent-0 --since=10m | grep -c 'rescue branch pushed'                        # >= 1
kubectldev -n agent get pod vault-obsidian-agent-0 -o jsonpath='{.status.startTime}'                                # later than the deploy
```

Build-identity check — the freshness anchor is the **build commit**, not the image tag:

```bash
# deploy_check: the build commit the pod is actually running. The trailing grep
# makes a missing metric exit non-zero, so the gate fails rather than passing falsely.
kubectldev -n agent exec vault-obsidian-agent-0 -- wget -qO- http://localhost:9090/metrics \
  | grep -m1 '^git_rest_build_info' | sed -E 's/.*commit="([^"]+)".*/\1/' | grep -E '^[0-9a-f]{7,40}$'

# deploy_target: the commit the source repo is at
$(git -C $HOME/code/git-rest rev-parse --short HEAD)
```

The StatefulSet renders `image: '{{"IMAGE_PREFIX" | env}}/git-rest:{{"BRANCH" | env}}'`, so dev runs the floating tag `git-rest:dev`; comparing a pod's image tag against `:dev` would succeed no matter which build is deployed, i.e. a check that cannot fail. The commit baked into the binary can differ from `HEAD`, so this check discriminates. It is a **short-SHA against short-SHA** comparison: `Makefile` passes `--build-arg BUILD_GIT_COMMIT=$(git rev-parse --short HEAD)`, so `deploy_target` must use `--short` — a full 40-character `rev-parse HEAD` would never compare equal even on a correct deploy. `wget` is present in the image, and the metric renders as `git_rest_build_info{commit="2b492ed",date="…",version="…"} 1`.

Rung 3 (prod promotion and verifying the prod symptom) is a separate task for this spec and is deliberately not covered here.

### Rung 2 recipe: daily gc on a shallow vault with the repack loop enabled (openclaw)

This is the rung-2 verification of spec 032. The `vault-obsidian-openclaw` vault on nuke dev is a **shallow** repository (`.git/shallow` present since the 2026-12-22 history compaction) running with the repack loop enabled (`repackInterval: 30m` in the chart values; the chart is unchanged). The recipe proves the next daily `git gc` completes instead of dying with `fatal: shallow file has changed since we read it`. The fix serializes `GarbageCollect` and `Repack` on a maintenance mutex and runs `git gc --no-prune` while the repack loop is enabled, so the two never overlap and the gc's prune phase is dropped.

Deploy steps:

```bash
# 1. Publish the image through the repo's release flow, then build and publish
#    the released tag from the git-rest repo checkout.
VERSION=<released tag> make buca     # or: make build BUILD_TARGET=sun REF=<tag> VERSION=<tag>

# 2. Bump VERSION in the bborbe/nuke repo's git-rest/Makefile to the released
#    tag. The chart is unchanged — the existing repackInterval: 30m applies.

# 3. From the nuke dev deploy worktree (fast-forwarded to origin/master), in
#    its git-rest component dir, mirror and apply to dev, then restart the
#    openclaw StatefulSet.
BRANCH=dev make mirror
BRANCH=dev make apply
kubectlnukedev -n dev rollout restart statefulset/vault-obsidian-openclaw
kubectlnukedev -n dev rollout status statefulset/vault-obsidian-openclaw --timeout=120s
```

**Fail-loud deploy gate.** Run this before waiting for the gc. A mismatch aborts:

```bash
# deploy_check: the image the pod is running must equal the StatefulSet's
# image and the pod must be Ready; a mismatch aborts.
spec=$(kubectlnukedev -n dev get statefulset/vault-obsidian-openclaw -o jsonpath='{.spec.template.spec.containers[0].image}')
pod=$(kubectlnukedev -n dev get pod vault-obsidian-openclaw-0 -o jsonpath='{.spec.containers[0].image}')
ready=$(kubectlnukedev -n dev get pod vault-obsidian-openclaw-0 -o jsonpath='{.status.conditions[?(@.type=="Ready")].status}')
[ "$spec" = "$pod" ] || { echo "spec $spec != pod $pod"; exit 1; }
[ "$ready" = "True" ] || { echo "pod not Ready"; exit 1; }
echo "${spec##*:}"

# deploy_target: the newest release tag on origin/master (run in the git-rest repo checkout)
$(git fetch -q --tags origin && git describe --tags --abbrev=0 origin/master)
```

The `deploy_check` output must equal `deploy_target`. A mismatch means the pod is not running the released tag and the run is not evidence.

Wait for the next daily gc (within 26 h — the gc interval is `24h`), then assert:

- **Completed gc:** `kubectlnukedev -n dev logs vault-obsidian-openclaw-0 --since=26h | grep -c 'scheduled gc finished'` returns `>= 1`.
- **No failed gc after it:**

  ```bash
  LOGS=$(kubectlnukedev -n dev logs vault-obsidian-openclaw-0 --since=26h)
  LAST_FINISHED=$(echo "$LOGS" | grep -n 'scheduled gc finished' | tail -1 | cut -d: -f1)
  echo "$LOGS" | grep -n 'scheduled gc failed' | cut -d: -f1 | awk -v last="$LAST_FINISHED" '$1 > last {bad=1} END {exit bad}'
  ```

  The command exits 0 when no `scheduled gc failed` line follows the last `scheduled gc finished` line. A `scheduled gc failed` containing `shallow file has changed` is the regression this recipe exists to catch.

- **The gc ran with `--no-prune`:** `kubectlnukedev -n dev logs vault-obsidian-openclaw-0 --since=26h | grep 'git-rest: git gc starting' | tail -1` shows `args="gc --no-prune"`.
- **The gc counter:** `git_rest_git_operation_duration_seconds_count{app="vault-obsidian-openclaw",operation="gc"}` is `>= 1`. The `app` label is attached by the Prometheus scrape configuration, not by git-rest, so the labelled series is read from Prometheus; on the pod itself read `kubectlnukedev -n dev exec vault-obsidian-openclaw-0 -- wget -qO- http://localhost:9090/metrics | grep 'git_rest_git_operation_duration_seconds_count.*operation="gc"'` (busybox `wget` is the HTTP client in the pod; there is no `curl`).

Rung 3 repeats the same apply with `BRANCH=master` for the prod stage, per `docs/verifying-specs.md` § Rung 3.

A run against a pod whose deploy gate fails is not evidence, and the recipe must be re-run after the correct release is deployed. This recipe is operator-side: it is run on the host with `kubectlnukedev` and cluster credentials, not inside the dark-factory container.

### Rung 2/3 recipe: body-conflict auto-resolution (personal vault)

This is the probe for the body-only conflict rule (spec 024). Rung 2 runs it on dev, rung 3 on prod, and the probe is identical apart from the kubectl wrapper and namespace. It requires the release carrying the body rule to be deployed: on dev, bump `VERSION` in `$HOME/code/nuke/git-rest/Makefile` and run `BRANCH=dev make apply`; on prod, the same with `BRANCH=master make apply` after promotion. The deploy gate below must be run from a tree whose HEAD contains the released tag carrying the fix — the main checkout after `git fetch --tags`, or the fix worktree after merging the released master into it. `git describe --tags --abbrev=0` resolves only tags reachable from HEAD, so a fix branch forked before the release prints the previous tag and the gate aborts against a correct deploy. Confirm the tag contains the fix commit with `git tag --contains <fix-commit>` before running.

**Fail-loud deploy gate.** Run this before the recipe touches the vault. A mismatch aborts with a non-zero exit and a message naming both versions:

```bash
set -e
DEPLOYED=$(kubectlnukedev -n dev get --raw "/api/v1/namespaces/dev/pods/vault-obsidian-personal-0:9090/proxy/metrics" \
  | grep -m1 '^git_rest_build_info' | sed -E 's/.*version="([^"]+)".*/\1/' | grep -E '^v[0-9]+\.[0-9]+\.[0-9]+$')
TARGET=$(git describe --tags --abbrev=0)
[ "$DEPLOYED" = "$TARGET" ] || { echo "deploy gate failed: deployed=$DEPLOYED target=$TARGET" >&2; exit 1; }
```

For rung 3 the wrapper becomes `kubectlnukeprod -n prod` and the raw path's namespace becomes `prod`. The trailing `grep -E` is what makes a missing or malformed metric fail the gate rather than pass it falsely.

**Baseline.** Read all three readings before the probe so the deltas are meaningful. `CLONE` is a dedicated scratch clone of `bborbe/obsidian-personal` — never the live Personal vault, which obsidian-git autocommits and pushes:

```bash
set -e
CLONE=${CLONE:-/tmp/obsidian-personal-probe}
POD=vault-obsidian-personal-0
NS=dev
rm -rf "$CLONE" && git clone git@github.com:bborbe/obsidian-personal.git "$CLONE"
BEFORE_BODY=$(kubectlnukedev -n "$NS" exec "$POD" -- wget -qO- http://localhost:9090/metrics \
  | grep -m1 '^git_rest_body_merged_total' | awk '{print $NF}')
BEFORE_BACKLOG=$(kubectlnukedev -n "$NS" exec "$POD" -- wget -qO- http://localhost:9090/metrics \
  | grep -m1 '^git_rest_quarantined_backlog' | awk '{print $NF}')
BEFORE_CONFLICTS=$(find "$CLONE/_conflicts" -type f 2>/dev/null | wc -l)
```

Busybox `wget` is the only HTTP client in the image — there is no `curl` in the pod.

**Probe setup.** Write the probe on the pod's side through the files API so the pod's HEAD advances with a body the remote does not have. Every `/api/v1/*` route on these vault pods sits behind the gateway-secret middleware (`GATEWAY_SECRET` is set from the vault Secret's `gateway-secret` key, so it is never empty), so the write must carry both `X-Gateway-Initator` and `X-Gateway-Secret`; `/metrics` and `/healthz` are unauthenticated and need neither. `kubectl exec` inherits the container env, so `$GATEWAY_SECRET` expands inside the pod and the secret never reaches the operator's shell history. A non-200 response means the probe was never written. The request only writes and stages; the next pull tick flushes the commit and push.

```bash
set -e
PROBE='00 Inbox/body-probe.md'

# 1. Write the probe through the pod's files API (busybox wget; no curl in the image).
kubectlnukedev -n "$NS" exec "$POD" -- sh -c 'printf %s "$1" > /tmp/probe.md && wget -qO- --timeout=30 --header="X-Gateway-Initator: probe" --header="X-Gateway-Secret: $GATEWAY_SECRET" --post-file=/tmp/probe.md "http://localhost:9090/api/v1/files/00%20Inbox/body-probe.md"' _ $'---\npage_type: note\n---\n\n# Heading\n\nlocal body\n'

# 2. Advance the remote with a different body on the same path, from the local clone.
git -C "$CLONE" pull --rebase
printf -- '---\npage_type: note\n---\n\n# Heading\n\nremote body\n' > "$CLONE/$PROBE"
git -C "$CLONE" add -- "$PROBE"
git -C "$CLONE" commit -m 'probe: remote body'
git -C "$CLONE" push

# 3. Wait one pull interval plus a margin, then refresh the clone before reading anything.
sleep 45
git -C "$CLONE" pull --ff-only
kubectlnukedev -n "$NS" exec "$POD" -- git -C /data log -1 --format=%s
find "$CLONE/_conflicts" -type f 2>/dev/null | wc -l
kubectlnukedev -n "$NS" exec "$POD" -- wget -qO- http://localhost:9090/metrics \
  | grep -E '^git_rest_(body_merged_total|quarantined_backlog|quarantine_cause_total)|^git_rest_resolver_failures_total\{category="vault_api_'
```

The clone's push must land **immediately after the write and before the pod's next pull tick** (the pull interval is `30s`), so that when the pod's pull flushes the pending write the commit is made on the old base and its push is rejected as non-fast-forward; the pull then merges the diverged remote and conflicts. If the pod's flush reaches the remote first, the pod's pull is a plain fast-forward — no merge, no conflict — and the probe must be re-run with the clone's push issued inside the same window. The refresh in step 3 matters: a stale clone makes the `_conflicts/` zero-delta assertion pass vacuously.

Assertions:

- **Merge commit subject:** `kubectlnukedev -n "$NS" exec "$POD" -- git -C /data log -1 --format=%s` prints `merge: resolved=[$PROBE] quarantined=[]` (i.e. `merge: resolved=[00 Inbox/body-probe.md] quarantined=[]`).
- **Body joined in order:** the file keeps the frontmatter and both `---` delimiters, and its body is `local body`, a blank line, then `remote body`.
- **No quarantine:** after `git -C "$CLONE" pull --ff-only`, `find "$CLONE/_conflicts" -type f 2>/dev/null | wc -l` shows a delta of 0 against `BEFORE_CONFLICTS`.
- **Counted once:** `git_rest_body_merged_total` equals `BEFORE_BODY + 1`.
- **Backlog unchanged:** `git_rest_quarantined_backlog` does not increase from `BEFORE_BACKLOG`.
- **Expected fallback on rungs 2 and 3:** `git_rest_resolver_failures_total{category="vault_api_declined"}` increments on the same pull. This is the normal path — vault-api declines a body conflict by policy and the YAML fallback then succeeds — and it is not a regression. `git_rest_quarantine_cause_total` stays unchanged when the fallback resolves the file, because no quarantine happened. Rung 1 does not show the increment because it wires the bare YAML resolver with no vault-api URL.

The follow-up task `[[git-rest Merges Body-Conflict Hunks Instead of Quarantining Them]]` owns the dev/prod probe evidence and the 24 h watch; this recipe is its replayable form. A run against a pod whose deploy gate fails is not evidence, and the recipe must be re-run after the correct release is deployed.

## Rung 3: prod cluster e2e

Promote immediately after rung 2 passes. Same shape as rung 2 but the `nuke/git-rest` apply with `BRANCH=master` and `kubectlnukeprod -n prod`: `cd $HOME/code/nuke && git pull && cd git-rest && BRANCH=master make apply`. Reference: `[[git-rest - Deploy New Version]]` runbook for the dev→prod promotion pattern (mirror image, apply manifests, watch one full task-controller poll cycle).

Real prod traffic exercises more repos and longer running times than dev's narrow allowlist; transient failures (rate limits, ssh-key permission changes, conflicted merges) only show up here. Rollback is fast (revert the image tag + re-apply) so promote without soak.

## Closing the spec

After all relevant rungs pass:

```bash
dark-factory spec complete <id>
```

If verification fails on any rung, do NOT mark complete. Either:

- File a follow-up bug spec with the failing reproduction (preferred for distinct regressions)
- Or write a fix prompt that closes the gap and re-run the rung that failed

## Rung selection by spec type

| Spec touches | Run rung 1 | Run rung 2 | Run rung 3 |
|---|---|---|---|
| Pure code path under `pkg/git/` (no HTTP shape change) | yes | optional | no |
| HTTP status semantics / new endpoint / new query param | yes | yes (real client = task-controller) | promote after soak |
| New CLI arg / env var | yes | yes (verify env injection from `dev.env`) | promote after soak |
| New k8s manifest / StatefulSet template change | rung 1 doesn't catch this | yes | promote after soak |
| Pull-cadence / readiness probe behavior | yes | yes (real cron) | promote after soak |
| Pure refactor / doc change | optional | no | no |

If unsure: rung 1 always; rung 2 if any of `k8s/` (does not exist in git-rest itself; its k8s lives in `nuke/git-rest/`), `Dockerfile`, or HTTP contract changed; rung 3 if rung 2 looked clean for ≥24h.

## Anti-patterns

- **"`make precommit` passed, marking complete."** Tests prove what the author thought. The dev cluster's task-controller proves what production sees. The two diverge regularly.
- **Skipping rung 1 because rung 2 is "more thorough".** Rung 1 is faster, deterministic, and exercises HTTP + git semantics with shorter feedback loop. Rung 2 surfaces deployment topology bugs but is high-overhead.
- **Marking the spec complete the same minute the rollout finishes.** Both pods are `Running` long before the controller has driven a real write through them. Wait at least one task-controller poll cycle.
- **Replaying the spec's Reproduction against the OLD installed binary.** Always build a fresh `/tmp/git-rest-verify` from current source — the OS-installed binary is whatever was last `go install`d.
- **Verifying without freezing the temp repo.** A temp repo with no commits behaves differently than one with an `init` commit (e.g. `git rm` semantics). Always `git commit --allow-empty -m init` first.

## See also

- Generic verification: `~/.claude/plugins/marketplaces/dark-factory/docs/spec-verification.md`
- Bug-spec verification (stricter; mandatory Reproduction replay): `~/.claude/plugins/marketplaces/dark-factory/docs/bug-workflow.md`
- API reference: `docs/api.md`
- Deployment: `docs/deployment.md`
- Definition of Done: `docs/dod.md`
- Deploy procedure (dev → prod): `[[git-rest - Deploy New Version]]` (Obsidian Personal vault)
