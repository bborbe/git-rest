---
status: completed
summary: Added a top-level and per-vault pullTimeout chart value rendering the PULL_TIMEOUT env (default 60s), updated the values table, deployment guide and changelog, and bumped the chart to 0.1.7
execution_id: git-rest-pull-timeout-exec-113-pull-timeout-chart-value
dark-factory-version: v0.201.3
created: "2026-12-16T13:49:17Z"
queued: "2026-12-16T13:56:47Z"
started: "2026-12-16T14:06:44Z"
completed: "2026-12-16T14:09:11Z"
---

# Add a pullTimeout chart value that renders PULL_TIMEOUT

<summary>
- The chart renders a `PULL_TIMEOUT` env from a new `pullTimeout` value.
- The default is `60s`, matching git-rest's own default, so every vault that sets nothing keeps today's exact behaviour.
- A vault can override the value per vault, so one large repository can get a longer budget without changing the others.
- The pre-pull flush budget is one third of the pull timeout, so raising it raises the time a push gets before it is killed.
- The values table, the deployment guide and the changelog describe the value, and the chart version is bumped by one patch.
- No other rendered env, probe, resource or alert changes.
</summary>

<objective>
Make the per-pull timeout configurable from the chart so an operator can raise the flush budget for a repository whose push or fetch needs longer than the 20 s a 60 s pull timeout gives (`flush_deadline = pull_start + pullTimeout/3`), instead of patching the StatefulSet's env by hand. Today the chart renders no `PULL_TIMEOUT` env, so every instance runs on the binary's 60 s default and a push that takes longer than 20 s is killed at the flush deadline.
</objective>

<context>
Read `docs/dod.md` for the project's Definition of Done, then read these before changing anything.

- `helm/values.yaml` — top-level values (`logLevel`, `pullInterval: "30s"`, `startupProbe`, ...) and `vaults: []` with its commented example of per-vault keys.
- `helm/templates/statefulset.yaml` — inside `{{- range $vault := .Values.vaults }}`, the container `env:` list renders `PULL_INTERVAL` as `- name: PULL_INTERVAL` / `value: {{ $.Values.pullInterval | quote }}`. Per-vault keys are read from `$vault.<key>` (e.g. `{{- if $vault.writeMode }}`).
- `main.go` — the `application` struct declares `PullTimeout libtime.Duration` with `arg:"pull-timeout" env:"PULL_TIMEOUT" usage:"per-pull timeout; subprocess is aborted if it exceeds this duration (0 = no timeout)" default:"60s"`. The env value is parsed as a Go duration, so an empty string fails startup — the chart must always render a valid duration.
- `docs/deployment.md` — the "StatefulSet essentials" example env list (has `PULL_INTERVAL`) and the "Write coalescing" paragraph (names `--pull-timeout` and the one-third flush budget).
- `helm/README.md` — the Values table documents `pullInterval` and the per-vault keys.
- `helm/Chart.yaml` — `version: 0.1.6`.

Coding guides (in-container paths):

- `/home/node/.claude/plugins/marketplaces/coding/docs/changelog-guide.md` — `## Unreleased` heading and `feat:` prefix rules.
</context>

<requirements>

## 1. The chart value (`helm/values.yaml`)

1.1 Add a top-level `pullTimeout: "60s"` beside `pullInterval`, with a comment that states: it is passed to git-rest as `PULL_TIMEOUT`; the default `60s` matches git-rest's own default; the pre-pull flush budget is one third of it (`flush_deadline = pull_start + pullTimeout/3`), so a push that needs longer than 20 s at the default is killed; a vault may override it with `vaults[].pullTimeout`. State that the value is a quoted duration string and that disabling requires `"0s"` — an unquoted numeric `0` is indistinguishable from unset because Helm's `default` treats `0` as empty (the same caveat the `quarantineBacklogThreshold` comment below documents).

1.2 Add `pullTimeout` to the commented `vaults` example (in the same commented style as the neighbouring per-vault keys), stating it overrides the top-level value for that vault. Use a non-default example value such as `#       pullTimeout: "120s"` so the commented example does not match the top-level default assertion.

## 2. Render the env (`helm/templates/statefulset.yaml`)

2.1 In the container `env:` list, directly after the `PULL_INTERVAL` entry, add:

```yaml
            - name: PULL_TIMEOUT
              value: {{ default (default "60s" $.Values.pullTimeout) $vault.pullTimeout | quote }}
```

The inner `default "60s" $.Values.pullTimeout` falls back to the literal `60s` when the top-level key is absent — the same `helm upgrade --reuse-values` case the `startupProbe` block handles with `$sp := $.Values.startupProbe | default dict` (see the comment at `helm/templates/statefulset.yaml:118`): a release upgraded with `helm upgrade --reuse-values` keeps the previous coalesced values and does not pick up this chart's new top-level `pullTimeout` key, so `$.Values.pullTimeout` can be nil and an unguarded `default` would render `value: ""`, which git-rest fails to parse and crashes on. The outer `default` then lets a per-vault `pullTimeout` win over the global one. Do not wrap the entry in `with` — the env must always render a valid duration. The value is a quoted duration string (`"60s"`, `"0s"` to disable); Helm's `default` treats an unquoted numeric `0` as empty, so disabling requires a quoted `"0s"`.

2.2 Leave every other env, probe, resource, volume and annotation unchanged.

## 3. Document the value

3.1 `helm/README.md` — add a `pullTimeout` row to the Values table (default `"60s"`, meaning `PULL_TIMEOUT`; the flush budget is one third of it; a quoted duration string, `"0s"` to disable; per-vault override `vaults[].pullTimeout`), add `pullTimeout?` to the `vaults[]` row, and add a `vaults[].pullTimeout` row.

3.2 `docs/deployment.md` — add `PULL_TIMEOUT` (`value: '60s'`) to the "StatefulSet essentials" example env list beside `PULL_INTERVAL`, and in the "Write coalescing" paragraph name the chart value `pullTimeout` / `PULL_TIMEOUT` beside the existing `--pull-timeout` mention.

## 4. Changelog (`CHANGELOG.md`)

4.1 Insert a `## Unreleased` section above the current top released section (after the SemVer preamble), unless one already exists, with exactly one bullet:

```
- feat: add a pullTimeout chart value that renders the PULL_TIMEOUT env, defaulting to git-rest's 60s and overridable per vault
```

Do not touch a released section.

## 5. Bump the chart version (`helm/Chart.yaml`)

5.1 Bump `version:` by one patch (`0.1.6` → `0.1.7`). Change nothing else in the file. If the file already carries a newer version when you read it, bump by one patch from that value — never lower it.
</requirements>

<constraints>
- Change only the chart, its docs and the changelog: `helm/values.yaml`, `helm/templates/statefulset.yaml`, `helm/README.md`, `docs/deployment.md`, `helm/Chart.yaml`, `CHANGELOG.md`. No Go code, no mocks, no tests.
- The default is `"60s"`, matching git-rest's own `PULL_TIMEOUT` default, so an unconfigured vault renders the same effective timeout as today.
- The env is always rendered; the value is a Go duration string and must never be empty.
- Per-vault `vaults[].pullTimeout` wins over the top-level `pullTimeout`; no other per-vault behaviour changes.
- Do not touch `bborbe/nuke`; setting `pullTimeout` for a cluster is a separate values change in that repo.
- Do not commit or push; the daemon owns the commit.
- There is no repo-root `CLAUDE.md` in this worktree (`.gitignore` lists `/CLAUDE.md`). The project conventions are restated in these constraints.
</constraints>

<verification>
Run from the repo root inside the container. `helm` is not installed in this image, so no render runs here — the change is verified structurally against the exact lines the render is built from.

- `make test` — the Go suite passes (chart-only change; guards that nothing else regressed).
- `make precommit` — format, generate, lint and test all clean.
- `test "$(grep -c '^pullTimeout: "60s"$' helm/values.yaml)" = 1` — exits 0 only when the top-level default line is present exactly once.
- `test "$(grep -cF 'default (default "60s" $.Values.pullTimeout) $vault.pullTimeout | quote' helm/templates/statefulset.yaml)" = 1` — exits 0 only when the guarded expression is present exactly once.
- `test "$(grep -c '^            - name: PULL_TIMEOUT$' helm/templates/statefulset.yaml)" = 1` — exits 0 only when the env entry sits at the 12-space indent, sibling of `PULL_INTERVAL`.
- `test "$(grep -c '^              value: {{ default (default "60s" $.Values.pullTimeout) $vault.pullTimeout | quote }}$' helm/templates/statefulset.yaml)" = 1` — exits 0 only when the value line sits at the 14-space indent.
- `test "$(grep -c '^            - name: PULL_TIMEOUT$' helm/templates/statefulset.yaml)" = 1` — exits 0 only when the env appears exactly once.
- `test "$(grep -c '^            - name: PULL_INTERVAL$' helm/templates/statefulset.yaml)" = 1` — exits 0 only when the existing env is unchanged.
- `test "$(grep -cF 'version: 0.1.7' helm/Chart.yaml)" = 1` — exits 0 only when the chart version is bumped to the exact new version. (If requirement 5.1's second sentence applied, substitute the resulting version; the assertion must name the exact new version, never a bare `version:` match.)
- `test "$(grep -cF 'pullTimeout' helm/README.md)" -ge 3` — exits 0 only when the Values row, the `vaults[]` row and the `vaults[].pullTimeout` row are present.
- `test "$(grep -cF 'PULL_TIMEOUT' docs/deployment.md)" -ge 1` — exits 0 only when the deployment guide documents the env.
- `test "$(awk '/^## /{sec=$0} /pullTimeout/{print "sits under: " sec}' CHANGELOG.md)" = "sits under: ## Unreleased"` — exits 0 only when the bullet sits under `## Unreleased` and appears exactly once.

The Helm render itself is verified operator-side via `make helm-publish` (runs `helm lint helm/` and `helm template smoke helm/`); the container cannot run it. See `docs/verifying-specs.md` for the rung classification of a StatefulSet template change.

All must exit 0. Do not report a pass without having run them in this session.
</verification>
