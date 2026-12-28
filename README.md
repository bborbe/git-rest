# git-rest

[![Go Reference](https://pkg.go.dev/badge/github.com/bborbe/git-rest.svg)](https://pkg.go.dev/github.com/bborbe/git-rest)
[![CI](https://github.com/bborbe/git-rest/actions/workflows/ci.yml/badge.svg)](https://github.com/bborbe/git-rest/actions/workflows/ci.yml)
[![Go Report Card](https://goreportcard.com/badge/github.com/bborbe/git-rest)](https://goreportcard.com/report/github.com/bborbe/git-rest)
[![Ask DeepWiki](https://deepwiki.com/badge.svg)](https://deepwiki.com/bborbe/git-rest)

Lightweight REST API server for reading and writing files in a git repository. A write is written and staged; a background flusher commits and pushes a burst of writes as one commit, and a periodic pull keeps the local clone in sync.

## Where this fits in the bigger picture

This service is the **vault writer** in the bborbe task / agent pipeline. [agent](https://github.com/bborbe/agent)'s `task/controller` calls git-rest over HTTP to create / update / delete the markdown task files that materialize Kafka `task.CreateCommand` events into an Obsidian vault git remote.

git-rest itself knows nothing about tasks, vaults, or Kafka — it's a generic HTTP-over-git CRUD service. Any consumer wanting an HTTP write-path into a git repo can use it.

End-to-end overview: [From Vault Task to Agent and Back](https://github.com/bborbe/agent/blob/master/docs/task-to-agent-and-back.md).

## Use Cases

- Expose a git repo to non-git clients (HTTP-only consumers, agents, K8s pods)
- Serve a vault/wiki/notes repo over HTTP without a database or web app
- Multi-instance deploys: one git-rest per repo, sharing nothing but the remote

## Features

- File CRUD over HTTP — `GET`, `POST`, `DELETE` on `/api/v1/files/{path}`
- Claim refs under `refs/claims/` over HTTP — `GET /api/v1/refs`, `PUT` and `DELETE` on `/api/v1/refs/claims/{key}` with an origin-enforced compare-and-swap lease (a lost race is `409` and must not be retried)
- Task-file lock endpoints under `/api/v1/locks/{path}` — take (`POST`), release (`DELETE`) and read (`GET`), off by default (`--lock-enabled=false`)
- Glob-based file listing
- Auto-clone on startup if `--git-remote-url` is set and `--repo` is empty
- Auto-init local-only repos when no remote URL is configured
- Periodic `git pull` to stay in sync with the remote
- Coalesced writes — `git add + commit + push` runs in a background flusher once per window (default 30s quiet, 120s ceiling), not inside the request; deletes stay synchronous
- Optional SSH key + git author config
- Health and readiness endpoints (readiness reflects whether the served repository path is readable)
- Prometheus metrics on `/metrics`

## Quick Start

```bash
# local repo, no remote (file CRUD only)
git-rest --repo /tmp/my-repo --listen :8080

# remote repo, auto-clone over SSH
git-rest \
  --repo /data \
  --listen :8080 \
  --git-remote-url git@github.com:owner/repo.git \
  --git-ssh-key /ssh/id_ed25519 \
  --git-user-name git-rest \
  --git-user-email git-rest@example.com \
  --pull-interval 30s
```

## Configuration

All flags can be set as environment variables.

| Flag | Env Var | Required | Default | Description |
|------|---------|----------|---------|-------------|
| `--listen` | `LISTEN` | yes | `:9090` | HTTP listen address |
| `--repo` | `REPO` | yes | — | Path to git repository on disk |
| `--pull-interval` | `PULL_INTERVAL` | no | `30s` | Periodic `git pull` interval |
| `--gc-interval` | `GC_INTERVAL` | no | `24h` | How often git-rest runs `git gc`. git's own auto-maintenance is disabled at startup, so this is the only gc; `0` disables it |
| `--repack-interval` | `REPACK_INTERVAL` | no | `0` | How often git-rest runs `git repack -d` to pack loose objects into a new pack and delete the loose copies; `0` disables it. Each repack also prunes unreachable loose objects older than `--prune-expire`; the daily `git gc` still consolidates packs |
| `--prune-expire` | `PRUNE_EXPIRE` | no | `15m` | How old unreachable loose objects must be before the scheduled repack prunes them with `git prune --expire=<seconds>.seconds.ago`; must be at least 1s when `--repack-interval` is enabled (sub-second would floor to `--expire=0.seconds.ago`). Runs only with the repack loop |
| `--write-coalesce` | `WRITE_COALESCE` | no | `true` | Coalesce file writes into one commit and one push per window |
| `--write-coalesce-delay` | `WRITE_COALESCE_DELAY` | no | `30s` | Flush after the pending set has been quiet this long |
| `--write-coalesce-max-delay` | `WRITE_COALESCE_MAX_DELAY` | no | `120s` | Flush when the oldest pending write is this old |
| `--lock-enabled` | `LOCK_ENABLED` | no | `false` | Enable the task-file lock endpoints and lock code path; `false` answers `404` on `/api/v1/locks/*` |
| `--lock-fetch-timeout` | `LOCK_FETCH_TIMEOUT` | no | `5s` | Timeout for the lock path's fetch of the served branch |
| `--cluster` | `CLUSTER` | no | `unknown` | Cluster label for the push and lock-attempt metrics |
| `--git-remote-url` | `GIT_REMOTE_URL` | no | — | Remote URL to clone on startup (omit for local-only) |
| `--git-ssh-key` | `GIT_SSH_KEY` | no | — | Path to SSH private key for git operations |
| `--git-user-name` | `GIT_USER_NAME` | no | — | Git author name for commits |
| `--git-user-email` | `GIT_USER_EMAIL` | no | — | Git author email for commits |
| `--sentry-dsn` | `SENTRY_DSN` | no | — | Sentry DSN for error reporting |
| `--sentry-proxy` | `SENTRY_PROXY` | no | — | HTTP proxy for Sentry |

Build metadata (set via build flags):

| Flag | Env Var | Default |
|------|---------|---------|
| `--build-git-version` | `BUILD_GIT_VERSION` | `dev` |
| `--build-git-commit` | `BUILD_GIT_COMMIT` | `none` |
| `--build-date` | `BUILD_DATE` | — |

## Bootstrap Modes

git-rest decides what to do at startup based on `--git-remote-url` and the state of `--repo`:

| Remote URL | `--repo/.git` exists | Action |
|-----------|---------------------|--------|
| set | no | `git clone` into `--repo` |
| set | yes | use existing repo, periodic pull |
| empty | no | `git init` empty repo, no push/pull |
| empty | yes | use existing repo, no push/pull |

Local-only mode (no remote) skips all push/pull operations — useful for testing or single-node deployments.

## Documentation

- [API Reference](docs/api.md) — full endpoint reference with curl examples
- [Deployment Guide](docs/deployment.md) — Kubernetes + standalone setup
- [Definition of Done](docs/dod.md) — internal release criteria

## License

BSD-2-Clause
