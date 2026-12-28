---
status: completed
spec: [030-periodic-incremental-repack]
summary: Added per-vault repackInterval chart value rendering conditional REPACK_INTERVAL, documented it in values/README, bumped chart to 0.1.10, and updated CHANGELOG.
execution_id: ac04204a-6e54-5d55-99d3-8b730ea26996-exec-130-spec-030-helm-repack-interval
dark-factory-version: dev
created: "2026-12-28T11:08:42Z"
queued: "2026-12-28T11:57:41Z"
started: "2026-12-28T12:11:23Z"
completed: "2026-12-28T12:17:25Z"
branch: dark-factory/periodic-incremental-repack
task: ac04204a-6e54-5d55-99d3-8b730ea26996
---

# Add a per-vault repackInterval chart value

<summary>
- A vault entry in the helm chart can set a per-vault repack interval.
- When set, the chart renders a `REPACK_INTERVAL` environment variable with the quoted value on that vault's StatefulSet only.
- When unset, the chart renders no `REPACK_INTERVAL` environment variable, so every existing deployment is unchanged.
- There is no chart-wide default for the value; only the per-vault key is added.
- The chart values example and the chart README document the new per-vault key.
- The chart version is bumped by one patch and the version comment describes the new value.
- No Go code, template change outside the env list, or other chart value is changed.
</summary>

<objective>
Add the per-vault `vaults[].repackInterval` chart value that renders `REPACK_INTERVAL` on that vault's StatefulSet only when set, document it in `helm/README.md` and the `helm/values.yaml` example, and bump the chart patch version (AC4 and the helm README part of AC6).
</objective>

<context>
Read these before changing anything.

- `specs/in-progress/030-periodic-incremental-repack.md` — Summary, Goal, Non-goals (no top-level chart-wide `repackInterval` default; only per-vault), Assumptions (per-vault overrides already exist), AC4, AC6, Desired Behavior 5, Constraints, Suggested Decomposition.
- `helm/values.yaml` — the commented `vaults` example with per-vault keys (`pullTimeout`, `flushTimeout`, `lockEnabled`, `quarantineBacklogThreshold`, `vaultApi`). Add the new commented per-vault key there. Do NOT add a top-level `repackInterval` key.
- `helm/templates/statefulset.yaml` — inside `{{- range $vault := .Values.vaults }}`, the container `env:` list; per-vault conditionals use `{{- with $vault.<key> }}` or `{{- if $vault.<key> }}`. The env entries sit at 12-space indent for `- name:` and 14-space indent for `value:`.
- `helm/README.md` — the Values table, including the `vaults[]` row and the per-vault rows (`vaults[].pullTimeout`, `vaults[].flushTimeout`, `vaults[].lockEnabled`, `vaults[].quarantineBacklogThreshold`, `vaults[].vaultApi.url`).
- `helm/Chart.yaml` — currently `version: 0.1.9` with a comment above it describing the previous addition.
- `helm/templates/_helpers.tpl`, `helm/templates/service.yaml`, `helm/templates/secret.yaml`, `helm/templates/alerts.yaml` — out of scope; do not modify.
- `docs/deployment.md` and `README.md` — out of scope for this prompt; prompt 3 owns them.

Coding guides (in-container paths):

- `/home/node/.claude/plugins/marketplaces/coding/docs/k8s-manifest-guide.md`
- `/home/node/.claude/plugins/marketplaces/coding/docs/go-precommit.md`
</context>

<requirements>

## 1. Add the per-vault key to `helm/values.yaml`

1.1 In the commented `vaults` example block, add a commented per-vault `repackInterval` example beside the existing `pullTimeout` / `flushTimeout` / `lockEnabled` examples, in the same commented style. Use a non-zero example value, e.g.:

```yaml
#       # Optional: run a periodic incremental `git repack -d` for this vault.
#       # Renders REPACK_INTERVAL on this vault's StatefulSet only when set; an
#       # unset value renders no env var and git-rest's default 0 disables the
#       # loop. Quoted duration string, e.g. "30m".
#       repackInterval: "30m"
```

1.2 Do NOT add a top-level `repackInterval` key (the spec Non-goal forbids a chart-wide default). The only `repackInterval` in `helm/values.yaml` is the commented per-vault example.

## 2. Render `REPACK_INTERVAL` conditionally (`helm/templates/statefulset.yaml`)

2.1 In the container `env:` list, directly after the `FLUSH_TIMEOUT` entry, add:

```yaml
            {{- with $vault.repackInterval }}
            - name: REPACK_INTERVAL
              value: {{ . | quote }}
            {{- end }}
```

2.2 When `$vault.repackInterval` is absent or empty, the `with` block renders nothing — no `REPACK_INTERVAL` env var. When it is set, the value is rendered quoted. Keep the exact 12-space indent for the control/name lines and 14-space indent for `value:`.

2.3 Leave every other env, probe, resource, volume, annotation, and template line unchanged.

## 3. Document the value (`helm/README.md`)

3.1 Add a `vaults[].repackInterval` row to the Values table:

```
| `vaults[].repackInterval` | `""` (off) | renders `REPACK_INTERVAL` for this vault only when set; a quoted duration string, e.g. `"30m"`. Unset renders no env var and git-rest's default `0` disables the loop. No top-level default |
```

3.2 Add `repackInterval?` to the `vaults[]` row's list of keys so the row mentions the new key.

3.3 Do not add a top-level `repackInterval` row.

## 4. Bump the chart version (`helm/Chart.yaml`)

4.1 Bump `version:` by one patch (`0.1.9` → `0.1.10`). Change nothing else in the file except the comment above `version:`. If the file already carries a newer version when you read it, bump by one patch from that value — never lower it.

4.2 Update the comment above `version:` so it describes this addition, e.g.:

```yaml
# 0.1.10 adds per-vault `repackInterval` (renders REPACK_INTERVAL only when set;
# default off renders no new env).
version: 0.1.10
```

</requirements>

<constraints>
- Only these files change in this prompt: `helm/values.yaml`, `helm/templates/statefulset.yaml`, `helm/README.md`, `helm/Chart.yaml`. No Go code, no mocks, no tests, no `docs/deployment.md`, no `README.md`.
- Only the per-vault `vaults[].repackInterval` is added; a top-level chart-wide `repackInterval` default is explicitly a spec Non-goal and must NOT be added.
- Unset renders no `REPACK_INTERVAL` env var, so every existing deployment is byte-identical; the default behaviour of git-rest (interval `0`, disabled) is unchanged.
- The rendered value is a quoted duration string (e.g. `"30m"`); it is passed to git-rest as `REPACK_INTERVAL`.
- Do not touch `bborbe/nuke`; setting `repackInterval: 30m` on the openclaw vault is an operator Rung-2/Rung-3 step.
- No other chart value, env, probe, resource, annotation, alert, or secret changes.
- Do NOT commit — dark-factory handles git.
- There is no repo-root `CLAUDE.md` in this worktree (`.gitignore` lists `/CLAUDE.md`); the project conventions are restated in these constraints.
</constraints>

<verification>
`helm` is not installed in this container image (same as the pullTimeout chart prompt), so the render is verified structurally against the exact lines it is built from, plus a conditional `helm template` check when helm happens to be present.

Run from the repository root inside the container:

```
test "$(grep -cF -- '- name: REPACK_INTERVAL' helm/templates/statefulset.yaml)" = 1
test "$(grep -cF '{{- with $vault.repackInterval }}' helm/templates/statefulset.yaml)" = 1
test "$(grep -A2 -F '{{- with $vault.repackInterval }}' helm/templates/statefulset.yaml | grep -cF -- '- name: REPACK_INTERVAL')" = 1
test "$(grep -A3 -F '{{- with $vault.repackInterval }}' helm/templates/statefulset.yaml | grep -cF 'value: {{ . | quote }}')" = 1
test "$(grep -c '^repackInterval:' helm/values.yaml)" = 0
test "$(grep -cF 'repackInterval' helm/values.yaml)" -ge 1
test "$(grep -cF 'repackInterval' helm/README.md)" -ge 2
test "$(grep -cF 'version: 0.1.10' helm/Chart.yaml)" = 1
test -z "$(git diff HEAD --name-only -- '*.go' 'go.mod' 'go.sum')"
make precommit
```

All must exit 0. (If the chart version was already newer than `0.1.9` when you read it, substitute the resulting version in the `version: 0.1.10` assertion — the assertion must name the exact new version, never a bare `version:` match.)

Optional render check, only if `helm` is installed:

```
if command -v helm >/dev/null 2>&1; then
  test "$(helm template helm --set 'vaults[0].name=openclaw,vaults[0].repoUrl=x,vaults[0].repackInterval=30m' | grep -c 'REPACK_INTERVAL')" = 1
  test "$(helm template helm --set 'vaults[0].name=openclaw,vaults[0].repoUrl=x' | grep -c 'REPACK_INTERVAL')" = 0
fi
```

Do not report a pass without having run the structural checks in this session. The Helm render itself is verified operator-side via `make helm-publish` (runs `helm lint helm/` and `helm template smoke helm/`); see `docs/verifying-specs.md` for the Rung classification of a StatefulSet template change.
</verification>
