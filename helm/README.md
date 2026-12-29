# git-rest Helm chart

Deploys one [git-rest](https://github.com/bborbe/git-rest) instance per entry in
`vaults` — each syncs a git repository into the cluster and serves it over
REST/HTTP with a background puller (fetch + rebase) and optional write mode. Used
to host Obsidian vaults in-cluster as `vault-obsidian-<name>`, consumed by the
agent-task-controller and other services.

Per vault the chart renders:

- **StatefulSet** — git checkout on a `ReadWriteOnce` PVC (`/data`), the git-rest
  binary, `startupProbe` `/healthz`, liveness `/healthz` + readiness `/readiness`, ssh key mounted at `/ssh`.
- **Service** — `:9090` (http + admin).
- **Secret** *(optional)* — only when the vault inlines `secret:` and sets no
  `existingSecret`; keys `ssh-key`, `gateway-secret`, `sentry-dsn`.
- **Alert CRs** *(optional, `alerts.enabled`)* — quant `monitoring.benjamin-borbe.de/v1`
  Alerts: pull-failing, rebase-conflict, puller-silent, quarantine-backlog,
  bulk-ref-delete.

## Install

```bash
helm install git-rest oci://registry-1.docker.io/bborbe/git-rest --version 0.1.4 \
  --namespace <ns> --values my-values.yaml
```

Minimal `my-values.yaml`:

```yaml
vaults:
  - name: openclaw
    repoUrl: git@github.com:bborbe/obsidian-openclaw.git
    writeMode: true                          # false/omitted = read-only (puller only)
    secret:                                  # generic cluster: chart creates the Secret
      sshKey: |-
        -----BEGIN OPENSSH PRIVATE KEY-----
        ...
      gatewaySecret: "change-me"
    storage:
      size: 1Gi
      storageClassName: standard
```

## Secrets — `existingSecret` vs inline

- **`existingSecret: <name>`** — reference a Secret you already manage (keys
  `ssh-key`, `gateway-secret`, `sentry-dsn`). Nothing is created. This is how
  **quant** consumes it (teamvault-rendered `vault-obsidian-<name>` Secrets).
- **inline `secret: {sshKey, gatewaySecret, sentryDsn?}`** — the chart creates the
  Secret. For generic clusters without an external secret manager.

## Values

| Key | Default | Notes |
|---|---|---|
| `image.registry` / `image.repository` / `image.tag` | `docker.io` / `bborbe/git-rest` / `""` (→ appVersion) | image ref |
| `image.pullPolicy` | `Always` | puller keeps mutable tags fresh; use `IfNotPresent` for pinned semver |
| `image.pullSecrets` | `[]` | private registry pull secrets |
| `logLevel` | `"2"` | glog `-v` level |
| `cluster` | `""` | `CLUSTER` env — cluster label for the push and lock-attempt metrics. Empty omits the variable (git-rest default `unknown`) |
| `pullInterval` | `"30s"` | puller fetch+rebase interval |
| `pullTimeout` | `"60s"` | `PULL_TIMEOUT` — per-pull timeout. A quoted duration string; `"0s"` disables. Overridable per vault with `vaults[].pullTimeout` |
| `flushTimeout` | `"10m"` | `FLUSH_TIMEOUT` — budget for the pre-pull flush, independent of `pullTimeout` (the retry fetch after a rejected push can take minutes). Overridable per vault with `vaults[].flushTimeout` |
| `startupProbe.initialDelaySeconds` / `.periodSeconds` / `.timeoutSeconds` / `.failureThreshold` | `10` / `10` / `5` / `30` | budget for the **initial clone** (10 + 30×10 ≈ 5 min). Raise `failureThreshold` for a large repo — a vault repo runs to hundreds of MB and a slow first clone is killed mid-way, leaving a partial `.git` that `cloneIfNeeded` then accepts, so the pod reports Ready while serving an empty tree |
| `sentry.proxy` | `""` | `SENTRY_PROXY` URL |
| `affinity` | `{}` | node affinity for every vault STS |
| `podSecurityContext` / `securityContext` | `{}` | overridable; empty by default |
| `resources` | 20m/50Mi → 500m/256Mi | per-vault container resources |
| `keel.enabled` | `false` | keel registry-poll auto-redeploy |
| `alerts.enabled` | `false` | quant Alert CRs (needs the CRD) |
| `vaults[]` | `[]` | `{name, repoUrl, writeMode?, lockEnabled?, quarantineBacklogThreshold?, pullTimeout?, flushTimeout?, repackInterval?, pruneExpire?, existingSecret? \| secret{}, storage{size,storageClassName}, vaultApi?}` |
| `vaults[].lockEnabled` | `false` | renders `LOCK_ENABLED=true` for this vault only; default off renders no env (git-rest default false) |
| `vaults[].pullTimeout` | `""` (top-level `pullTimeout`) | per-vault override of `PULL_TIMEOUT`; a quoted duration string, e.g. `"120s"` |
| `vaults[].flushTimeout` | `""` (top-level `flushTimeout`) | per-vault override of `FLUSH_TIMEOUT`; a quoted duration string, e.g. `"20m"` |
| `vaults[].repackInterval` | `""` (off) | renders `REPACK_INTERVAL` for this vault only when set; a quoted duration string, e.g. `"30m"`. Unset renders no env var and git-rest's default `0` disables the loop. No top-level default |
| `vaults[].pruneExpire` | `""` (git-rest default `15m`) | renders `PRUNE_EXPIRE` for this vault only when set; a quoted duration string, e.g. `"30m"`. Unset renders no env var and git-rest's default `15m` applies. No top-level default |
| `vaults[].quarantineBacklogThreshold` | `0` | quarantined files a vault tolerates before the `quarantine-backlog-warning` alert fires. Default `0` alerts on any quarantined file; raise it to tolerate a known by-design backlog. `0` is indistinguishable from unset because Helm's `default` treats `0` as empty, so the default must stay `0` |
| `vaults[].vaultApi.url` | `""` (off) | vault-api base URL, e.g. `http://vault-api-personal:9090`. Set it on a vault-write instance to resolve pull conflicts through vault-api's merge rules; empty keeps the YAML-only resolver |

## vault-api merge resolver (`vaults[].vaultApi.url`)

On a `writeMode: true` vault, setting `vaultApi.url` makes git-rest post each
conflicted path's three sides to vault-api's `POST /api/v1/merge` and stage the
returned bytes; every decline falls back to the YAML resolver for that path. The
chart also sets `VAULT_API_SECRET` from the vault's own `gateway-secret` key
(`existingSecret` or inline), because vault-api refuses a merge unless its
`GATEWAY_SECRET` matches — the URL and the credential that must match it are
therefore declared together, and the value never appears in the values file.

The URL is per vault, not derived: the chart cannot know which `vault-api-<name>`
Service exists on a given cluster, and a wrong guess would make every conflict
log a failed request before falling back.

## License

BSD — see the [LICENSE](../LICENSE) at the repo root.
