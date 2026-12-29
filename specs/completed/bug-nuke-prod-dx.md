---
status: completed
approved: "2026-12-29T07:14:46.589742848Z"
generating: "2026-12-29T07:16:26Z"
prompted: "2026-12-29T07:24:32Z"
verifying: "2026-12-29T07:53:12Z"
completed: "2026-12-29T07:53:19Z"
task: dd13ec64-4d6d-5709-ba51-601cc391cfa9
---

## Summary

Sentry issue `NUKE-PROD-DX` is a real bug in `bborbe/git-rest` at `main.go:83`, filed automatically by the sentry-fix-agent from the High/High real bug deep verdict — that verdict is the approval gate, so this spec is approved rather than drafted.

## Problem

bborbe/git-rest main.go:81-88 validate rejects PruneExpire < 1s when RepackInterval > 0, while the git-rest chart 0.1.10 renders REPACK_INTERVAL from nuke values-dev.yaml and never PRUNE_EXPIRE, so PruneExpire evaluates to 0s and startup fails before the HTTP server starts.

## Reproduction

The implicated source location from the deep verdict is `main.go:83` in `bborbe/git-rest` (resolution rule: `resolved from frame path main.go`), Sentry issue `NUKE-PROD-DX`.

## Recommended Fix

Add a pruneExpire chart value rendered as PRUNE_EXPIRE (or revert the dev pin / remove repackInterval as a stopgap), verify the 15m flag default is honored when PRUNE_EXPIRE is unset, and add bborbe/git-rest to the nuke-prod candidate list.
