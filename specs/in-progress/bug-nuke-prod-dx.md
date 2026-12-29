---
status: approved
approved: 2026-12-29T13:32:29.826360528Z
kind: bug
---

## Summary

Sentry issue `NUKE-PROD-DX` is a real bug in `bborbe/git-rest` at `bborbe/git-rest/main.go:83`, filed automatically by the sentry-fix-agent from the High/High real bug deep verdict — that verdict is the approval gate, so this spec is approved rather than drafted.

## Problem

bborbe/git-rest binary-level test subprocesses (checkPruneExpireZeroRejected etc.) run the real binary with --repack-interval=30m --prune-expire=0 without scrubbing the environment, so the child inherits SENTRY_DSN and reports the intentional application.validate rejection at main.go:83 to Sentry.

## Reproduction

The implicated source location from the deep verdict is `bborbe/git-rest/main.go:83` in `bborbe/git-rest` (resolution rule: `resolved from frame path bborbe/git-rest/main.go`), Sentry issue `NUKE-PROD-DX`.

## Recommended Fix

Scrub SENTRY_DSN/SENTRY_PROXY from os.Environ() for every test subprocess in bborbe/git-rest/main_test.go (shared sanitizedEnv() helper plus a regression assertion); optionally skip Sentry reporting when SENTRY_DSN is empty. No production config change needed.
