---
status: completed
summary: Cancelled git commands now kill their whole process group, so the ssh transport no longer outlives the pull deadline
execution_id: git-rest-ssh-deadline-exec-111-ssh-grandchild-survives-pull-deadline
dark-factory-version: v0.201.3
created: "2026-12-10T09:50:00Z"
queued: "2026-12-10T08:46:35Z"
started: "2026-12-10T09:20:39Z"
completed: "2026-12-10T09:28:58Z"
---

# Kill the git process group so an expired pull cannot leak its ssh transport

<summary>
- A git command started with a deadline is killed when the deadline expires, but only the direct `git` child dies.
- git spawns the ssh transport as its own grandchild, and nothing signals it, so the ssh session — and the server-side upload-pack/pack-objects chain it drives — stays alive.
- Every pull that times out therefore leaks one SSH transport, and a 30-second pull loop accumulates them until the remote's `upload-pack`/`pack-objects` chain exhausts the server's memory.
- Each git command now runs in its own process group, and cancelling it kills the whole group.
- A timed-out pull therefore releases its ssh transport along with the git process.
- Existing git behaviour, the mutex serialisation and the flush deadline are unchanged.
</summary>

<objective>
Make a cancelled git command tear down its entire process group, so that the `ssh` transport git spawns from `GIT_SSH_COMMAND` dies with it instead of surviving the pull deadline and leaking a server-side upload-pack/pack-objects chain per expired pull.
</objective>

<context>
Read `README.md` and `docs/dod.md` for project conventions.

All network-touching git commands in this repo go through six helpers in `pkg/git/git.go`:
`runCmd`, `runCmdOutput`, `runCmdInput`, `runCmdRaw`, `runCmdEnv`, `runCmdOutputEnv`.
Each builds its command with `exec.CommandContext(ctx, "git", args...)`, then sets `cmd.Dir = dir` and `cmd.WaitDelay = gitWaitDelay`.
The other git exec sites — `runGitAdd`/`runGitOutput` in `pkg/git/yaml_merge_resolver.go`, `check-ref-format` in `pkg/git/claim_refs.go`, `git add` in `pkg/git/conflict_resolver.go`, and `runGitCmd` in `main.go` — run local-only commands and spawn no ssh, so they need no change.

This prompt deliberately carries no `spec:` field: no spec owns this change (`021-flush-timeout-isolation` owns the flush deadline, not process teardown).

The per-pull deadline is `context.WithTimeout` in `pkg/puller/puller.go` (`runOnce`). When it expires, `exec.CommandContext` kills the direct `git` process. The problem is that git does not exec the transport — it spawns it. With `GIT_SSH_COMMAND` (set in the four `runCmd*` helpers when `sshKeyPath` is non-empty, and supplied via `g.childEnv` in the two `*Env` helpers), that transport is an `ssh` process that is a *grandchild* of the Go process. Killing only `git` leaves `ssh` — and the remote `upload-pack`/`pack-objects` it is piping — running.

`gitWaitDelay` (`2 * time.Second`) bounds how long `Wait` blocks on an orphaned child holding the output pipe. It does not kill the orphan.
</context>

<requirements>
1. Add a small helper in `pkg/git/git.go` that configures a command to run in its own process group and to kill that whole group when its context is cancelled. Suggested shape (adapt to project style):
   - set `cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}`
   - set `cmd.Cancel = func() error { ... syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) ... }`
   - guard `cmd.Process == nil || cmd.Process.Pid <= 0` before calling `syscall.Kill` — `kill(0, SIGKILL)` would signal the caller's own process group, so never pass a non-positive pid
   - map a `syscall.ESRCH` result to `os.ErrProcessDone` so a process that already exited is not reported as a cancellation failure
   Add the `syscall` import; `os` is already imported.
2. Call the helper at **all six** exec sites in `pkg/git/git.go`: `runCmd`, `runCmdOutput`, `runCmdInput`, `runCmdRaw`, `runCmdEnv`, `runCmdOutputEnv` — immediately after the `cmd.WaitDelay = gitWaitDelay` line in each. Do not change any other behaviour of these helpers (env, stdio, error wrapping).
3. Do not touch the `g.mu` serialisation or the flush-deadline logic. `specs/in-progress/021-flush-timeout-isolation.md` owns that area; this change is confined to process teardown.
4. Add an internal test in `package git` (see `pkg/git/claim_refs_internal_test.go` for the plain `testing` style and `pkg/git/resolve_conflict_merge_test.go` for a real-git temp-repo internal test — package-internal plain `testing`, not the Ginkgo external suite, because the test needs `t.Setenv` and direct `(*git).runCmd` access) at `pkg/git/ssh_group_internal_test.go` that proves the grandchild dies:
   - create a temp repo (`git init`, set a local `user.email`/`user.name`, commit one file) and add remote `ssh://example.invalid/repo.git` — the host never resolves because the fake transport hangs first
   - write a small `#!/bin/sh` script that records its own pid to a file and then `exec sleep 300` (this script *is* the ssh transport); make it executable (`chmod 0755`)
   - point `GIT_SSH_COMMAND` at that script for the test process (`t.Setenv`), so the no-key code path inherits it
   - call the unexported method `(*git).runCmd` (or `runCmdOutput`) on a zero-value `g := &git{}` — so `sshKeyPath` is empty and `GIT_SSH_COMMAND` is inherited — with a short context (about 1 s) on `git push origin HEAD`
   - poll for the pid file to appear (short timeout); if it never appears, fail the test — a missing pid must never count as a pass
   - assert the pid recorded by the script is dead afterwards: accept either `syscall.Kill(pid, 0)` returning ESRCH (process reaped) or `/proc/<pid>/stat` reporting state `Z` (killed but not yet reaped by PID1); poll briefly. The timing of the return is **not** the discriminator — `WaitDelay` bounds it on the current tree too; the pid check is what fails before the fix and passes after.
   Write the test first, run it (expect failure on the current tree), then wire the helper in and re-run (expect pass). The test must fail before the fix and pass after.
5. Add one `## Unreleased` entry to `CHANGELOG.md` — the file currently starts at `## v0.48.0`, so create the `## Unreleased` section at the top if it is absent — with a `fix:` bullet stating that a cancelled git command now kills its whole process group so the `ssh` transport no longer outlives the pull deadline.
6. Before finishing, re-run `ROOTDIR=/workspace make precommit` and confirm it passes; walk each acceptance criterion above against the change.
</requirements>

<constraints>
- Do NOT commit — dark-factory handles git.
- Existing tests must still pass.
- Errors are wrapped with `github.com/bborbe/errors` — never `fmt.Errorf`.
- Logging in new code uses `log/slog`; do not add `fmt.Print*`.
- Do not run `go mod vendor`; the repo does not commit `vendor/`.
- Repo-relative paths only in this prompt.
</constraints>

<verification>
Run `ROOTDIR=/workspace make precommit` — must pass.
</verification>
