---
status: completed
summary: Made the quarantine-backlog alert threshold a per-vault chart value defaulting to 0, documented it, bumped the chart to 0.1.6, and added the changelog entry.
execution_id: git-rest-alert-threshold-exec-110-quarantine-backlog-threshold
dark-factory-version: v0.198.17
created: "2026-11-28T21:28:25Z"
queued: "2026-11-28T21:28:25Z"
started: "2026-11-28T21:37:39Z"
completed: "2026-11-28T21:39:53Z"
---

# Make the quarantine-backlog alert threshold per-vault

<summary>
- A vault can declare how many quarantined files it tolerates before the backlog alert fires.
- The value defaults to 0, so every vault that declares nothing keeps today's exact behaviour.
- A vault whose design legitimately holds one conflicted file can set the threshold to 1 and stop a permanent warning.
- The alert's description states the threshold, so an operator reading the firing alert knows what number it crossed.
- No other alert in the chart changes.
- The rendered expression for an unconfigured vault is byte-identical to today's.
</summary>

<objective>
Stop a correct system producing a permanently firing warning. The quarantine-backlog alert fires on `> 0`, so a vault that legitimately rests at one conflicted file — which `vault-obsidian-openclaw` does, because two deliberate and tested behaviours (git-rest sorting frontmatter, vault-api preserving key order) make a merge between two replicas quarantine rather than resolve — can never clear the alert. A per-vault threshold lets that vault tolerate its by-design file while every other vault keeps firing on the first quarantine. **Default 0 keeps `specs/in-progress/013-quarantine-nesting-and-drain.md` Desired Behavior 7 (the alert fires once the gauge is above zero) and AC 12 (the description names the resolution path and states the 1h window) satisfied — no vault sets a non-zero threshold in this prompt. Do not edit that spec from this prompt.**
</objective>

<context>
Read `docs/dod.md` for the project's Definition of Done, then read these before changing anything.

- `helm/templates/alerts.yaml` — one `Alert` object per alert, inside `{{- range $vault := .Values.vaults }}` with `$name := include "git-rest.vaultName" (dict "name" $vault.name)` and `$camel := $vault.name | title`. The rule to change is the `quarantine-backlog-warning` block (around line 60). Its expression today is exactly:
  `git_rest_quarantined_backlog{app="{{ $name }}"} > 0`
  with `for: 1h` and `labels.severity: warning`.
- `helm/values.yaml` — `vaults: []` with a commented example showing the per-vault keys (`name`, `writeMode`, and the vault-api resolver keys). The new key belongs in that example, in the same commented style.
- `helm/README.md` — check whether it documents the per-vault keys; if it does, add the new key there too.

Coding guides (in-container paths):

- `/home/node/.claude/plugins/marketplaces/coding/docs/changelog-guide.md` — `## Unreleased` heading and `feat:` prefix rules.
- `/home/node/.claude/plugins/marketplaces/coding/docs/k8s-manifest-guide.md` — manifest conventions for the CR-shaped Alert objects.
</context>

<constraints>
- Change **only** the `quarantine-backlog-warning` alert. Every other `Alert` object in `helm/templates/alerts.yaml` must render byte-identically.
- **The default is 0, not 1.** The key names the number of quarantined files a vault tolerates, and the expression compares with `>`; a default of 0 therefore reproduces today's `> 0` exactly. A default of 1 would silently change every vault's rule.
- The key is per-vault, inside the existing `range $vault := .Values.vaults` loop. Do not add a top-level value and do not add an `eq $name "…"` special case.
- Do not touch `bborbe/nuke`; setting the openclaw threshold is a separate values change in that repo.
- Do not commit or push; the daemon owns the commit.
</constraints>

<requirements>

## 1. Per-vault threshold in the chart (`helm/templates/alerts.yaml`)

1.1 Replace the quarantine expression so it reads the vault's own threshold, defaulting to 0:

```yaml
  expression: |-
    git_rest_quarantined_backlog{app="{{ $name }}"} > {{ $vault.quarantineBacklogThreshold | default 0 }}
```

1.2 Update that alert's `annotations.description` so it names the vault's threshold **in addition to** the existing wording. Keep the `1h` window statement ("more than 1h") and the operator guidance (inspect `_conflicts/`, repair or deliberately discard, then remove the file), and add that the alert fires when the backlog exceeds the vault's configured tolerance. Target rendered shape:

```yaml
    description: 'git-rest in {{ $name }} has files sitting in _conflicts/ for more than 1h — the alert fires once the backlog exceeds {{ $vault.quarantineBacklogThreshold | default 0 }} — inspect _conflicts/ in the pod, repair or deliberately discard the file, then remove it so the backlog is counted down'
```

1.3 Leave the alert's `name`, `metadata.name`, `for: 1h` and `labels.severity: warning` unchanged.

## 2. Document the key (`helm/values.yaml`)

2.1 Add `quarantineBacklogThreshold` to the commented per-vault example, in the same style as its neighbours. The comment must state that the default is **0** (the alert fires on any quarantined file) and that raising it tolerates a known by-design backlog.

2.2 `helm/README.md` documents the per-vault keys in its Values table and its `vaults[]` row — add `quarantineBacklogThreshold` to both, with the same default-0 note. State in the comment that the default is 0 and that 0 is indistinguishable from unset because Helm's `default` treats 0 as empty — so the default must stay 0.

2.3 `docs/deployment.md` documents this alert with a fixed rule (search `VaultObsidian<Realm>QuarantineBacklog`). Update that paragraph: the expression is now `> <threshold>` with a per-vault default of 0, **name the key `quarantineBacklogThreshold` literally**, and state that raising it tolerates a known by-design backlog. **Also update the following sentence `the alert clears once the count returns to zero`** to `clears once the count falls to or below the vault's threshold (zero by default)` — otherwise the doc states a clearing condition the new rule no longer has. Leave the rest of the paragraph (gauge semantics, drain steps) intact.

## 3. Template verification (structural — no render in this container)

`helm` is not installed in this image, and the chart ships no render test or golden file (`helm/` holds only `templates/`, `values.yaml`, `README.md`, `Chart.yaml`). Verify the change structurally against the exact lines the render is built from. Do not invent a render test and do not add a Helm dependency.

3.1 `helm/templates/alerts.yaml` contains exactly one line matching:
   `git_rest_quarantined_backlog{app="{{ $name }}"} > {{ $vault.quarantineBacklogThreshold | default 0 }}`

3.2 That expression sits inside the `quarantine-backlog-warning` block, and the other four expressions in the file are unchanged — each must still appear verbatim: `rate(git_rest_git_operation_errors_total{app="{{ $name }}",operation=~"pull|fetch|push|rebase"}[5m]) > 0`, `increase(git_rest_git_operation_errors_total{app="{{ $name }}",operation="rebase",conflict="true"}[10m]) > 0`, `rate(git_rest_git_operation_duration_seconds_count{app="{{ $name }}",operation="pull"}[5m]) == 0`, and `sum by (kubernetes_pod_name) (increase(git_rest_ref_requests_total{app="{{ $name }}",op="delete",result="200"}[5m])) > 100`.

3.3 `grep -c 'kind: Alert' helm/templates/alerts.yaml` prints `5` — one per alert, unchanged from before the change.

## 4. Changelog (`CHANGELOG.md`)

4.1 Insert a `## Unreleased` section above the current top released section, after the SemVer preamble, unless one already exists. Add exactly one bullet:

```
- feat: make the quarantine-backlog alert threshold a per-vault chart value, defaulting to today's behaviour
```

Do not add any other bullet and do not touch a released section.

## 5. Bump the chart version (`helm/Chart.yaml`)

5.1 Bump `version:` by one patch (`0.1.5` → `0.1.6`). Change nothing else in the file. This is load-bearing, not cosmetic: the consumer (`bborbe/nuke` `git-rest/Makefile`) pulls the chart from OCI pinned at `CHART_VERSION`, so republishing under the same version leaves the clusters on the old chart and the new threshold never renders. A human republishes afterwards and bumps `CHART_VERSION` in lockstep.

5.2 If `helm/Chart.yaml` already carries a newer version than `0.1.5` when you read it, bump by one patch from that value instead — never lower it.
</requirements>

<verification>
Run from the repo root inside the container. `helm` is not installed in this image, so no render runs here — the change is verified structurally against the exact lines the render is built from.

- `make test` — the Go suite passes (chart-only change; guards that nothing else regressed).
- `make precommit` — format, generate, lint and test all clean.
- `grep -cF 'git_rest_quarantined_backlog{app="{{ $name }}"} > {{ $vault.quarantineBacklogThreshold | default 0 }}' helm/templates/alerts.yaml` — prints `1`.
- `grep -cF 'git_rest_quarantined_backlog{app="{{ $name }}"} > 0' helm/templates/alerts.yaml` — prints `0`. The old expression must be **gone**, not merely superseded: a replace that adds the new line without removing the old passes every other assertion.
- `grep -cF 'version: 0.1.6' helm/Chart.yaml` — prints `1`. (If requirement 5.2 applied because the file already carried a newer version, substitute the resulting number; the assertion must name the exact new version, never a bare `version:` match.)
- `grep -c 'kind: Alert' helm/templates/alerts.yaml` — prints `5`.
- `grep -cF 'quarantineBacklogThreshold' helm/values.yaml` — at least `1`.
- `grep -cF 'quarantineBacklogThreshold' helm/README.md` — at least `1`.
- `grep -cF 'quarantineBacklogThreshold' docs/deployment.md` — at least `1`.
- `grep -n 'quarantine-backlog alert threshold' CHANGELOG.md` — exactly one line, above the first `## v` heading.

All must exit 0. Do not report a pass without having run them in this session.
</verification>
