---
status: completed
spec: [bug-nuke-prod-dx]
summary: Added per-vault pruneExpire chart value rendering PRUNE_EXPIRE only when set, with docs, changelog entry, and chart 0.1.11 bump; structural checks and make precommit passed.
execution_id: dd13ec64-4d6d-5709-ba51-601cc391cfa9-exec-133-spec-bug-nuke-prod-dx-chart-prune-expire
dark-factory-version: dev
created: "2026-12-29T07:22:00Z"
queued: "2026-12-29T07:28:42Z"
started: "2026-12-29T07:28:44Z"
completed: "2026-12-29T07:41:20Z"
task: dd13ec64-4d6d-5709-ba51-601cc391cfa9
---

# Add a per-vault pruneExpire chart value rendered as PRUNE_EXPIRE

<summary>
- A vault entry in the helm chart can set a per-vault prune expiry.
- When set, the chart renders a `PRUNE_EXPIRE` environment variable with the quoted value on that vault's StatefulSet only.
- When unset or empty, the chart renders no `PRUNE_EXPIRE` environment variable, so git-rest's own 15-minute default applies and every existing deployment is unchanged.
- There is no chart-wide default for the value; only the per-vault key is added, mirroring the per-vault repack interval it pairs with.
- The chart values example, the chart README, and the deployment guide document the new per-vault key.
- The chart version is bumped by one patch and the version comment describes the new value.
- The changelog gains an Unreleased entry for the chart change.
- No Go code, template change outside the env list, or other chart value is changed.
</summary>

<objective>
Add the per-vault `vaults[].pruneExpire` chart value that renders `PRUNE_EXPIRE` on that vault's StatefulSet only when set, document it in `helm/values.yaml`, `helm/README.md`, and `docs/deployment.md`, record it in `CHANGELOG.md`, and bump the chart patch version.
</objective>

<context>
Read `docs/dod.md` for the project Definition of Done, then read these before changing anything.

- `specs/in-progress/bug-nuke-prod-dx.md` — Summary, Problem, Recommended Fix. The chart 0.1.10 renders `REPACK_INTERVAL` from the nuke vault values and never renders `PRUNE_EXPIRE`; the fix adds the missing chart value so a deployment can set the expiry explicitly without relying on the flag default alone.
- `helm/values.yaml` — the commented `vaults` example block, specifically the `repackInterval` comment and key (`#       repackInterval: "30m"`). Add the new commented per-vault key beside it. Do NOT add a top-level `pruneExpire` key.
- `helm/templates/statefulset.yaml` — inside `{{- range $vault := .Values.vaults }}`, the container `env:` list; the existing conditional `{{- with $vault.repackInterval }}` block rendering `REPACK_INTERVAL`. Per-vault conditionals use `{{- with $vault.<key> }}` and 12-space indent for `- name:` / 14-space indent for `value:`.
- `helm/README.md` — the Values table: the `vaults[]` row listing per-vault keys (`... repackInterval?, existingSecret? ...`) and the `vaults[].repackInterval` row.
- `helm/Chart.yaml` — currently `version: 0.1.10` with a comment above it describing the previous addition.
- `docs/deployment.md` — the `### Garbage collection` section's repack paragraph. Its final sentence currently reads: "The helm chart renders `REPACK_INTERVAL` from a per-vault `vaults[].repackInterval` value; unset renders no env var."
- `CHANGELOG.md` — the top section is `## v0.53.1`; there is no `## Unreleased` section yet.
- `docs/verifying-specs.md` — Rung 2 classification for a StatefulSet template change; the `bborbe/nuke` rollout is operator-side and out of scope for this prompt.
- `helm/templates/_helpers.tpl`, `helm/templates/service.yaml`, `helm/templates/secret.yaml`, `helm/templates/alerts.yaml` — out of scope; do not modify.

<!-- OPEN QUESTION (for the reviewer): the Recommended Fix also names "add bborbe/git-rest to the nuke-prod candidate list" and the stopgap alternatives ("revert the dev pin / remove repackInterval"). Those live in the bborbe/nuke repository, which is not part of this worktree; they are operator-side and not covered by these prompts. -->

Coding guides (in-container paths):

- `/home/node/.claude/plugins/marketplaces/coding/docs/k8s-manifest-guide.md`
- `/home/node/.claude/plugins/marketplaces/coding/docs/changelog-guide.md`
- `/home/node/.claude/plugins/marketplaces/coding/docs/documentation-guide.md`
- `/home/node/.claude/plugins/marketplaces/coding/docs/go-precommit.md`
</context>

<requirements>

## 1. Add the per-vault key to `helm/values.yaml`

1.1 In the commented `vaults` example block, immediately after the `repackInterval` example lines (`#       repackInterval: "30m"`), add a commented per-vault `pruneExpire` example in the same commented style:

```yaml
#       # Optional: override how old unreachable loose objects must be before
#       # the scheduled repack prunes them. Renders PRUNE_EXPIRE on this vault's
#       # StatefulSet only when set; an unset value renders no env var and
#       # git-rest's default 15m applies. Quoted duration string, e.g. "30m".
#       pruneExpire: "30m"
```

1.2 Do NOT add a top-level `pruneExpire` key (matching the per-vault-only `repackInterval`). The only `pruneExpire` in `helm/values.yaml` is the commented per-vault example.

## 2. Render `PRUNE_EXPIRE` conditionally (`helm/templates/statefulset.yaml`)

2.1 In the container `env:` list, directly after the `REPACK_INTERVAL` block, add:

```yaml
            {{- with $vault.pruneExpire }}
            - name: PRUNE_EXPIRE
              value: {{ . | quote }}
            {{- end }}
```

2.2 When `$vault.pruneExpire` is absent or empty, the `with` block renders nothing — no `PRUNE_EXPIRE` env var — so git-rest's default `15m` applies. When it is set, the value is rendered quoted. Keep the exact 12-space indent for the control/name lines and 14-space indent for `value:`.

2.3 Leave every other env, probe, resource, volume, annotation, and template line unchanged.

## 3. Document the value (`helm/README.md`)

3.1 Add `pruneExpire?` to the `vaults[]` row's list of keys, directly after `repackInterval?`:

```
| `vaults[]` | `[]` | `{name, repoUrl, writeMode?, lockEnabled?, quarantineBacklogThreshold?, pullTimeout?, flushTimeout?, repackInterval?, pruneExpire?, existingSecret? \| secret{}, storage{size,storageClassName}, vaultApi?}` |
```

3.2 Add a `vaults[].pruneExpire` row to the Values table, directly after the `vaults[].repackInterval` row:

```
| `vaults[].pruneExpire` | `""` (git-rest default `15m`) | renders `PRUNE_EXPIRE` for this vault only when set; a quoted duration string, e.g. `"30m"`. Unset renders no env var and git-rest's default `15m` applies. No top-level default |
```

3.3 Do not add a top-level `pruneExpire` row.

## 4. Bump the chart version (`helm/Chart.yaml`)

4.1 Bump `version:` by one patch (`0.1.10` → `0.1.11`). Change nothing else in the file except the comment above `version:`. If the file already carries a newer version when you read it, bump by one patch from that value — never lower it.

4.2 Update the comment above `version:` so it describes this addition, e.g.:

```yaml
# 0.1.11 adds per-vault `pruneExpire` (renders PRUNE_EXPIRE only when set;
# unset renders no env and git-rest's default 15m applies).
version: 0.1.11
```

## 5. Update the deployment guide (`docs/deployment.md`)

5.1 In the `### Garbage collection` section's repack paragraph, replace the final sentence:

```
The helm chart renders `REPACK_INTERVAL` from a per-vault `vaults[].repackInterval` value; unset renders no env var.
```

with:

```
The helm chart renders `REPACK_INTERVAL` from a per-vault `vaults[].repackInterval` value and `PRUNE_EXPIRE` from a per-vault `vaults[].pruneExpire` value; unset renders no env var.
```

5.2 Change nothing else in `docs/deployment.md`.

## 6. Record the change in `CHANGELOG.md`

6.1 Add a `## Unreleased` section above the current top released section (`## v0.53.1`), after the SemVer preamble, with exactly one bullet:

```
- fix: helm chart 0.1.11 adds per-vault `pruneExpire` (renders PRUNE_EXPIRE only when set; unset renders no env and git-rest's default `15m` applies)
```

6.2 Do not touch any released section.

## 7. Out of scope

7.1 Do NOT edit any Go file, `main_test.go`, `go.mod`, `go.sum`, `README.md`, `pkg/`, or any `bborbe/nuke` file in this prompt.

7.2 Before finishing, re-run the commands in `<verification>` and confirm they pass.
</requirements>

<constraints>
- Only these files change in this prompt: `helm/values.yaml`, `helm/templates/statefulset.yaml`, `helm/README.md`, `helm/Chart.yaml`, `docs/deployment.md`, `CHANGELOG.md`. No Go code, no mocks, no tests, no `README.md`.
- Only the per-vault `vaults[].pruneExpire` is added; a top-level chart-wide `pruneExpire` default is not added (mirrors the per-vault-only `repackInterval`).
- Unset or empty renders no `PRUNE_EXPIRE` env var, so every existing deployment is byte-identical and git-rest's `15m` default applies; the rendered value is a quoted duration string (e.g. `"30m"`).
- The chart renders `PRUNE_EXPIRE` only; it does not render an empty value (the `with` guard prevents an empty env var from overriding the default to `0`).
- No other chart value, env, probe, resource, annotation, alert, or secret changes.
- Do not touch `bborbe/nuke`; setting `pruneExpire` on the nuke vaults is an operator Rung-2/Rung-3 step.
- Do NOT commit — dark-factory handles git.
- Existing tests must still pass.
- There is no repo-root `CLAUDE.md` in this worktree (`.gitignore` lists `/CLAUDE.md`); the project conventions are restated in these constraints.
</constraints>

<verification>
`helm` is not installed in this container image (same as the earlier chart prompts), so the render is verified structurally against the exact lines it is built from, plus a conditional `helm template` check when helm happens to be present.

Run from the repository root inside the container:

```
test "$(grep -cF -- '- name: PRUNE_EXPIRE' helm/templates/statefulset.yaml)" = 1
test "$(grep -cF '{{- with $vault.pruneExpire }}' helm/templates/statefulset.yaml)" = 1
test "$(grep -A2 -F '{{- with $vault.pruneExpire }}' helm/templates/statefulset.yaml | grep -cF -- '- name: PRUNE_EXPIRE')" = 1
test "$(grep -A3 -F '{{- with $vault.pruneExpire }}' helm/templates/statefulset.yaml | grep -cF 'value: {{ . | quote }}')" = 1
test "$(grep -c '^pruneExpire:' helm/values.yaml)" = 0
test "$(grep -cF 'pruneExpire' helm/values.yaml)" -ge 1
test "$(grep -cF 'pruneExpire' helm/README.md)" -ge 2
test "$(grep -cF 'PRUNE_EXPIRE' docs/deployment.md)" -ge 1
test "$(grep -cF 'vaults[].pruneExpire' docs/deployment.md)" -ge 1
test "$(grep -cF 'version: 0.1.11' helm/Chart.yaml)" = 1
test "$(awk '/^## /{sec=$0} /pruneExpire/{print sec; exit}' CHANGELOG.md)" = "## Unreleased"
test -z "$(git diff HEAD --name-only -- '*.go' 'go.mod' 'go.sum' README.md)"
make precommit
```

All must exit 0. (If the chart version was already newer than `0.1.10` when you read it, substitute the resulting version in the `version: 0.1.11` assertion — the assertion must name the exact new version, never a bare `version:` match.)

Optional render check, only if `helm` is installed:

```
if command -v helm >/dev/null 2>&1; then
  test "$(helm template helm --set 'vaults[0].name=openclaw,vaults[0].repoUrl=x,vaults[0].repackInterval=30m,vaults[0].pruneExpire=30m' | grep -c 'PRUNE_EXPIRE')" = 1
  test "$(helm template helm --set 'vaults[0].name=openclaw,vaults[0].repoUrl=x,vaults[0].repackInterval=30m' | grep -c 'PRUNE_EXPIRE')" = 0
fi
```

Do not report a pass without having run the structural checks in this session. The Helm render itself is verified operator-side via `make helm-publish` (runs `helm lint helm/` and `helm template smoke helm/`); see `docs/verifying-specs.md` for the Rung classification of a StatefulSet template change.
</verification>
