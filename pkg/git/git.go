// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package git

import (
	"bytes"
	"context"
	stderrors "errors"
	"fmt"
	"io/fs"
	"log/slog"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/bborbe/errors"
	"github.com/bborbe/run"
	libtime "github.com/bborbe/time"

	"github.com/bborbe/git-rest/pkg/metrics"
)

// SSHKeyPath is the path to an SSH private key used for git operations.
type SSHKeyPath string

// RemoteURL is the URL of a remote git repository.
type RemoteURL string

// ErrNotFound is returned when a requested file does not exist in the repository.
var ErrNotFound = stderrors.New("file not found")

// ErrInvalidPath is returned when the requested path fails validation.
var ErrInvalidPath = stderrors.New("invalid path")

// ErrFileExists is returned when a create-only write targets a path that is
// already occupied. Callers distinguish "already there" (a benign no-op for
// idempotent publishers) from a genuine write failure via errors.Is.
var ErrFileExists = stderrors.New("file already exists")

// ErrMissingFrontmatter is returned when an overwrite of an existing task file
// would replace it with content that has no frontmatter block. The existing
// file is left untouched. Callers detect this via errors.Is.
var ErrMissingFrontmatter = stderrors.New("missing frontmatter")

// ErrRepoUnrecoverable is returned by Pull when the repository is in a state
// that cannot be automatically healed (e.g., git rebase --abort fails, or
// refs/remotes/origin/HEAD is missing for detached-HEAD recovery).
// Callers detect this via errors.Is(err, ErrRepoUnrecoverable).
var ErrRepoUnrecoverable = stderrors.New("repo state unrecoverable")

// ErrConflictResolutionFailed is returned by Pull when the ConflictResolver returns an error.
// The merge is aborted before returning so the repo is left in a clean state.
// Callers detect this via errors.Is(err, ErrConflictResolutionFailed).
var ErrConflictResolutionFailed = stderrors.New("conflict resolution failed")

// Failure category label values emitted on git_rest_resolver_failures_total{category=...}
// from the quarantine path in resolveConflictMerge.
const (
	quarantineFailureUnsafePath = "unsafe_path"
	quarantineFailureIO         = "quarantine_io_failed"
	quarantineFailureNested     = "nested_source"
)

// RebaseConflictError is returned by Pull when git rebase encounters a content conflict.
// The repo is left in its conflicted state for human inspection.
// git rebase --abort is NEVER invoked automatically.
type RebaseConflictError struct {
	Path string // conflicted file path, from "CONFLICT (content): Merge conflict in <path>"
}

func (e *RebaseConflictError) Error() string {
	return "rebase conflict at " + e.Path
}

// parseRebaseConflictPath extracts the first conflicting file path from git rebase output.
// git rebase emits "CONFLICT (content): Merge conflict in <path>" on content conflicts.
// Returns empty string if no conflict line is found (non-conflict failure).
//
//nolint:unused // preserved per spec constraint; called by pullRebaseAndPush
func parseRebaseConflictPath(output string) string {
	const prefix = "Merge conflict in "
	for _, line := range strings.Split(output, "\n") {
		if idx := strings.Index(line, prefix); idx >= 0 {
			return strings.TrimSpace(line[idx+len(prefix):])
		}
	}
	return ""
}

// parseMergeConflictPaths extracts all conflicting file paths from git merge output.
// git merge emits two conflict forms:
//   - "CONFLICT (content): Merge conflict in <path>" for content conflicts;
//   - "CONFLICT (modify/delete): <path> deleted in <ref> and modified in <ref>. ..."
//     for modify/delete conflicts, where either ref order may appear.
//
// Paths are never split on whitespace because they may contain spaces. Returns an
// empty slice if no conflict line of either form is found (non-conflict merge failure).
func parseMergeConflictPaths(output string) []string {
	const contentPrefix = "Merge conflict in "
	const modifyDeletePrefix = "CONFLICT (modify/delete): "
	var paths []string
	seen := make(map[string]bool)
	add := func(path string) {
		if path != "" && !seen[path] {
			paths = append(paths, path)
			seen[path] = true
		}
	}
	for _, line := range strings.Split(output, "\n") {
		if idx := strings.Index(line, contentPrefix); idx >= 0 {
			add(strings.TrimSpace(line[idx+len(contentPrefix):]))
			continue
		}
		idx := strings.Index(line, modifyDeletePrefix)
		if idx < 0 {
			continue
		}
		rest := line[idx+len(modifyDeletePrefix):]
		end := strings.Index(rest, " deleted in ")
		if end < 0 {
			end = strings.Index(rest, " modified in ")
		}
		if end < 0 {
			continue
		}
		add(strings.TrimSpace(rest[:end]))
	}
	return paths
}

// Status represents the current state of the git working tree.
type Status struct {
	// Clean is true when the working tree has no uncommitted changes.
	Clean bool
	// NoPushPending is true when there are no commits ahead of the remote.
	NoPushPending bool
}

// Git abstracts all git shell operations on a local repository.
//
//counterfeiter:generate -o ../../mocks/git.go --fake-name FakeGit . Git
type Git interface {
	WriteFile(ctx context.Context, path string, content []byte) error
	// WriteFileIfAbsent writes content to path only when no file exists there
	// yet. It returns ErrFileExists (via errors.Is) when path is occupied, and
	// performs no repository modification in that case.
	WriteFileIfAbsent(ctx context.Context, path string, content []byte) error
	DeleteFile(ctx context.Context, path string) error
	ReadFile(ctx context.Context, path string) ([]byte, error)
	ListFiles(ctx context.Context, pattern string) ([]string, error)
	Pull(ctx context.Context) error
	Status(ctx context.Context) (Status, error)
	Clone(ctx context.Context, remoteURL RemoteURL) error
	ConfigureUser(ctx context.Context, name string, email string) error
	ConfigurePackMemory(ctx context.Context) error
	// ConfigureMaintenance turns off git's own auto-maintenance in the repository
	// config, so no git command starts a gc on its own. GarbageCollect is then the
	// only thing that runs one.
	ConfigureMaintenance(ctx context.Context) error
	// GarbageCollect runs one `git gc`. It is serialized with Repack on the
	// maintenance mutex (one waits for the other, honouring ctx), and it does not
	// take the operation mutex, so file reads and writes continue while it runs.
	GarbageCollect(ctx context.Context) error
	// LastGarbageCollect returns when GarbageCollect was last started, read from a
	// marker file inside .git so the schedule survives a restart. A repository
	// with no marker gets one stamped now: its first gc is then one full interval
	// away rather than at startup.
	LastGarbageCollect(ctx context.Context) (time.Time, error)
	// Repack runs one `git repack -d` and then one `git prune` for unreachable
	// loose objects older than the configured prune expiry. It is serialized with
	// GarbageCollect on the maintenance mutex (one waits for the other, honouring
	// ctx), holding the lock across both git repack -d and git prune, and it does
	// not take the operation mutex, so reads and writes continue while it runs.
	Repack(ctx context.Context) error
	// LastRepack returns when Repack was last started, read from a marker file
	// inside .git so the schedule survives a restart. A repository with no
	// marker gets one stamped now: its first repack is then one full interval
	// away rather than at startup.
	LastRepack(ctx context.Context) (time.Time, error)
	// ConfigureClaimMirror configures the clone's origin fetch to carry the claim
	// namespace into refs/claim-mirror/* and enables remote.origin.prune. It is
	// idempotent and must never abort startup on failure.
	ConfigureClaimMirror(ctx context.Context) error
	Init(ctx context.Context) error
	// ListClaimRefs returns the claim refs under refs/<prefix>. A fresh local
	// claim mirror answers without touching the network; a stale, absent,
	// unconfigured or object-missing mirror falls back to the live origin path.
	// The response contract is identical on both paths.
	ListClaimRefs(ctx context.Context, prefix string) ([]ClaimRef, error)
	// PutClaimRef creates or renews refs/<key> with the origin's compare-and-swap.
	// It returns the new commit sha. A lease mismatch returns ErrRefConflict.
	PutClaimRef(ctx context.Context, key string, request ClaimRefRequest) (string, error)
	// DeleteClaimRef deletes refs/<key> with the origin's compare-and-swap.
	// A lease mismatch or an absent ref returns ErrRefConflict.
	DeleteClaimRef(ctx context.Context, key string, expectedSHA string) error
	// FlushPending commits and pushes the pending write set. A no-op when the set is empty.
	FlushPending(ctx context.Context) error
	// FlushPendingIfDue flushes only when the pending set is non-empty and either
	// the trailing delay or the max-delay has elapsed.
	FlushPendingIfDue(ctx context.Context) error
	// RecoverPendingWrites commits and pushes paths left staged in the index by a
	// crash, before the HTTP server starts serving. A no-op when nothing is staged.
	RecoverPendingWrites(ctx context.Context) error
	// TakeLock takes a lock on a task file by committing the five lock fields on
	// the fetched remote head and pushing without force.
	TakeLock(ctx context.Context, path string, request LockRequest) (LockResult, error)
	// ReleaseLock removes the five lock fields from a task file when its lock_id
	// matches the given lockID, pushing one commit without force.
	ReleaseLock(ctx context.Context, path string, lockID string) (LockReleaseResult, error)
	// ReadLock fetches the served branch and returns the lock state of the task
	// file at the fetched remote head.
	ReadLock(ctx context.Context, path string) (LockState, error)
}

// CoalesceConfig controls write coalescing. Enabled=false restores the
// synchronous write-commit-push path used before coalescing existed.
type CoalesceConfig struct {
	Enabled  bool
	Delay    time.Duration
	MaxDelay time.Duration
}

// GitOptions holds optional configuration for New.
type GitOptions struct {
	Coalesce CoalesceConfig
	// ClaimMirrorPullInterval is the configured pull interval. The claim-mirror
	// staleness bound is derived from it (twice the interval, floor 60 s).
	// Zero uses the floor.
	ClaimMirrorPullInterval libtime.Duration
	// ClaimPushTimeout bounds the detached context a claim-ref write runs its
	// push on. It is at least 4x the measured p99 push duration so a started
	// push can finish at the origin after the caller has given up. Zero uses the
	// default claimPushTimeout.
	ClaimPushTimeout libtime.Duration
	// FlushTimeout bounds the pre-pull flush's own context. The flush runs on a
	// budget of its own, independent of the pull deadline, so a retry fetch that
	// outlives the pull budget can still converge. Zero uses the default
	// defaultFlushTimeout.
	FlushTimeout libtime.Duration
	// LockEnabled enables the task-file lock endpoints and lock code path.
	LockEnabled bool
	// LockFetchTimeout bounds the lock path's fetch of the served branch. Zero
	// uses the default defaultLockFetchTimeout.
	LockFetchTimeout libtime.Duration
	// Cluster is the cluster label for the push and lock-attempt metrics.
	Cluster string
	// PruneExpire is the age cutoff for unreachable loose objects removed by
	// the `git prune` step after each repack. Zero or negative uses the default
	// pruneExpire (15m).
	PruneExpire libtime.Duration
	// RepackInterval is the configured --repack-interval. When it is greater
	// than zero the incremental repack loop is enabled, so GarbageCollect runs
	// `git gc --no-prune`: the loop's own `git prune` supersedes the gc's
	// two-week prune and dropping the gc's prune phase halves the time the
	// repack loop waits for the gc. Zero or negative leaves `git gc` as it is
	// today, with its prune.
	RepackInterval libtime.Duration
	// lockBackoff overrides the lock-path retry backoff. Test-only; nil uses
	// pushBackoff.
	lockBackoff func(attempt int) time.Duration
}

// GitOption modifies GitOptions.
type GitOption func(*GitOptions)

// WithCoalesce sets the write-coalescing configuration.
func WithCoalesce(config CoalesceConfig) GitOption {
	return func(opts *GitOptions) {
		opts.Coalesce = config
	}
}

// WithClaimMirrorPullInterval sets the pull interval the claim-mirror
// staleness bound is derived from.
func WithClaimMirrorPullInterval(interval libtime.Duration) GitOption {
	return func(opts *GitOptions) {
		opts.ClaimMirrorPullInterval = interval
	}
}

// WithClaimPushTimeout sets the timeout budget for a claim-ref push. It bounds
// the detached context a claim-ref write runs on so a started push completes at
// the origin even after the caller's request context is cancelled.
func WithClaimPushTimeout(timeout libtime.Duration) GitOption {
	return func(opts *GitOptions) {
		opts.ClaimPushTimeout = timeout
	}
}

// WithFlushTimeout sets the budget for the pre-pull flush, independent of the
// pull deadline. Zero uses the default defaultFlushTimeout.
func WithFlushTimeout(timeout libtime.Duration) GitOption {
	return func(opts *GitOptions) {
		opts.FlushTimeout = timeout
	}
}

// WithLockEnabled enables or disables the task-file lock endpoints and lock
// code path. The lock path is off by default.
func WithLockEnabled(enabled bool) GitOption {
	return func(opts *GitOptions) {
		opts.LockEnabled = enabled
	}
}

// WithLockFetchTimeout sets the timeout for the lock path's git fetch of the
// served branch. Zero uses the default defaultLockFetchTimeout.
func WithLockFetchTimeout(timeout libtime.Duration) GitOption {
	return func(opts *GitOptions) {
		opts.LockFetchTimeout = timeout
	}
}

// WithCluster sets the cluster label for the push and lock-attempt metrics.
func WithCluster(cluster string) GitOption {
	return func(opts *GitOptions) {
		opts.Cluster = cluster
	}
}

// WithPruneExpire sets the age cutoff for unreachable loose objects removed by
// the git prune step after each repack.
func WithPruneExpire(expire libtime.Duration) GitOption {
	return func(opts *GitOptions) {
		opts.PruneExpire = expire
	}
}

// WithRepackInterval sets the configured repack interval. A positive interval
// means the incremental repack loop is enabled, so GarbageCollect runs
// `git gc --no-prune`.
func WithRepackInterval(interval libtime.Duration) GitOption {
	return func(opts *GitOptions) {
		opts.RepackInterval = interval
	}
}

// New returns a Git implementation backed by the system git binary for the given repository path.
func New(
	repoPath string,
	m metrics.Metrics,
	currentDateTimeGetter libtime.CurrentDateTimeGetter,
	sshKeyPath SSHKeyPath,
	resolver ConflictResolver,
	options ...GitOption,
) Git {
	gitOptions := GitOptions{}
	for _, option := range options {
		option(&gitOptions)
	}
	g := &git{
		repoPath:              repoPath,
		metrics:               m,
		currentDateTimeGetter: currentDateTimeGetter,
		sshKeyPath:            sshKeyPath,
		resolver:              resolver,
		coalesce:              gitOptions.Coalesce,
		pending:               make(map[string]pendingWrite),
		claimPushes:           make(map[claimPushIdentity]*claimPushCall),
		pullInterval:          gitOptions.ClaimMirrorPullInterval,
		claimPushTimeout:      gitOptions.ClaimPushTimeout,
		flushTimeout:          gitOptions.FlushTimeout,
		lockEnabled:           gitOptions.LockEnabled,
		lockFetchTimeout:      gitOptions.LockFetchTimeout,
		cluster:               gitOptions.Cluster,
		pruneExpire:           gitOptions.PruneExpire,
		repackInterval:        gitOptions.RepackInterval,
		lockBackoff:           gitOptions.lockBackoff,
		lockIndex:             newLockIndex(),
		staleLockCopies:       newStaleLockCopyCache(),
	}
	g.origin = &gitOrigin{g: g}
	return g
}

// pendingWrite records one staged-but-uncommitted path. created is the
// create-vs-update decision captured at the first write of the batch.
type pendingWrite struct {
	created      bool
	firstSeen    time.Time
	lastModified time.Time
}

type git struct {
	repoPath string
	// mu is the repository mutex. The lock path takes it as a priority waiter so
	// a lock commit and push never wait behind a queued ordinary-write flush.
	mu repoMutex
	// maintenanceMu serializes GarbageCollect and Repack so they never run
	// concurrently on the same repository: on a shallow repository both
	// `git repack` and `git prune` rewrite .git/shallow, and a concurrent
	// rewrite makes the other process die with "fatal: shallow file has
	// changed since we read it". It is separate from mu: file reads and
	// writes continue while a gc or a repack holds it.
	maintenanceMu repoMutex
	// lockPushGate serializes the lock path's fetch, commit and push so two
	// concurrent lock take/release operations never build a commit on the same
	// fetched head and get their pushes rejected by each other. g.mu is still
	// taken inside the gate for the local work and released before the push.
	lockPushGate          repoMutex
	metrics               metrics.Metrics
	currentDateTimeGetter libtime.CurrentDateTimeGetter
	sshKeyPath            SSHKeyPath
	resolver              ConflictResolver
	origin                ClaimOrigin
	coalesce              CoalesceConfig
	pending               map[string]pendingWrite
	pullInterval          libtime.Duration
	claimPushTimeout      libtime.Duration
	flushTimeout          libtime.Duration
	lockEnabled           bool
	lockFetchTimeout      libtime.Duration
	cluster               string
	pruneExpire           libtime.Duration
	repackInterval        libtime.Duration
	// lockBackoff overrides the lock-path retry backoff; nil uses pushBackoff.
	lockBackoff func(attempt int) time.Duration
	// lockIndex is the per-folder in-memory live-lock index. Its own mutex
	// guards the folder map; production callers hold g.mu.
	lockIndex *lockIndex
	// staleLockCopies keeps the pre-merge working-tree copy of the paths whose
	// lock fields a pull merge or fast-forward changed, so a write read before
	// the merge is accepted and carries the remote head's lock fields.
	staleLockCopies *staleLockCopyCache
	// remoteHeadMu guards lastRemoteHead, the served branch head recorded after
	// every successful fetch of the served branch and every successful lock push.
	remoteHeadMu   sync.Mutex
	lastRemoteHead string
	// flushMu guards flushDone. flushDone is non-nil while a background flush is
	// in flight and is closed when that flush has finished.
	flushMu            sync.Mutex
	flushDone          chan struct{}
	claimMirrorMu      sync.RWMutex
	claimMirrorFreshAt time.Time
	// claimPushesMu guards claimPushes, the in-flight claim-ref writes keyed by
	// the request fields that define their outcome, so identical concurrent
	// writes share one origin push instead of each starting one.
	claimPushesMu sync.Mutex
	claimPushes   map[claimPushIdentity]*claimPushCall
}

// validatePath rejects empty, absolute, path-traversal, and .git paths.
func validatePath(ctx context.Context, path string) error {
	if path == "" {
		return errors.Wrap(ctx, ErrInvalidPath, "path must not be empty")
	}
	if filepath.IsAbs(path) {
		return errors.Wrap(ctx, ErrInvalidPath, "absolute paths not allowed")
	}
	// Check for .. components in both slash and OS separator forms.
	for _, part := range strings.Split(path, "/") {
		if part == ".." {
			return errors.Wrap(ctx, ErrInvalidPath, "path traversal not allowed")
		}
	}
	for _, part := range strings.Split(path, string(filepath.Separator)) {
		if part == ".." {
			return errors.Wrap(ctx, ErrInvalidPath, "path traversal not allowed")
		}
	}
	cleaned := filepath.Clean(path)
	if strings.HasPrefix(cleaned, "..") {
		return errors.Wrap(ctx, ErrInvalidPath, "path traversal not allowed")
	}
	for _, part := range strings.Split(path, "/") {
		if part == ".git" {
			return errors.Wrap(ctx, ErrInvalidPath, ".git directory access not allowed")
		}
	}
	return nil
}

// runCmd executes a git subcommand in the repo directory, combining stdout+stderr into any error message.
func (g *git) runCmd(ctx context.Context, dir string, args ...string) error {
	// #nosec G204 -- binary is hardcoded to "git"; args are internal subcommands, not user input
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.WaitDelay = gitWaitDelay
	configureProcessGroup(cmd)
	if g.sshKeyPath != "" {
		cmd.Env = append(
			os.Environ(),
			fmt.Sprintf(
				"GIT_SSH_COMMAND=ssh -i %s -o UserKnownHostsFile=/dev/null -o StrictHostKeyChecking=no",
				string(g.sshKeyPath),
			),
		)
	}
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	if err := cmd.Run(); err != nil {
		return errors.Wrapf(ctx, err, "git %v: %s", args, buf.String())
	}
	return nil
}

// runCmdOutput executes a git subcommand in dir and returns its stdout.
func (g *git) runCmdOutput(ctx context.Context, dir string, args ...string) ([]byte, error) {
	// #nosec G204 -- binary is hardcoded to "git"; args are internal subcommands, not user input
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.WaitDelay = gitWaitDelay
	configureProcessGroup(cmd)
	if g.sshKeyPath != "" {
		cmd.Env = append(
			os.Environ(),
			fmt.Sprintf(
				"GIT_SSH_COMMAND=ssh -i %s -o UserKnownHostsFile=/dev/null -o StrictHostKeyChecking=no",
				string(g.sshKeyPath),
			),
		)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, errors.Wrapf(ctx, err, "git %v: %s", args, stderr.String())
	}
	return stdout.Bytes(), nil
}

// runCmdInput executes a git subcommand in dir, feeding stdin to it, and
// returns its stdout. It mirrors runCmdOutput and adds cmd.Stdin.
func (g *git) runCmdInput(
	ctx context.Context,
	dir string,
	stdin []byte,
	args ...string,
) ([]byte, error) {
	// #nosec G204 -- binary is hardcoded to "git"; args are internal subcommands, not user input
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.WaitDelay = gitWaitDelay
	configureProcessGroup(cmd)
	if g.sshKeyPath != "" {
		cmd.Env = append(
			os.Environ(),
			fmt.Sprintf(
				"GIT_SSH_COMMAND=ssh -i %s -o UserKnownHostsFile=/dev/null -o StrictHostKeyChecking=no",
				string(g.sshKeyPath),
			),
		)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdin = bytes.NewReader(stdin)
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, errors.Wrapf(ctx, err, "git %v: %s", args, stderr.String())
	}
	return stdout.Bytes(), nil
}

// runCmdRaw executes a git subcommand in dir and returns combined stdout+stderr
// regardless of exit code. Use when the output must be inspected on failure
// (e.g., detecting rebase conflict paths from git rebase output).
func (g *git) runCmdRaw(ctx context.Context, dir string, args ...string) ([]byte, error) {
	// #nosec G204 -- binary is hardcoded to "git"; args are internal subcommands, not user input
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.WaitDelay = gitWaitDelay
	configureProcessGroup(cmd)
	if g.sshKeyPath != "" {
		cmd.Env = append(
			os.Environ(),
			fmt.Sprintf(
				"GIT_SSH_COMMAND=ssh -i %s -o UserKnownHostsFile=/dev/null -o StrictHostKeyChecking=no",
				string(g.sshKeyPath),
			),
		)
	}
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	err := cmd.Run()
	return buf.Bytes(), err
}

// gitWaitDelay bounds how long Wait keeps blocking on an orphaned child that
// still holds the command's output pipe. A killed `git push` can leave the
// remote's receive-pack and its hooks alive with that pipe open; without this
// the call outlives its context deadline, so the flush's own cut-off would not
// bound it — the starvation 021-flush-timeout-isolation exists to remove.
const gitWaitDelay = 2 * time.Second

// configureProcessGroup makes cmd run in its own process group and arranges
// for that whole group to be killed when cmd's context is cancelled. git does
// not exec its transport: with GIT_SSH_COMMAND it spawns ssh as a grandchild,
// so killing only the direct git process would leave ssh — and the remote
// upload-pack/pack-objects chain it pipes — alive past the pull deadline.
//
// A non-positive pid is never signalled, because kill(0, SIGKILL) would signal
// the caller's own process group. ESRCH (the process already exited) maps to
// os.ErrProcessDone so an already-finished command is not reported as a
// cancellation failure.
func configureProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil || cmd.Process.Pid <= 0 {
			return os.ErrProcessDone
		}
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if err == syscall.ESRCH {
			return os.ErrProcessDone
		}
		return err
	}
}

// pushMaxAttempts bounds a push plus its in-attempt retries. The wait between
// attempts no longer runs under g.mu on the pull/flush paths, but the bound is
// kept because the flush's own deadline must cover the total retry wait — at
// most about 3 s with the exponential backoff and its jitter.
const pushMaxAttempts = 5

// isRetryablePushRejection reports whether git push's combined output is a lost
// push race — the remote moved after our fetch, so the push was rejected as
// non-fast-forward or the receive-pack ref update lost the race — rather than a
// terminal refusal (auth failure, ruleset, network error, missing remote). Git
// words the lost ref update differently per version: "cannot lock ref … but
// expected …", or (git 2.52) only the status line "[remote rejected] …
// (incorrect old value provided)". Pure so the classifier can be table-tested.
func isRetryablePushRejection(output string) bool {
	if strings.Contains(output, "cannot lock ref") &&
		strings.Contains(output, "but expected") {
		return true
	}
	for _, line := range strings.Split(output, "\n") {
		if strings.Contains(line, "[remote rejected]") &&
			strings.Contains(line, "(incorrect old value provided)") {
			return true
		}
	}
	if !strings.Contains(output, "[rejected]") {
		return false
	}
	return strings.Contains(output, "(fetch first)") ||
		strings.Contains(output, "(non-fast-forward)")
}

// pushWithRetry pushes the current branch and retries in-attempt when git
// rejects the push because the remote moved after our fetch. A first-attempt
// success behaves exactly like a plain `git push`: no extra commands, no log
// line, no counter increment.
//
// When ctx carries a repository-mutex lease (the pull path), the lease is
// released before every push attempt and re-acquired after each attempt and
// each retry's fetch-and-merge, so the push runs without the repository mutex
// while the caller gets the mutex back when this function returns. Without a
// lease (ordinary write, delete, recover-pending-writes) the caller holds the
// mutex across the push and its retries, unchanged.
//
// upstream may be empty; it is resolved from @{u} only on the retry path, so a
// branch without an upstream still surfaces the plain push error unchanged.
func (g *git) pushWithRetry(ctx context.Context, upstream string) error {
	lease := repoLockLeaseFromContext(ctx)
	args := []string{"push"}
	for attempt := 1; attempt <= pushMaxAttempts; attempt++ {
		if ctxErr := ctx.Err(); ctxErr != nil {
			pushErr := errors.Wrap(ctx, ctxErr, "push retry cancelled")
			return reacquireAfterPush(
				ctx, lease, false, "re-acquire repository lock after push", pushErr,
			)
		}
		lease.release()
		start := g.currentDateTimeGetter.Now()
		out, err := g.runPushOnce(ctx, args...)
		g.metrics.ObserveGitOperation("push", time.Since(time.Time(start)).Seconds())
		if err == nil {
			// A successful push always hands the mutex back to the caller; the
			// non-cancelled context prevents a late deadline from stranding the
			// mutex unheld after the push already landed.
			if finishErr := reacquireAfterPush(
				ctx, lease, true, "re-acquire repository lock after push", nil,
			); finishErr != nil {
				return finishErr
			}
			if attempt > 1 {
				g.logPushSucceededAfterRetry(ctx, attempt)
			}
			return nil
		}
		if !isRetryablePushRejection(string(out)) || attempt == pushMaxAttempts {
			pushErr := errors.Wrapf(ctx, err, "git %v: %s", args, out)
			return reacquireAfterPush(
				ctx, lease, false, "re-acquire repository lock after push", pushErr,
			)
		}
		if retryErr := g.retryPush(ctx, upstream, attempt+1); retryErr != nil {
			return reacquireAfterPush(
				ctx, lease, false, "re-acquire repository lock after retry", retryErr,
			)
		}
	}
	return reacquireAfterPush(ctx, lease, false, "re-acquire repository lock after push", nil)
}

// reacquireAfterPush re-acquires the lease and returns original on success.
// When ignoreCancel is true the acquire runs with a non-cancelled context so a
// late deadline cannot strand the mutex unheld after a successful push. When
// the acquire fails it returns original if the operation's ctx is already done
// and original is non-nil — a cancelled operation cannot re-acquire the mutex,
// and the lease stays unheld so the caller's deferred release is a no-op —
// otherwise it wraps the acquire error.
func reacquireAfterPush(
	ctx context.Context,
	lease *repoLockLease,
	ignoreCancel bool,
	action string,
	original error,
) error {
	acquireCtx := ctx
	if ignoreCancel {
		acquireCtx = context.WithoutCancel(ctx)
	}
	if acquireErr := lease.acquire(acquireCtx); acquireErr != nil {
		if original != nil && ctx.Err() != nil {
			return original
		}
		return errors.Wrap(ctx, acquireErr, action)
	}
	return original
}

// retryPush performs the work between two push attempts: backoff, upstream
// resolution (only when the caller did not know it), fetch and merge. When ctx
// carries a repository-mutex lease the lease is re-acquired for the
// fetch-and-merge and released before returning, so the retried push runs
// without the mutex; without a lease the caller holds the mutex across the
// fetch-and-merge. A merge failure aborts the half-finished merge so the
// repository is left clean and the error surfaces; the caller retains its
// commit (or the merge commit, when this merge succeeded and the following push
// failed), and the next pull's diverged-history path is where that conflict
// reaches the conflict machinery.
func (g *git) retryPush(ctx context.Context, upstream string, nextAttempt int) error {
	slog.InfoContext(ctx, "git-rest: push retry", "attempt", nextAttempt, "max", pushMaxAttempts)
	if err := sleepPushBackoff(ctx, nextAttempt); err != nil {
		return errors.Wrap(ctx, err, "push retry cancelled")
	}
	g.metrics.IncPushRetry()
	if upstream == "" {
		out, err := g.runCmdOutput(
			ctx, g.repoPath, "rev-parse", "--abbrev-ref", "--symbolic-full-name", "@{u}",
		)
		if err != nil {
			return errors.Wrap(ctx, err, "resolve upstream for push retry")
		}
		upstream = strings.TrimSpace(string(out))
	}
	lease := repoLockLeaseFromContext(ctx)
	if err := lease.acquire(ctx); err != nil {
		return errors.Wrap(ctx, err, "push retry repository lock")
	}
	defer lease.release()
	// Commit any pending write staged while the push was in flight before the
	// merge: a staged pending write makes the merge refuse and would be wiped by
	// the rescue reset, losing an acknowledged write.
	if err := g.commitPendingLocked(ctx); err != nil {
		return errors.Wrap(ctx, err, "commit pending writes before push retry")
	}
	if err := g.runCmd(ctx, g.repoPath, "fetch"); err != nil {
		return errors.Wrap(ctx, err, "fetch before push retry")
	}
	g.recordFetchedServedHead(ctx, upstream)
	oldHead := g.headCommitSHA(ctx)
	mergeOut, mergeErr, rescueErr := g.mergeWithDirtyTreeRescue(ctx, upstream)
	if rescueErr != nil {
		return errors.Wrap(ctx, rescueErr, "merge after dirty-tree rescue failed")
	}
	if mergeErr != nil {
		_, _ = g.runCmdRaw(ctx, g.repoPath, "merge", "--abort")
		slog.WarnContext(
			ctx,
			"git-rest: retry merge failed",
			"upstream",
			upstream,
			"err",
			mergeErr.Error(),
			"output",
			strings.TrimSpace(string(mergeOut)),
		)
		return errors.Wrapf(ctx, mergeErr, "merge %s failed", upstream)
	}
	if dupErr := g.fixCleanMergeDuplicateFrontmatter(ctx); dupErr != nil {
		return errors.Wrap(ctx, dupErr, "duplicate frontmatter key check after retry merge")
	}
	g.recordLockOnlyAdvance(ctx, oldHead)
	return nil
}

// pushBackoff returns the wait before push retry attempt. The base delay is
// 100 ms at attempt 2 and doubles for each further attempt, giving 100, 200,
// 400 and 800 ms at attempts 2-5. A random jitter of 0-100% of that base is
// added so two writers retrying the same attempt do not wake together. There
// is no cap: with pushMaxAttempts = 5 the largest base is 800 ms, so the total
// wait is at most about 3 s with jitter. Attempts below 2 clamp to the
// attempt-2 base, which keeps the function total — a negative shift panics.
func pushBackoff(attempt int) time.Duration {
	shift := attempt - 2
	if shift < 0 {
		shift = 0
	}
	base := 100 * time.Millisecond << uint(shift)
	//nolint:gosec // jitter, not security-sensitive
	jitter := time.Duration(rand.Int64N(int64(base)))
	return base + jitter
}

// sleepPushBackoff waits for the exponential, jittered delay of the given push
// attempt, returning early with the context error when the context is done.
func sleepPushBackoff(ctx context.Context, attempt int) error {
	timer := time.NewTimer(pushBackoff(attempt))
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// logPushSucceededAfterRetry records the attempt number and the pushed commit
// once a retry has converged.
func (g *git) logPushSucceededAfterRetry(ctx context.Context, attempt int) {
	sha := ""
	if out, err := g.runCmdOutput(ctx, g.repoPath, "rev-parse", "HEAD"); err == nil {
		sha = strings.TrimSpace(string(out))
	}
	slog.InfoContext(
		ctx,
		"git-rest: push succeeded after retry",
		"attempt",
		attempt,
		"sha",
		sha,
	)
}

// childEnv returns the child-process environment for git: the inherited
// environment, plus GIT_SSH_COMMAND when an SSH key is configured, plus any
// extra entries supplied by the caller.
func (g *git) childEnv(extraEnv ...string) []string {
	env := os.Environ()
	if g.sshKeyPath != "" {
		env = append(
			env,
			"GIT_SSH_COMMAND=ssh -i "+string(g.sshKeyPath)+
				" -o UserKnownHostsFile=/dev/null -o StrictHostKeyChecking=no",
		)
	}
	return append(env, extraEnv...)
}

// runCmdEnv executes a git subcommand in dir with extra environment entries,
// combining stdout+stderr into any error message.
func (g *git) runCmdEnv(
	ctx context.Context,
	dir string,
	extraEnv []string,
	args ...string,
) error {
	// #nosec G204 -- binary is hardcoded to "git"; args are internal subcommands, not user input
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.WaitDelay = gitWaitDelay
	configureProcessGroup(cmd)
	cmd.Env = g.childEnv(extraEnv...)
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	if err := cmd.Run(); err != nil {
		return errors.Wrapf(ctx, err, "git %v: %s", args, buf.String())
	}
	return nil
}

// runCmdOutputEnv executes a git subcommand in dir with extra environment
// entries and returns its stdout.
func (g *git) runCmdOutputEnv(
	ctx context.Context,
	dir string,
	extraEnv []string,
	args ...string,
) ([]byte, error) {
	// #nosec G204 -- binary is hardcoded to "git"; args are internal subcommands, not user input
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.WaitDelay = gitWaitDelay
	configureProcessGroup(cmd)
	cmd.Env = g.childEnv(extraEnv...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, errors.Wrapf(ctx, err, "git %v: %s", args, stderr.String())
	}
	return stdout.Bytes(), nil
}

// conflictsDirName is the repo-root directory quarantined files are moved into.
// Quarantine mirrors the source path one level under it and never nests deeper.
const conflictsDirName = "_conflicts"

// quarantineDestPath builds the destination path for a quarantined file.
// For paths ending in ".md", the timestamp is inserted before the final ".md"
// and the directory tree under "_conflicts/" mirrors the original path
// (e.g. "dir/b.md" -> "_conflicts/dir/b.md.<ts>.md"). For non-".md" paths
// the timestamp is appended with a ".quarantined" suffix
// (e.g. "foo.bin" -> "_conflicts/foo.bin.<ts>.quarantined"). A source that
// already lives under "_conflicts/" (a re-quarantine, or residue left by an
// older binary) keeps exactly one "_conflicts/" level: the leading segment is
// stripped before the destination is built, so the destination is never nested
// deeper than one level (e.g. "_conflicts/dir/b.md" ->
// "_conflicts/dir/b.md.<ts>.md"). The repoPath is not included; the caller is
// expected to join it with the repo root.
func quarantineDestPath(path string, unixSeconds int64) string {
	ts := strconv.FormatInt(unixSeconds, 10)
	rel := path
	for rel == conflictsDirName || strings.HasPrefix(rel, conflictsDirName+"/") {
		rel = strings.TrimPrefix(strings.TrimPrefix(rel, conflictsDirName), "/")
	}
	dir := filepath.Dir(rel)
	base := filepath.Base(rel)
	if dir == "." {
		dir = ""
	}
	if strings.HasSuffix(base, ".md") {
		stripped := strings.TrimSuffix(base, ".md")
		base = stripped + "." + ts + ".md"
	} else {
		base = base + "." + ts + ".quarantined"
	}
	if dir == "" {
		return filepath.Join(conflictsDirName, base)
	}
	return filepath.Join(conflictsDirName, dir, base)
}

// countQuarantinedFiles counts the regular files under root, recursively. It does
// not follow symlinks: a symlinked directory is not descended into and a symlink
// entry is not counted as a regular file, so the walk cannot escape the repo root.
// Returns the walk error when root is missing (fs.ErrNotExist) or unreadable.
func countQuarantinedFiles(root string) (int, error) {
	count := 0
	if err := filepath.WalkDir(
		root,
		func(_ string, entry fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if entry.Type().IsRegular() {
				count++
			}
			return nil
		},
	); err != nil {
		return 0, err
	}
	return count, nil
}

// refreshQuarantinedBacklog sets the git_rest_quarantined_backlog gauge to the
// number of regular files currently under _conflicts/. A missing directory reports
// 0 without a log line; an unreadable directory reports 0 and logs one WARN. It
// never returns an error — a backlog read must not fail a pull.
func (g *git) refreshQuarantinedBacklog(ctx context.Context) {
	root := filepath.Join(g.repoPath, conflictsDirName)
	count, err := countQuarantinedFiles(root)
	if err != nil {
		if !stderrors.Is(err, fs.ErrNotExist) {
			slog.WarnContext(
				ctx,
				"git-rest: reading _conflicts/ backlog failed; reporting 0",
				"path",
				conflictsDirName,
				"err",
				err.Error(),
			)
		}
		g.metrics.SetQuarantinedBacklog(0)
		return
	}
	g.metrics.SetQuarantinedBacklog(count)
}

// unsafeConflictPath returns true and a non-empty reason if path escapes the
// repo root after joining. Mirrors the safePath pattern in yaml_merge_resolver.go
// but lives here because the quarantine code needs an independent check (the
// YAML resolver's safePath is unexported and only callable from inside the
// yamlMergeResolver). The check rejects absolute paths, ".." components, and
// any joined result that does not stay under repoPath.
func unsafeConflictPath(repoPath, rel string) (bool, string) {
	if rel == "" {
		return true, "empty path"
	}
	if filepath.IsAbs(rel) {
		return true, "absolute path"
	}
	joined := filepath.Join(repoPath, rel)
	cleanRoot := filepath.Clean(repoPath)
	if !strings.HasPrefix(
		joined+string(filepath.Separator),
		cleanRoot+string(filepath.Separator),
	) &&
		joined != cleanRoot {
		return true, "path escapes repo root"
	}
	return false, ""
}

// isUnderConflictsDir reports whether path lives in the quarantine directory:
// the path equals conflictsDirName or has the prefix conflictsDirName + "/".
// Shared by the modify/delete resolution arm and the skip that keeps the local
// side of an already-quarantined path, so the two cannot drift apart.
func isUnderConflictsDir(path string) bool {
	return path == conflictsDirName || strings.HasPrefix(path, conflictsDirName+"/")
}

// WriteFile writes content to path and stages it. When write coalescing is
// enabled a background flusher commits and pushes the staged content; otherwise
// it commits and pushes synchronously before returning.
func (g *git) WriteFile(ctx context.Context, path string, content []byte) error {
	ctx, _ = withPushTiming(ctx)
	start := g.currentDateTimeGetter.Now()
	defer func() {
		g.metrics.ObserveGitOperation("write_file", time.Since(time.Time(start)).Seconds())
	}()

	if err := validatePath(ctx, path); err != nil {
		g.metrics.IncGitOperationError("write_file")
		return errors.Wrap(ctx, err, "validate path")
	}

	if err := g.lockWithContext(ctx); err != nil {
		g.metrics.IncGitOperationError("write_file")
		return errors.Wrap(ctx, err, "write file lock")
	}
	defer g.mu.Unlock()

	fullPath := filepath.Join(g.repoPath, path)
	_, statErr := os.Stat(fullPath)
	return g.writeFileLocked(ctx, path, content, statErr == nil)
}

// WriteFileIfAbsent writes content to path only when no file exists there yet,
// then stages it — the create-only counterpart to WriteFile. When write
// coalescing is enabled a background flusher commits and pushes the staged
// content; otherwise it commits and pushes synchronously before returning.
// When path is already occupied it returns ErrFileExists (via errors.Is) and
// leaves the repository untouched. The existence check and the write share a
// single mutex hold, so the check-then-write is atomic: an existing file can
// never be overwritten, which is the guarantee idempotent publishers rely on
// instead of a separate pre-write read.
func (g *git) WriteFileIfAbsent(ctx context.Context, path string, content []byte) error {
	ctx, _ = withPushTiming(ctx)
	start := g.currentDateTimeGetter.Now()
	defer func() {
		g.metrics.ObserveGitOperation("write_file", time.Since(time.Time(start)).Seconds())
	}()

	if err := validatePath(ctx, path); err != nil {
		g.metrics.IncGitOperationError("write_file")
		return errors.Wrap(ctx, err, "validate path")
	}

	if err := g.lockWithContext(ctx); err != nil {
		g.metrics.IncGitOperationError("write_file")
		return errors.Wrap(ctx, err, "write file lock")
	}
	defer g.mu.Unlock()

	fullPath := filepath.Join(g.repoPath, path)
	if _, err := os.Stat(fullPath); err == nil {
		g.metrics.IncGitOperationError("write_file")
		return errors.Wrapf(ctx, ErrFileExists, "path %s already exists", path)
	}
	return g.writeFileLocked(ctx, path, content, false)
}

// writeFileLocked performs the write + git add + commit + push while the caller
// holds g.mu. fileExists selects the commit message ("create" vs "update") and,
// together with the task-directory check, gates the missing-frontmatter refusal.
func (g *git) writeFileLocked(
	ctx context.Context,
	path string,
	content []byte,
	fileExists bool,
) error {
	fullPath := filepath.Join(g.repoPath, path)

	// Normalize the documented phase alias on every task-file write, before the
	// unchanged-content check so a repeat write of an already-normalized body
	// still short-circuits. This is independent of the frontmatter guard below
	// and runs for creates as well as overwrites.
	content = normalizeTaskPhase(path, content)

	// Refuse to overwrite an existing task file with content that carries no
	// frontmatter: a task file without its frontmatter is no longer a task
	// file. This runs before any filesystem mutation, so the existing file
	// stays byte-identical.
	if fileExists && isTaskFilePath(path) && !hasFrontmatter(content) {
		g.metrics.IncGitOperationError("write_file")
		return errors.Wrapf(
			ctx,
			ErrMissingFrontmatter,
			"refusing to overwrite %s without frontmatter",
			path,
		)
	}

	content, err := g.applyWriteLockGuard(ctx, path, content, fileExists)
	if err != nil {
		g.metrics.IncGitOperationError("write_file")
		return err
	}

	// Capture the on-disk state before mutating anything, so a later failure can
	// restore it without re-reading after the failure.
	snap := captureWriteSnapshot(fullPath, g.repoPath)

	// Compare against the file on disk, NOT the index against HEAD: after the
	// first write of a burst the index already differs from HEAD, so an
	// index-vs-HEAD check would report "changed" for every later identical write.
	if snap.state == preWriteExisting && bytes.Equal(snap.content, content) {
		slog.InfoContext(ctx, "write file: no changes to commit (content unchanged)", "path", path)
		return nil
	}

	if err := os.MkdirAll(filepath.Dir(fullPath), 0750); err != nil {
		g.metrics.IncGitOperationError("write_file")
		return errors.Wrapf(ctx, err, "create directories for %s", path)
	}

	if err := os.WriteFile(fullPath, content, 0600); err != nil { //nolint:gosec
		g.metrics.IncGitOperationError("write_file")
		return errors.Wrapf(ctx, err, "write file %s", path)
	}

	if err := g.runCmd(ctx, g.repoPath, "add", path); err != nil {
		g.metrics.IncGitOperationError("write_file")
		g.rollbackWrite(ctx, path, snap, false)
		return errors.Wrapf(ctx, err, "git add %s", path)
	}

	if g.coalesce.Enabled {
		g.enqueuePendingLocked(path, !fileExists)
		return nil
	}

	commitMsg := "git-rest: create " + path
	if fileExists {
		commitMsg = "git-rest: update " + path
	}

	commitOut, err := g.runCmdRaw(ctx, g.repoPath, "commit", "-m", commitMsg)
	if err != nil {
		if strings.Contains(string(commitOut), "nothing to commit") {
			slog.InfoContext(
				ctx,
				"write file: no changes to commit (content unchanged)",
				"path",
				path,
			)
			return nil
		}
		g.metrics.IncGitOperationError("write_file")
		g.rollbackWrite(ctx, path, snap, true)
		return errors.Wrapf(ctx, err, "git commit: %s", strings.TrimSpace(string(commitOut)))
	}

	return g.pushWriteLocked(ctx)
}

// pushWriteLocked pushes the branch when a remote is configured, counting a
// failed push as a write_file git-operation error.
func (g *git) pushWriteLocked(ctx context.Context) error {
	if !g.hasRemote(ctx) {
		return nil
	}
	if err := g.pushWithRetry(ctx, ""); err != nil {
		g.metrics.IncGitOperationError("write_file")
		return errors.Wrap(ctx, err, "git push")
	}
	return nil
}

// applyWriteLockGuard runs the ordinary-write lock-field guard and returns the
// content to write. A write that matches only the stale working copy is
// rewritten to carry the remote head's lock fields, and when the remote head
// differs from the working copy only in lock fields the branch fast-forwards to
// it first, so the write commits on top of the lock commit and pushes as a
// fast-forward. A refused write returns ErrLockFieldsReadonly before any
// filesystem mutation, so the file stays byte-identical.
func (g *git) applyWriteLockGuard(
	ctx context.Context,
	path string,
	content []byte,
	fileExists bool,
) ([]byte, error) {
	outcome, err := g.guardLockFields(ctx, path, content, fileExists)
	if err != nil {
		return nil, err
	}
	if outcome.fastForward && outcome.remoteHead != "" {
		g.fastForwardToRemoteHead(ctx, outcome.remoteHead)
	}
	return outcome.content, nil
}

// fastForwardToRemoteHead moves the served branch and the working tree to head
// when the move is a fast-forward, so a write that carries the remote head's
// lock fields commits on top of that head and pushes as a fast-forward instead
// of diverging into a frontmatter merge conflict. It is best-effort: a diverged
// branch, a conflicting local change or any git failure leaves the repository
// as it was and the write continues on the current head.
func (g *git) fastForwardToRemoteHead(ctx context.Context, head string) {
	oldHead := g.headCommitSHA(ctx)
	out, err := g.runCmdRaw(ctx, g.repoPath, "merge", "--ff-only", "--no-edit", head)
	if err != nil {
		slog.InfoContext(
			ctx,
			"git-rest: lock-carry fast-forward skipped",
			"head",
			head,
			"error",
			err.Error(),
			"output",
			strings.TrimSpace(string(out)),
		)
		return
	}
	g.recordLockOnlyAdvance(ctx, oldHead)
	slog.InfoContext(ctx, "git-rest: lock-carry fast-forward", "head", head)
}

// preWriteState classifies what writeFileLocked found on disk before writing.
// It is deliberately independent of the fileExists flag, which WriteFile derives
// from os.Stat and therefore reports false for a path whose stat failed for any
// reason other than "does not exist".
type preWriteState int

const (
	// preWriteUnknown means the pre-write state could not be determined, so a
	// rollback must not touch the path at all.
	preWriteUnknown preWriteState = iota
	// preWriteAbsent means the path definitively did not exist before the write.
	preWriteAbsent
	// preWriteExisting means the path existed and its content was captured.
	preWriteExisting
)

// writeSnapshot captures the on-disk state before a write so a failed staging or
// commit can restore it without re-reading anything after the failure.
type writeSnapshot struct {
	state   preWriteState
	content []byte   // previous content; valid only when state is preWriteExisting
	newDirs []string // parent directories that did not exist yet, deepest first
}

// captureWriteSnapshot records the state of fullPath and the parent directories
// that do not exist yet. It must run before the write.
func captureWriteSnapshot(fullPath, repoPath string) writeSnapshot {
	snap := writeSnapshot{state: preWriteUnknown}
	if data, err := os.ReadFile(fullPath); err == nil {
		snap.state = preWriteExisting
		snap.content = data
	} else if os.IsNotExist(err) {
		snap.state = preWriteAbsent
	}
	snap.newDirs = missingParentDirs(fullPath, repoPath)
	return snap
}

// missingParentDirs returns the parent directories of fullPath that do not exist
// yet, deepest first, stopping at repoPath.
func missingParentDirs(fullPath, repoPath string) []string {
	var dirs []string
	prefix := repoPath + string(filepath.Separator)
	for dir := filepath.Dir(fullPath); dir != repoPath && strings.HasPrefix(dir, prefix); dir = filepath.Dir(dir) {
		if _, err := os.Stat(dir); err == nil {
			break
		} else if !os.IsNotExist(err) {
			break
		}
		dirs = append(dirs, dir)
	}
	return dirs
}

// removeEmptyDirs removes dirs deepest-first, stopping at the first one that is
// not empty: its parents then contain it and must stay.
func removeEmptyDirs(dirs []string) {
	for _, dir := range dirs {
		if err := os.Remove(dir); err != nil {
			return
		}
	}
}

// rollbackWrite restores the working tree — and, when staged is true, the index —
// to the state captured before the write. It is best-effort and never returns an
// error: the caller keeps returning its original cause, so a failed rollback can
// never mask it.
//
// The restore-failure branches below are deliberately uncovered by tests: the
// write, the failing git command and the rollback all run inside one WriteFile
// call, so a test cannot make the restore fail without an injection seam, and a
// test-only package-level setter is forbidden by the coding guidelines. They
// log the rollback failure at error level and leave the original error intact.
func (g *git) rollbackWrite(ctx context.Context, path string, snap writeSnapshot, staged bool) {
	fullPath := filepath.Join(g.repoPath, path)
	if staged {
		if err := g.runCmd(ctx, g.repoPath, "restore", "--staged", "--", path); err != nil {
			slog.ErrorContext(
				ctx,
				"write file: unstage after failed commit",
				"path",
				path,
				"error",
				err,
			)
		}
	}
	switch snap.state {
	case preWriteAbsent:
		if err := os.Remove(fullPath); err != nil && !os.IsNotExist(err) {
			slog.ErrorContext(
				ctx,
				"write file: remove after failed write",
				"path",
				path,
				"error",
				err,
			)
			return
		}
		removeEmptyDirs(snap.newDirs)
	case preWriteExisting:
		if err := os.WriteFile(fullPath, snap.content, 0600); err != nil { //nolint:gosec
			slog.ErrorContext(
				ctx,
				"write file: restore after failed write",
				"path",
				path,
				"error",
				err,
			)
		}
	case preWriteUnknown:
		// The pre-write state is unknown; writing over the path could destroy a
		// real file, so leave it exactly as it is.
	}
}

// hasFrontmatter reports whether content starts with a `---` line and later
// closes it with another `---` line. A trailing carriage return before a line
// break is tolerated, so CRLF documents pass. A lone opening delimiter is not a
// frontmatter block, so requiring the closing line stops the guard from
// admitting a write that would still destroy the file.
func hasFrontmatter(content []byte) bool {
	_, _, ok := splitFrontmatter(string(content))
	return ok
}

// isTaskFilePath reports whether the immediate parent directory of path is one
// of the task directories. The whole directory element is compared, so
// "25 Tasks/x.md" matches while "25 Tasks Archive/x.md" does not. Deeper
// nesting is out of scope.
func isTaskFilePath(path string) bool {
	dir := filepath.Base(filepath.Dir(path))
	return dir == "25 Tasks" || dir == "tasks"
}

// enqueuePendingLocked records path in the pending set and updates the gauges.
// The caller holds g.mu.
func (g *git) enqueuePendingLocked(path string, created bool) {
	now := time.Now()
	entry, ok := g.pending[path]
	if !ok {
		entry = pendingWrite{created: created, firstSeen: now}
	}
	entry.lastModified = now
	g.pending[path] = entry
	g.metrics.IncWriteCoalesced()
	g.metrics.SetWritePending(len(g.pending))
}

// lockWithContext acquires g.mu as an ordinary waiter, honouring ctx. Every
// repository operation serializes on g.mu, and a background flush holds it for
// up to flushTimeout, so a caller with a deadline — an HTTP request, the
// SIGTERM shutdown flush — waits only until its context ends instead of
// blocking behind the flush for minutes.
func (g *git) lockWithContext(ctx context.Context) error {
	start := g.currentDateTimeGetter.Now()
	if err := g.mu.Lock(ctx); err != nil {
		return err
	}
	recordLockWaitForContext(ctx, time.Since(time.Time(start)))
	return nil
}

// lockMaintenance acquires the maintenance mutex, honouring ctx, so a gc and a
// repack never run concurrently. It does not take the operation mutex g.mu.
func (g *git) lockMaintenance(ctx context.Context) error {
	if err := g.maintenanceMu.Lock(ctx); err != nil {
		return errors.Wrap(ctx, err, "maintenance lock")
	}
	return nil
}

// lockPriorityWithContextContended acquires g.mu as a priority waiter and
// reports whether it had to wait. The lock path uses this lane so a lock
// commit and push never wait behind a queued ordinary-write flush. The wait is
// recorded into the context's pushTiming for the four-part push metric.
func (g *git) lockPriorityWithContextContended(ctx context.Context) (bool, error) {
	start := g.currentDateTimeGetter.Now()
	contended, err := g.mu.LockPriorityWithContended(ctx)
	if err != nil {
		return contended, err
	}
	recordLockWaitForContext(ctx, time.Since(time.Time(start)))
	return contended, nil
}

// repoLockLeaseKey is the context key under which an operation carries its
// repository-mutex lease to the push helpers.
type repoLockLeaseKey struct{}

// repoLockLease guards the repository mutex for one operation that releases it
// before a push and re-acquires it for local work. held records whether the
// lease currently owns the mutex, so a release is issued only while held and a
// failed re-acquire leaves the lease unheld instead of unlocking an unheld
// mutex. A lease belongs to one operation and is not safe for concurrent use.
type repoLockLease struct {
	g    *git
	held bool
}

// newRepoLockLease wraps a repository mutex the caller already holds.
func newRepoLockLease(g *git) *repoLockLease {
	return &repoLockLease{g: g, held: true}
}

// release unlocks the repository mutex when the lease holds it and marks the
// lease unheld. A nil or already-released lease is a no-op.
func (l *repoLockLease) release() {
	if l == nil || !l.held {
		return
	}
	l.g.mu.Unlock()
	l.held = false
}

// acquire re-acquires the repository mutex for the lease, honouring ctx, and
// marks the lease held on success. A failed acquire leaves the lease unheld.
// A nil or already-held lease is a no-op.
func (l *repoLockLease) acquire(ctx context.Context) error {
	if l == nil || l.held {
		return nil
	}
	if err := l.g.lockWithContext(ctx); err != nil {
		return err
	}
	l.held = true
	return nil
}

// withRepoLockLease attaches lease to ctx so the push helpers can release the
// repository mutex before a push and re-acquire it afterwards.
func withRepoLockLease(ctx context.Context, lease *repoLockLease) context.Context {
	return context.WithValue(ctx, repoLockLeaseKey{}, lease)
}

// repoLockLeaseFromContext returns the repository-mutex lease attached to ctx,
// or nil when the operation keeps the mutex held across its pushes.
func repoLockLeaseFromContext(ctx context.Context) *repoLockLease {
	lease, _ := ctx.Value(repoLockLeaseKey{}).(*repoLockLease)
	return lease
}

// FlushPending commits and pushes the pending write set.
func (g *git) FlushPending(ctx context.Context) error {
	ctx, _ = withPushTiming(ctx)
	if err := g.lockWithContext(ctx); err != nil {
		return errors.Wrap(ctx, err, "flush pending writes")
	}
	lease := newRepoLockLease(g)
	defer lease.release()
	return g.flushPendingLocked(withRepoLockLease(ctx, lease))
}

// FlushPendingIfDue flushes when the trailing delay or max-delay has elapsed.
func (g *git) FlushPendingIfDue(ctx context.Context) error {
	ctx, _ = withPushTiming(ctx)
	if err := g.lockWithContext(ctx); err != nil {
		return errors.Wrap(ctx, err, "flush pending writes")
	}
	lease := newRepoLockLease(g)
	defer lease.release()
	if len(g.pending) == 0 {
		return nil
	}
	oldest, latest := g.pendingBoundsLocked()
	now := time.Now()
	trailingDue := now.Sub(latest) >= g.coalesce.Delay
	maxDue := g.coalesce.MaxDelay > 0 && now.Sub(oldest) >= g.coalesce.MaxDelay
	if !trailingDue && !maxDue {
		return nil
	}
	return g.flushPendingLocked(withRepoLockLease(ctx, lease))
}

// pendingBoundsLocked returns the oldest firstSeen and the most recent
// lastModified in the pending set. The caller holds g.mu.
func (g *git) pendingBoundsLocked() (oldest, latest time.Time) {
	for _, entry := range g.pending {
		if oldest.IsZero() || entry.firstSeen.Before(oldest) {
			oldest = entry.firstSeen
		}
		if entry.lastModified.After(latest) {
			latest = entry.lastModified
		}
	}
	return oldest, latest
}

// clearFlushedPendingLocked removes the pending entries the flush committed,
// leaving any entry created or updated while the push was in flight for the
// next flush. An entry is cleared only when it is unchanged since snapshot (the
// same created flag and firstSeen/lastModified instants). The caller holds the
// repository mutex.
func (g *git) clearFlushedPendingLocked(snapshot map[string]pendingWrite) {
	for path, entry := range snapshot {
		current, ok := g.pending[path]
		if !ok {
			continue
		}
		if current.created == entry.created &&
			current.firstSeen.Equal(entry.firstSeen) &&
			current.lastModified.Equal(entry.lastModified) {
			delete(g.pending, path)
		}
	}
	g.metrics.SetWritePending(len(g.pending))
}

// hasStagedChanges reports whether the index holds staged changes relative to
// HEAD. It decides from git's exit code (`git diff --cached --quiet`: 0 = no
// staged changes, 1 = staged changes) rather than from git's message text,
// which differs with the tree state ("nothing to commit", "nothing added to
// commit but untracked files present", "no changes added to commit").
func (g *git) hasStagedChanges(ctx context.Context) (bool, error) {
	// #nosec G204 -- binary is hardcoded to "git"; args are internal subcommands, not user input
	cmd := exec.CommandContext(ctx, "git", "diff", "--cached", "--quiet")
	cmd.Dir = g.repoPath
	cmd.WaitDelay = gitWaitDelay
	configureProcessGroup(cmd)
	cmd.Env = g.childEnv()
	err := cmd.Run()
	if err == nil {
		return false, nil
	}
	var exitErr *exec.ExitError
	if stderrors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
		return true, nil
	}
	return false, errors.Wrap(ctx, err, "git diff --cached --quiet")
}

// commitStagedPending commits the staged pending write set with message when
// the index differs from HEAD and reports whether a commit was made. A pending
// path written A -> B -> A leaves the index equal to HEAD while the entry is
// still pending, so the "nothing staged" case is normal and is not an error.
// The caller holds the repository mutex.
func (g *git) commitStagedPending(ctx context.Context, message string) (bool, error) {
	staged, err := g.hasStagedChanges(ctx)
	if err != nil {
		return false, err
	}
	if !staged {
		return false, nil
	}
	commitOut, err := g.runCmdRaw(ctx, g.repoPath, "commit", "-m", message)
	if err != nil {
		return false, errors.Wrapf(
			ctx,
			err,
			"git commit: %s",
			strings.TrimSpace(string(commitOut)),
		)
	}
	return true, nil
}

// commitPendingLocked commits the pending write set without pushing and clears
// the entries it committed, so a merge that follows starts from a clean working
// tree: a staged pending write would make the merge refuse and send the tree to
// the dirty-tree rescue, whose reset would wipe the acknowledged write. Entries
// created or updated since the snapshot stay pending. The caller holds the
// repository mutex.
func (g *git) commitPendingLocked(ctx context.Context) error {
	if len(g.pending) == 0 {
		return nil
	}
	paths := make([]string, 0, len(g.pending))
	snapshot := make(map[string]pendingWrite, len(g.pending))
	for path, entry := range g.pending {
		paths = append(paths, path)
		snapshot[path] = entry
	}
	sort.Strings(paths)
	message := g.flushCommitMessageLocked(paths)
	committed, err := g.commitStagedPending(ctx, message)
	if err != nil {
		return errors.Wrap(ctx, err, "commit pending writes")
	}
	g.clearFlushedPendingLocked(snapshot)
	if committed {
		slog.InfoContext(
			ctx,
			"git-rest: committed pending writes",
			"paths", len(paths),
		)
	}
	return nil
}

// flushPendingLocked commits and pushes the pending write set. The repository
// mutex is held only for reading the pending snapshot, building the commit
// message and running git commit; the push runs without it, the retry's
// fetch-and-merge re-acquires it and releases it again before the retried push,
// and the mutex is re-acquired before the flush records its outcome. A push
// failure or a flush cut at its own deadline leaves the commit at HEAD, clears
// the pending entries it committed, and returns the push error. The caller
// holds g.mu and passes its lease in ctx.
func (g *git) flushPendingLocked(ctx context.Context) error {
	lease := repoLockLeaseFromContext(ctx)
	if len(g.pending) == 0 {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return errors.Wrap(ctx, err, "flush pending writes")
	}

	paths := make([]string, 0, len(g.pending))
	snapshot := make(map[string]pendingWrite, len(g.pending))
	for path, entry := range g.pending {
		paths = append(paths, path)
		snapshot[path] = entry
	}
	sort.Strings(paths)
	message := g.flushCommitMessageLocked(paths)

	if _, err := g.commitStagedPending(ctx, message); err != nil {
		g.metrics.IncWriteFlush("error")
		return errors.Wrap(ctx, err, "git commit")
	}

	pushOutcome := "skipped"
	if g.hasRemote(ctx) {
		if pushErr := g.pushWithRetry(ctx, ""); pushErr != nil {
			// pushWithRetry re-acquires with the caller's ctx, which may be done
			// when the flush was cut at its deadline; a non-cancelled re-acquire
			// guarantees the retained commit and the pending clear run under the
			// repository mutex. The lease stays unheld if the acquire fails and
			// the guarded release is then a no-op.
			if acquireErr := lease.acquire(context.WithoutCancel(ctx)); acquireErr != nil {
				g.metrics.IncWriteFlush("error")
				return errors.Wrap(ctx, pushErr, "git push")
			}
			g.retainCommitAfterFailedPushLocked(ctx, paths, snapshot, pushErr)
			g.metrics.IncWriteFlush("error")
			return errors.Wrap(ctx, pushErr, "git push")
		}
		pushOutcome = "ok"
	}

	g.clearFlushedPendingLocked(snapshot)
	g.metrics.IncWriteFlush("ok")
	slog.InfoContext(
		ctx,
		"git-rest: flushed pending writes",
		"paths", len(paths),
		"push", pushOutcome,
	)
	return nil
}

// retainCommitAfterFailedPushLocked keeps the commit a failed flush push left at
// HEAD and clears the pending entries it committed, so a delivery failure never
// unmakes the write: the commit stays in local history for the next pull to push
// or merge, and a write that arrived during the push stays pending. The HEAD read
// runs without cancellation because a flush cut by its own deadline still holds a
// committed HEAD, and rev-parse is a fast local operation. The caller holds the
// repository mutex.
func (g *git) retainCommitAfterFailedPushLocked(
	ctx context.Context,
	paths []string,
	snapshot map[string]pendingWrite,
	pushErr error,
) {
	headOut, headErr := g.runCmdOutput(
		context.WithoutCancel(ctx), g.repoPath, "rev-parse", "HEAD",
	)
	g.clearFlushedPendingLocked(snapshot)
	if headErr != nil {
		slog.WarnContext(
			ctx,
			"git-rest: flush push failed, commit retained",
			"paths", len(paths),
			"error", pushErr.Error(),
			"head_error", headErr.Error(),
		)
		return
	}
	slog.WarnContext(
		ctx,
		"git-rest: flush push failed, commit retained",
		"commit", strings.TrimSpace(string(headOut)),
		"paths", len(paths),
		"error", pushErr.Error(),
	)
}

// flushCommitMessageLocked builds the batch commit message. The git-rest:
// prefix is load-bearing: the rate measurement greps ^git-rest:.
func (g *git) flushCommitMessageLocked(paths []string) string {
	if len(paths) == 1 {
		if g.pending[paths[0]].created {
			return "git-rest: create " + paths[0]
		}
		return "git-rest: update " + paths[0]
	}
	return "git-rest: update " + strconv.Itoa(len(paths)) + " files"
}

// RecoverPendingWrites commits and pushes paths left staged in the index by a
// crash. It runs before the HTTP server starts, so it is the only writer.
func (g *git) RecoverPendingWrites(ctx context.Context) error {
	ctx, _ = withPushTiming(ctx)
	if err := g.lockWithContext(ctx); err != nil {
		return errors.Wrap(ctx, err, "recover pending writes lock")
	}
	defer g.mu.Unlock()

	out, err := g.runCmdOutput(ctx, g.repoPath, "diff", "--cached", "--name-only")
	if err != nil {
		return errors.Wrap(ctx, err, "list staged paths for recovery")
	}
	paths := make([]string, 0, 8)
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if line != "" {
			paths = append(paths, line)
		}
	}
	if len(paths) == 0 {
		return nil
	}
	sort.Strings(paths)

	message := "git-rest: update " + strconv.Itoa(len(paths)) + " files"
	if len(paths) == 1 {
		status, statusErr := g.runCmdOutput(
			ctx, g.repoPath, "diff", "--cached", "--name-status", "--", paths[0],
		)
		if statusErr != nil {
			return errors.Wrapf(ctx, statusErr, "read staged status for %s", paths[0])
		}
		if strings.HasPrefix(strings.TrimSpace(string(status)), "A") {
			message = "git-rest: create " + paths[0]
		} else {
			message = "git-rest: update " + paths[0]
		}
	}

	if err := g.runCmd(ctx, g.repoPath, "commit", "-m", message); err != nil {
		g.metrics.IncWriteFlush("error")
		return errors.Wrap(ctx, err, "git commit recovered pending writes")
	}

	pushOutcome := "skipped"
	if g.hasRemote(ctx) {
		if err := g.pushWithRetry(ctx, ""); err != nil {
			g.metrics.IncWriteFlush("error")
			return errors.Wrap(ctx, err, "git push recovered pending writes")
		}
		pushOutcome = "ok"
	}

	g.pending = make(map[string]pendingWrite)
	g.metrics.SetWritePending(0)
	g.metrics.IncWriteFlush("ok")
	slog.InfoContext(
		ctx,
		"git-rest: recovered pending writes",
		"paths", len(paths),
		"push", pushOutcome,
	)
	return nil
}

// DeleteFile removes a file from the repository, commits and pushes the deletion.
func (g *git) DeleteFile(ctx context.Context, path string) error {
	ctx, _ = withPushTiming(ctx)
	start := g.currentDateTimeGetter.Now()
	defer func() {
		g.metrics.ObserveGitOperation("delete_file", time.Since(time.Time(start)).Seconds())
	}()

	if err := validatePath(ctx, path); err != nil {
		g.metrics.IncGitOperationError("delete_file")
		return errors.Wrap(ctx, err, "validate path")
	}

	if err := g.lockWithContext(ctx); err != nil {
		g.metrics.IncGitOperationError("delete_file")
		return errors.Wrap(ctx, err, "delete file lock")
	}
	lease := newRepoLockLease(g)
	defer lease.release()

	// Flush pending writes first: a delete that jumped the queue would leave the
	// path re-created by the later flush. The flush releases the repository mutex
	// before its own push and re-acquires it before returning; this delete's own
	// push keeps the mutex held across the push and its retries.
	if err := g.flushPendingLocked(withRepoLockLease(ctx, lease)); err != nil {
		g.metrics.IncGitOperationError("delete_file")
		return errors.Wrap(ctx, err, "flush pending writes before delete")
	}

	fullPath := filepath.Join(g.repoPath, path)
	if _, err := os.Stat(fullPath); os.IsNotExist(err) {
		slog.InfoContext(
			ctx,
			"delete file: no changes to commit (file already absent)",
			"path",
			path,
		)
		return nil
	}

	if err := g.runCmd(ctx, g.repoPath, "rm", path); err != nil {
		g.metrics.IncGitOperationError("delete_file")
		return errors.Wrapf(ctx, err, "git rm %s", path)
	}

	commitMsg := "git-rest: delete " + path
	if err := g.runCmd(ctx, g.repoPath, "commit", "-m", commitMsg); err != nil {
		g.metrics.IncGitOperationError("delete_file")
		return errors.Wrap(ctx, err, "git commit")
	}

	if g.hasRemote(ctx) {
		if err := g.pushWithRetry(ctx, ""); err != nil {
			g.metrics.IncGitOperationError("delete_file")
			return errors.Wrap(ctx, err, "git push")
		}
	}

	return nil
}

// ReadFile reads the content of path from the working tree.
func (g *git) ReadFile(ctx context.Context, path string) ([]byte, error) {
	start := g.currentDateTimeGetter.Now()
	defer func() {
		g.metrics.ObserveGitOperation("read_file", time.Since(time.Time(start)).Seconds())
	}()

	if err := validatePath(ctx, path); err != nil {
		g.metrics.IncGitOperationError("read_file")
		return nil, errors.Wrap(ctx, err, "validate path")
	}

	if err := g.lockWithContext(ctx); err != nil {
		g.metrics.IncGitOperationError("read_file")
		return nil, errors.Wrap(ctx, err, "read file lock")
	}
	defer g.mu.Unlock()

	fullPath := filepath.Join(g.repoPath, path)
	// #nosec G304 -- path is validated by validatePath before this point, rejecting traversal and absolute paths
	data, err := os.ReadFile(fullPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, ErrNotFound
		}
		g.metrics.IncGitOperationError("read_file")
		return nil, errors.Wrapf(ctx, err, "read file %s", path)
	}
	return data, nil
}

// ListFiles returns relative file paths tracked by git that match pattern.
// If pattern is empty, all tracked files are returned.
func (g *git) ListFiles(ctx context.Context, pattern string) ([]string, error) {
	start := g.currentDateTimeGetter.Now()
	defer func() {
		g.metrics.ObserveGitOperation("list_files", time.Since(time.Time(start)).Seconds())
	}()

	if err := g.lockWithContext(ctx); err != nil {
		g.metrics.IncGitOperationError("list_files")
		return nil, errors.Wrap(ctx, err, "list files lock")
	}
	defer g.mu.Unlock()

	out, err := g.runCmdOutput(ctx, g.repoPath, "ls-files")
	if err != nil {
		g.metrics.IncGitOperationError("list_files")
		return nil, errors.Wrap(ctx, err, "git ls-files")
	}

	var result []string
	for _, line := range strings.Split(string(out), "\n") {
		select {
		case <-ctx.Done():
			return nil, errors.Wrap(ctx, ctx.Err(), "list files cancelled")
		default:
		}
		if line == "" {
			continue
		}
		if pattern == "" {
			result = append(result, line)
			continue
		}
		matched, matchErr := filepath.Match(pattern, line)
		if matchErr != nil {
			g.metrics.IncGitOperationError("list_files")
			return nil, errors.Wrapf(ctx, matchErr, "match pattern %s against %s", pattern, line)
		}
		if matched {
			result = append(result, line)
		}
	}
	return result, nil
}

// fetchRefConflictAttempts is the total number of attempts (including the
// first) for a fetch rejected by git's ref-transaction conflict check.
const fetchRefConflictAttempts = 3

// isFetchRefTransactionConflict reports whether err is git's ref-transaction
// rejection caused by a local ref changing while the fetch was downloading.
func isFetchRefTransactionConflict(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(err.Error(), "failed: incorrect old value provided")
}

// fetchWithRefConflictRetry runs attempt, retrying immediately (bounded by
// fetchRefConflictAttempts) only when it fails with a ref-transaction conflict.
func fetchWithRefConflictRetry(ctx context.Context, attempt func() error) error {
	var err error
	for n := 1; n <= fetchRefConflictAttempts; n++ {
		err = attempt()
		if err == nil {
			return nil
		}
		if !isFetchRefTransactionConflict(err) {
			return err
		}
		if n == fetchRefConflictAttempts {
			return err
		}
		slog.WarnContext(
			ctx,
			"git-rest: fetch ref transaction conflict; retrying",
			"attempt", n,
			"error", err,
		)
	}
	return err
}

// pullFetchSHAs fetches from remote and returns the three SHAs needed for state detection.
func (g *git) pullFetchSHAs(
	ctx context.Context,
	upstream string,
) (localSHA, remoteSHA, baseSHA string, err error) {
	if fetchErr := fetchWithRefConflictRetry(ctx, func() error {
		return g.runCmd(ctx, g.repoPath, "fetch")
	}); fetchErr != nil {
		g.metrics.IncGitOperationError("fetch")
		return "", "", "", errors.Wrap(ctx, fetchErr, "fetch failed")
	}
	// The freshness time describes the fetch step only. A pull whose merge,
	// rescue or push later fails still leaves a genuinely refreshed mirror, so
	// the record must not depend on the state machine. A failed fetch returns
	// above and never reaches this line, retaining the previous value. The time
	// comes from the injected getter, not time.Now(), matching the rest of pkg/.
	g.recordClaimMirrorFetch(ctx, time.Time(g.currentDateTimeGetter.Now()))
	localOut, e := g.runCmdOutput(ctx, g.repoPath, "rev-parse", "HEAD")
	if e != nil {
		g.metrics.IncGitOperationError("pull")
		return "", "", "", errors.Wrap(ctx, e, "rev-parse HEAD failed")
	}
	remoteOut, e := g.runCmdOutput(ctx, g.repoPath, "rev-parse", upstream)
	if e != nil {
		g.metrics.IncGitOperationError("pull")
		return "", "", "", errors.Wrapf(ctx, e, "rev-parse %s failed", upstream)
	}
	baseOut, e := g.runCmdOutput(ctx, g.repoPath, "merge-base", "HEAD", upstream)
	if e != nil {
		g.metrics.IncGitOperationError("pull")
		return "", "", "", errors.Wrap(ctx, e, "merge-base failed")
	}
	remoteSHA = strings.TrimSpace(string(remoteOut))
	g.recordRemoteHead(remoteSHA)
	return strings.TrimSpace(string(localOut)),
		remoteSHA,
		strings.TrimSpace(string(baseOut)),
		nil
}

// pullRebaseAndPush rebases the current branch onto upstream, then pushes.
// Returns *RebaseConflictError on content conflicts (repo left in conflicted state).
//
//nolint:unused // preserved per spec constraint; not called from Pull but must remain for external callers
func (g *git) pullRebaseAndPush(ctx context.Context, upstream string) error {
	out, rebaseErr := g.runCmdRaw(ctx, g.repoPath, "rebase", upstream)
	if rebaseErr != nil {
		if conflictPath := parseRebaseConflictPath(string(out)); conflictPath != "" {
			g.metrics.IncRebaseConflict()
			return &RebaseConflictError{Path: conflictPath}
		}
		g.metrics.IncGitOperationError("rebase")
		return errors.Wrapf(ctx, rebaseErr, "rebase %s: %s", upstream, out)
	}
	if err := g.runCmd(ctx, g.repoPath, "push"); err != nil {
		g.metrics.IncGitOperationError("push")
		return errors.Wrap(ctx, err, "push after rebase failed")
	}
	return nil
}

// pullMergeAndPush merges upstream into the current branch and pushes.
// Non-overlapping changes are auto-merged by git's three-way merge (result="clean").
// Content conflicts are delegated to g.resolver (result="resolved" on success, "aborted" on failure).
// On resolver failure the merge is aborted so the repo is left in a clean state.
func (g *git) pullMergeAndPush(ctx context.Context, upstream string) error {
	oldHead := g.headCommitSHA(ctx)
	out, mergeErr, rescueErr := g.mergeWithDirtyTreeRescue(ctx, upstream)
	if rescueErr != nil {
		g.metrics.IncGitOperationError("merge")
		g.metrics.IncMergeOutcome("aborted")
		return errors.Wrap(ctx, rescueErr, "merge after dirty-tree rescue failed")
	}
	if mergeErr == nil {
		// Clean merge: git auto-produced a merge commit. Collapse any duplicated
		// top-level frontmatter key the clean merge produced before pushing.
		if dupErr := g.fixCleanMergeDuplicateFrontmatter(ctx); dupErr != nil {
			g.metrics.IncGitOperationError("merge")
			return errors.Wrap(ctx, dupErr, "duplicate frontmatter key check after clean merge")
		}
		g.recordLockOnlyAdvance(ctx, oldHead)
		g.metrics.IncMergeOutcome("clean")
		slog.InfoContext(ctx, "git-rest: merged diverged history", "upstream", upstream)
		if pushErr := g.pushWithRetry(ctx, upstream); pushErr != nil {
			g.metrics.IncGitOperationError("push")
			return errors.Wrap(ctx, pushErr, "push after clean merge failed")
		}
		return nil
	}
	return g.resolveConflictMerge(ctx, upstream, out, mergeErr)
}

// mergeInProgress reports whether the last merge left a MERGE_HEAD, i.e. git
// started the merge and stopped on a conflict. A merge refused because the
// working tree would be overwritten leaves no MERGE_HEAD.
func (g *git) mergeInProgress(ctx context.Context) bool {
	_, err := g.runCmdOutput(ctx, g.repoPath, "rev-parse", "--verify", "--quiet", "MERGE_HEAD")
	return err == nil
}

// mergeWithDirtyTreeRescue runs `git merge --no-edit upstream`, rescuing a dirty
// working tree when (and only when) the merge fails, then retrying the merge
// once inline. It returns the merge output and error, plus a non-nil rescueErr
// when the rescue itself failed — in which case the merge was aborted and the
// caller must return rescueErr without entering the conflict path.
//
// The working tree is inspected BEFORE the merge is attempted, so the decision
// never matches git's abort text. The reset target is HEAD, never upstream:
// this path's HEAD carries local commits that must survive the merge.
//
// A merge that actually started and stopped on a content conflict leaves a
// MERGE_HEAD; such a failure is the resolver's to handle, not a dirty-tree
// abort, so it is never rescued here even when the tree was dirty beforehand.
func (g *git) mergeWithDirtyTreeRescue(
	ctx context.Context,
	upstream string,
) ([]byte, error, error) {
	dirty := g.workingTreeDirty(ctx)
	out, mergeErr := g.runCmdRaw(ctx, g.repoPath, "merge", "--no-edit", upstream)
	if mergeErr == nil || !dirty || g.mergeInProgress(ctx) {
		return out, mergeErr, nil
	}
	if rescueErr := g.rescueDirtyTree(ctx, upstream, "HEAD"); rescueErr != nil {
		// A merge abort must never leave MERGE_HEAD behind.
		_, _ = g.runCmdRaw(ctx, g.repoPath, "merge", "--abort")
		return out, mergeErr, rescueErr
	}
	out, mergeErr = g.runCmdRaw(ctx, g.repoPath, "merge", "--no-edit", upstream)
	return out, mergeErr, nil
}

// conflictKind classifies a conflicted path by which sides of the merge carry
// content in the unmerged index.
type conflictKind int

const (
	// conflictKindContent: both sides changed the path (unmerged stages 1+2+3,
	// or 2+3 for an add/add). The configured ConflictResolver handles it.
	conflictKindContent conflictKind = iota
	// conflictKindOursDeleted: HEAD deleted the path and the upstream side
	// modified it (stages 1+3, no stage 2). git leaves the upstream version in
	// the working tree with no conflict markers.
	conflictKindOursDeleted
	// conflictKindTheirsDeleted: the upstream side deleted the path and HEAD
	// modified it (stages 1+2, no stage 3). This is the shape an operator drain
	// of _conflicts/ produces. git leaves the HEAD version in the working tree.
	conflictKindTheirsDeleted
)

// classifyConflicts reads the unmerged index once and maps each conflicted
// repo-relative path to its conflictKind. A path absent from the returned map is
// treated as conflictKindContent by the caller, so the pre-existing
// resolver-then-quarantine path is the default. Read-only: nothing is created
// on disk. A failed `git ls-files -u` logs a warning and returns an empty map,
// which degrades to today's behaviour rather than wedging a pull.
func (g *git) classifyConflicts(ctx context.Context) map[string]conflictKind {
	kinds := make(map[string]conflictKind)
	out, err := g.runCmdOutput(ctx, g.repoPath, "ls-files", "-u")
	if err != nil {
		slog.WarnContext(
			ctx,
			"git-rest: git ls-files -u failed; treating every conflict as a content conflict",
			"err",
			err.Error(),
		)
		return kinds
	}
	stages := make(map[string]map[int]bool)
	for _, line := range strings.Split(string(out), "\n") {
		meta, path, found := strings.Cut(line, "\t")
		if !found {
			continue
		}
		fields := strings.Fields(meta)
		if len(fields) < 3 {
			continue
		}
		stage, convErr := strconv.Atoi(fields[2])
		if convErr != nil || stage < 1 || stage > 3 {
			continue
		}
		if stages[path] == nil {
			stages[path] = make(map[int]bool)
		}
		stages[path][stage] = true
	}
	for path, s := range stages {
		switch {
		case s[3] && !s[2]:
			kinds[path] = conflictKindOursDeleted
		case s[2] && !s[3]:
			kinds[path] = conflictKindTheirsDeleted
		default:
			kinds[path] = conflictKindContent
		}
	}
	return kinds
}

// stageUpstreamVersion resolves a modify/delete conflict in which HEAD deleted
// the path and the upstream side modified it, by taking the upstream version:
// `git checkout --theirs -- <path>` writes the upstream content into the working
// tree and `git add -- <path>` stages it, clearing the unmerged index entry.
// This is the automated form of the operator's manual repair
// (`git checkout origin/master -- <path>`).
//
// Both commands are required: `git checkout --theirs` alone does not clear the
// unmerged index entry, so the following `git add` is what stages the version
// and resolves the conflict. The `--` separator before the path is required
// because the path comes from git's own output and may contain spaces.
func (g *git) stageUpstreamVersion(ctx context.Context, path string) error {
	if err := g.runCmd(ctx, g.repoPath, "checkout", "--theirs", "--", path); err != nil {
		return errors.Wrapf(ctx, err, "checkout --theirs %s", path)
	}
	if err := g.runCmd(ctx, g.repoPath, "add", "--", path); err != nil {
		return errors.Wrapf(ctx, err, "git add %s", path)
	}
	return nil
}

// acceptUpstreamDeletion resolves a modify/delete conflict in which the upstream
// side deleted the path and HEAD modified it — the shape an operator drain of
// _conflicts/ produces — by accepting the deletion: `git rm -f -- <path>` removes
// the path from the index and the working tree, clearing the unmerged entry so the
// merge can be committed. -f is required because the working-tree copy may differ
// from HEAD's; nothing is lost, because the HEAD commit is the merge's first
// parent and the pre-drain content therefore stays reachable in history.
func (g *git) acceptUpstreamDeletion(ctx context.Context, path string) error {
	if err := g.runCmd(ctx, g.repoPath, "rm", "-f", "--", path); err != nil {
		return errors.Wrapf(ctx, err, "git rm -f %s", path)
	}
	return nil
}

// resolveModifyDelete resolves a modify/delete conflict at the pipeline level and
// reports whether it did. It is called before the configured resolver, because
// neither shipped resolver can resolve one: the marker resolver's git add happens
// to stage the right content for an ours-deleted path, but a marker-less file is
// rejected by the YAML merge resolver, which would quarantine the path instead of
// restoring it.
//
// A theirs-deleted conflict is accepted only when the path is under _conflicts/:
// that is the operator's drain of a quarantined entry (spec 015 Desired Behavior
// 4). A theirs-deleted path outside the quarantine directory is kept as the
// surviving side when the merge-base version is a sub-multiset of it — an
// additive-only local edit, so the upstream deletion loses nothing. Otherwise it
// falls through to the configured resolver, which quarantines it under the YAML
// merge resolver.
func (g *git) resolveModifyDelete(ctx context.Context, path string, kind conflictKind) bool {
	if kind == conflictKindOursDeleted {
		if err := g.stageUpstreamVersion(ctx, path); err != nil {
			slog.WarnContext(
				ctx,
				"git-rest: taking the upstream version for a modify/delete conflict failed",
				"path",
				path,
				"err",
				err.Error(),
			)
			return false
		}
		slog.InfoContext(
			ctx,
			"git-rest: modify/delete conflict resolved by taking the upstream version",
			"path",
			path,
		)
		return true
	}
	if kind == conflictKindTheirsDeleted && isUnderConflictsDir(path) {
		if err := g.acceptUpstreamDeletion(ctx, path); err != nil {
			slog.WarnContext(
				ctx,
				"git-rest: accepting the upstream deletion of a quarantined path failed",
				"path",
				path,
				"err",
				err.Error(),
			)
			return false
		}
		slog.InfoContext(
			ctx,
			"git-rest: accepted upstream deletion of quarantined path",
			"path",
			path,
			"reason",
			"upstream deletion",
		)
		return true
	}
	if kind == conflictKindTheirsDeleted && !isUnderConflictsDir(path) {
		if g.isAdditiveModifyDelete(ctx, path) {
			if err := g.keepOursSide(ctx, path); err != nil {
				slog.WarnContext(
					ctx,
					"git-rest: keeping the surviving side of an additive modify/delete conflict failed",
					"path",
					path,
					"err",
					err.Error(),
				)
				return false
			}
			slog.InfoContext(
				ctx,
				"git-rest: modify/delete conflict resolved by keeping the surviving side",
				"path",
				path,
			)
			return true
		}
	}
	return false
}

// isAdditiveModifyDelete reports whether the merge-base version of path (stage 1)
// is a sub-multiset of the surviving side (stage 2) — an additive-only local edit.
// A missing stage 1 or 2, or a read error, is not additive: the path then falls
// through to the configured resolver, which quarantines it.
func (g *git) isAdditiveModifyDelete(ctx context.Context, path string) bool {
	base, err := g.runCmdOutput(ctx, g.repoPath, "show", ":1:"+path)
	if err != nil {
		slog.WarnContext(
			ctx,
			"git-rest: reading the merge-base version for a modify/delete check failed",
			"path",
			path,
			"err",
			err.Error(),
		)
		return false
	}
	ours, err := g.runCmdOutput(ctx, g.repoPath, "show", ":2:"+path)
	if err != nil {
		slog.WarnContext(
			ctx,
			"git-rest: reading the surviving version for a modify/delete check failed",
			"path",
			path,
			"err",
			err.Error(),
		)
		return false
	}
	return linesSubMultiset(string(base), string(ours))
}

// linesSubMultiset reports whether every line of base appears in ours at least as
// many times — base is a sub-multiset of ours. A dropped duplicate line is not
// counted as present; ordering is ignored.
func linesSubMultiset(base, ours string) bool {
	baseCount := make(map[string]int)
	for _, line := range strings.Split(base, "\n") {
		baseCount[line]++
	}
	oursCount := make(map[string]int)
	for _, line := range strings.Split(ours, "\n") {
		oursCount[line]++
	}
	for line, count := range baseCount {
		if oursCount[line] < count {
			return false
		}
	}
	return true
}

// keepOursSide writes HEAD's version of path into the working tree and stages it,
// clearing the unmerged index entry. It is the checkout --ours + add pair shared
// by the additive modify/delete arm and skipQuarantinedPath.
func (g *git) keepOursSide(ctx context.Context, path string) error {
	if err := g.runCmd(ctx, g.repoPath, "checkout", "--ours", "--", path); err != nil {
		return errors.Wrapf(ctx, err, "checkout --ours %s", path)
	}
	if err := g.runCmd(ctx, g.repoPath, "add", "--", path); err != nil {
		return errors.Wrapf(ctx, err, "git add %s", path)
	}
	return nil
}

// skipQuarantinedPath resolves a conflicted path that already lives under
// _conflicts/ by keeping the local side. `git checkout --ours -- <path>` writes
// HEAD's version into the working tree and `git add -- <path>` clears the
// unmerged index entry, so the merge can commit with the tree byte-identical to
// HEAD and no conflict markers staged. The path is never passed to
// quarantineOne, so the quarantine tree cannot gain a second "_conflicts/" level.
//
// The configured resolver is deliberately not tried: _conflicts/ is
// operator-owned, and a resolver that rewrote a quarantined file would mutate
// the artefact the operator is meant to inspect, silently, on every pull. The
// upstream edit stays reachable in the merge's second parent.
//
// Records the nested_source category exactly once per skipped path and does NOT
// record an aborted merge outcome. Returns false when either git command fails,
// leaving the index entry unmerged so a later commit refuses rather than
// silently dropping the conflict.
func (g *git) skipQuarantinedPath(ctx context.Context, path string) bool {
	if err := g.keepOursSide(ctx, path); err != nil {
		slog.WarnContext(
			ctx,
			"git-rest: keeping the local version of a conflicted path under _conflicts/ failed",
			"path",
			path,
			"err",
			err.Error(),
		)
		return false
	}
	g.metrics.IncResolverFailure(quarantineFailureNested)
	slog.WarnContext(
		ctx,
		"git-rest: nested conflicted path already under _conflicts/ skipped; keeping the local version",
		"path",
		path,
		"reason",
		"path already under _conflicts/; keeping the local version keeps the tree one level deep",
	)
	return true
}

// resolveConflictMerge handles the conflict path of pullMergeAndPush: delegates to g.resolver,
// commits the resolved merge, then pushes. On per-file resolver failure, the failing file is
// quarantined (via read + git rm + write + git add — git refuses to git mv conflicted files)
// into _conflicts/<path>.<ts>.md (or .<ts>.quarantined for non-md).
// The merge commits with format `merge: resolved=[...] quarantined=[...]` if at least one path
// was resolved or quarantined; otherwise the existing abort path runs.
//
// The per-file loop is in resolveConflictPaths (unexported) so the unsafe-path and quarantine
// branches can be unit-tested in package git (internal test file) without going through Pull.
func (g *git) resolveConflictMerge(
	ctx context.Context,
	upstream string,
	mergeOut []byte,
	mergeErr error,
) error {
	conflictPaths := parseMergeConflictPaths(string(mergeOut))
	if len(conflictPaths) == 0 {
		g.metrics.IncGitOperationError("merge")
		g.metrics.IncMergeOutcome("aborted")
		// The merge must never be left in progress. The abort is best-effort in the
		// sense that its own failure is logged rather than returned — `git merge
		// --abort` legitimately fails when no merge is in progress (unrelated
		// histories, an environmental failure), and the merge's own wrapped error is
		// the one the operator needs.
		if _, abortErr := g.runCmdRaw(
			ctx, g.repoPath, "merge", "--abort",
		); abortErr != nil {
			slog.WarnContext(
				ctx,
				"git-rest: git merge --abort failed; repository may still be mid-merge",
				"err",
				abortErr.Error(),
			)
		}
		return errors.Wrapf(
			ctx,
			mergeErr,
			"merge %s: %s",
			upstream,
			strings.TrimSpace(string(mergeOut)),
		)
	}
	return g.resolveConflictPaths(ctx, upstream, conflictPaths)
}

// resolveConflictPaths runs the per-file retry loop on a pre-parsed conflict path list.
// Extracted from resolveConflictMerge so the unsafe-path and quarantine branches can be
// exercised directly from internal tests (package git) without fabricating a real git merge
// output. Returns nil on successful commit+push; returns wrapped ErrConflictResolutionFailed
// on any abort path.
//
// Ordering invariant (do not reorder): validateConflictPathsSafe MUST run BEFORE
// ensureConflictsDir so the unsafe-path abort never creates _conflicts/ as a
// side-effect. Reordering breaks the path-traversal test's negative-evidence
// check. A path that already lives under _conflicts/ is handled per path inside
// resolveEachPath, not by a pre-flight.
func (g *git) resolveConflictPaths(
	ctx context.Context,
	upstream string,
	conflictPaths []string,
) error {
	// Pre-flight: validate ALL paths are safe BEFORE any disk I/O.
	// An unsafe path aborts immediately; ensureConflictsDir must NOT
	// create _conflicts/ on the abort path (caught by code review 2026-06-02).
	if err := g.validateConflictPathsSafe(ctx, conflictPaths); err != nil {
		return err
	}
	// Read-only classification of the unmerged index. It must run after
	// validateConflictPathsSafe and before resolveEachPath, because resolveEachPath
	// dispatches modify/delete conflicts from it. It writes nothing, so the ordering
	// invariant above is preserved.
	kinds := g.classifyConflicts(ctx)
	if err := g.ensureConflictsDir(ctx); err != nil {
		return err
	}

	ts := g.currentDateTimeGetter.Now().Unix()
	resolved, quarantined := g.resolveEachPath(ctx, conflictPaths, kinds, ts)
	if dupErr := g.collapseMergeDuplicateFrontmatterBeforeCommit(
		ctx, ts, &resolved, &quarantined,
	); dupErr != nil {
		_, _ = g.runCmdRaw(ctx, g.repoPath, "merge", "--abort")
		g.metrics.IncMergeOutcome("aborted")
		return errors.Wrap(
			ctx, dupErr, "duplicate frontmatter key check before merge commit",
		)
	}

	// Pathological case: every conflicted path failed BOTH resolve and quarantine.
	if len(resolved) == 0 && len(quarantined) == 0 {
		_, _ = g.runCmdRaw(ctx, g.repoPath, "merge", "--abort")
		g.metrics.IncMergeOutcome("aborted")
		return errors.Wrap(
			ctx,
			ErrConflictResolutionFailed,
			"all conflicted paths failed resolve and quarantine",
		)
	}

	return g.commitAndPushMerge(ctx, upstream, conflictPaths, resolved, quarantined)
}

// validateConflictPathsSafe pre-flights the conflict path list before any disk
// I/O. Returns wrapped ErrConflictResolutionFailed on the first unsafe path
// (records the unsafe_path counter and the aborted merge outcome), nil if
// every path is safe. Pure read of the path list; no file writes.
func (g *git) validateConflictPathsSafe(
	ctx context.Context,
	conflictPaths []string,
) error {
	for _, path := range conflictPaths {
		unsafe, reason := unsafeConflictPath(g.repoPath, path)
		if !unsafe {
			continue
		}
		g.metrics.IncResolverFailure(quarantineFailureUnsafePath)
		slog.WarnContext(
			ctx,
			"git-rest: unsafe conflicted path rejected; aborting merge",
			"path",
			path,
			"reason",
			reason,
		)
		_, _ = g.runCmdRaw(ctx, g.repoPath, "merge", "--abort")
		g.metrics.IncMergeOutcome("aborted")
		return errors.Wrap(
			ctx,
			ErrConflictResolutionFailed,
			"unsafe conflict path",
		)
	}
	return nil
}

// resolveEachPath runs the per-file resolver-or-quarantine loop. All paths in
// conflictPaths MUST already be safe (call validateConflictPathsSafe first).
// Returns (resolved, quarantined). Honors ctx cancellation between iterations
// so a cancelled context interrupts remaining path processing.
//
// Modify/delete conflicts are dispatched to resolveModifyDelete before the
// configured resolver; a path absent from kinds behaves exactly as before and
// goes to the resolver. A path already under _conflicts/ is skipped and kept
// local after the modify/delete dispatch, so it is never quarantined a second
// time and never reaches the configured resolver.
func (g *git) resolveEachPath(
	ctx context.Context,
	conflictPaths []string,
	kinds map[string]conflictKind,
	ts int64,
) ([]string, []string) {
	resolved := make([]string, 0, len(conflictPaths))
	quarantined := make([]string, 0, len(conflictPaths))
	for _, path := range conflictPaths {
		select {
		case <-ctx.Done():
			return resolved, quarantined
		default:
		}
		if g.resolveModifyDelete(ctx, path, kinds[path]) {
			resolved = append(resolved, path)
			continue
		}
		// A path that already lives under _conflicts/ is operator-owned: keep the
		// local side instead of re-quarantining it (which would nest the tree) or
		// handing it to the configured resolver (which would silently rewrite the
		// artefact the operator inspects). The modify/delete dispatch above must run
		// first: an ours-deleted quarantined path has no stage 2, so `checkout
		// --ours` would fail on it, and resolveModifyDelete resolves it by taking
		// the upstream version instead.
		if isUnderConflictsDir(path) {
			if g.skipQuarantinedPath(ctx, path) {
				resolved = append(resolved, path)
			}
			continue
		}
		resolveErr := g.resolver.Resolve(ctx, []string{path})
		if resolveErr == nil {
			resolved = append(resolved, path)
			continue
		}
		cause := QuarantineCauseFromError(resolveErr)
		slog.WarnContext(
			ctx,
			"git-rest: resolver failed on path; attempting quarantine",
			"path",
			path,
			"err",
			resolveErr.Error(),
		)
		if g.quarantineOne(ctx, path, ts, cause) {
			quarantined = append(quarantined, path)
		}
	}
	return resolved, quarantined
}

// commitAndPushMerge sorts the resolved+quarantined lists, builds the fixed-
// format commit message, commits, and pushes. Records the metrics counters
// required by the spec (IncMergeOutcome, IncConflictPaths).
func (g *git) commitAndPushMerge(
	ctx context.Context,
	upstream string,
	conflictPaths, resolved, quarantined []string,
) error {
	sort.Strings(resolved)
	sort.Strings(quarantined)
	commitMsg := "merge: resolved=[" + strings.Join(resolved, ",") +
		"] quarantined=[" + strings.Join(quarantined, ",") + "]"

	if commitErr := g.runCmd(ctx, g.repoPath, "commit", "-m", commitMsg); commitErr != nil {
		_, _ = g.runCmdRaw(ctx, g.repoPath, "merge", "--abort")
		g.metrics.IncGitOperationError("merge")
		return errors.Wrap(ctx, commitErr, "commit resolved merge")
	}
	g.recordLockOnlyAdvance(ctx, g.firstParentSHA(ctx))
	g.metrics.IncMergeOutcome("resolved")
	// Count all conflicted paths the merge touched, including ones that failed both
	// resolve and quarantine (which contributed to the all-fail abort when this
	// commit succeeded but the per-file loop still saw them). Matches the original
	// semantics of `IncConflictPaths(len(conflictPaths))` for the clean case.
	g.metrics.IncConflictPaths(len(conflictPaths))
	slog.InfoContext(
		ctx,
		"git-rest: merge committed with per-file quarantine",
		"resolved",
		resolved,
		"quarantined",
		quarantined,
	)
	if pushErr := g.pushWithRetry(ctx, upstream); pushErr != nil {
		g.metrics.IncGitOperationError("push")
		return errors.Wrap(ctx, pushErr, "push after resolved merge failed")
	}
	return nil
}

// ensureConflictsDir ensures _conflicts/ exists at the repo root. Returns
// a wrapped ErrConflictResolutionFailed (caller aborts) when the path exists
// as a regular file (catastrophic config error) or any stat / mkdir call fails.
func (g *git) ensureConflictsDir(ctx context.Context) error {
	conflictsDirAbs := filepath.Join(g.repoPath, conflictsDirName)
	info, statErr := os.Stat(conflictsDirAbs)
	if statErr == nil {
		if !info.IsDir() {
			slog.ErrorContext(
				ctx,
				"git-rest: _conflicts/ exists as a regular file; aborting merge",
				"path",
				conflictsDirName,
			)
			_, _ = g.runCmdRaw(ctx, g.repoPath, "merge", "--abort")
			g.metrics.IncMergeOutcome("aborted")
			return errors.Wrap(
				ctx,
				ErrConflictResolutionFailed,
				"_conflicts/ is a regular file",
			)
		}
		return nil
	}
	if !os.IsNotExist(statErr) {
		slog.ErrorContext(
			ctx,
			"git-rest: stat _conflicts/ failed; aborting merge",
			"path",
			conflictsDirName,
			"err",
			statErr.Error(),
		)
		_, _ = g.runCmdRaw(ctx, g.repoPath, "merge", "--abort")
		g.metrics.IncMergeOutcome("aborted")
		return errors.Wrapf(ctx, ErrConflictResolutionFailed, "stat _conflicts: %v", statErr)
	}
	if mkErr := os.MkdirAll(conflictsDirAbs, 0o750); mkErr != nil {
		slog.ErrorContext(
			ctx,
			"git-rest: failed to create _conflicts/; aborting merge",
			"path",
			conflictsDirName,
			"err",
			mkErr.Error(),
		)
		_, _ = g.runCmdRaw(ctx, g.repoPath, "merge", "--abort")
		g.metrics.IncMergeOutcome("aborted")
		return errors.Wrapf(ctx, ErrConflictResolutionFailed, "mkdir _conflicts: %v", mkErr)
	}
	return nil
}

// quarantineOne moves one conflicted file to _conflicts/<path>.<ts>.md (or
// .quarantined for non-md). Returns true on success. On any per-step failure
// the function records a quarantine_io_failed counter increment and an ERROR
// log line, then returns false (the per-file loop continues with the next
// path). `git mv` is not used because git refuses to move conflicted files;
// instead we read the source, git rm the source to clear the conflict, then
// write the destination and git add it.
// nolint:funlen // 6 sequential IO steps (read → rm → mkdir → write → add → checkout),
// each with its own metric + slog + early return. Linear flow is clearer than
// extracting per-step helpers that would all share the same signature.
func (g *git) quarantineOne(
	ctx context.Context,
	path string,
	unixSeconds int64,
	cause metrics.QuarantineCause,
) bool {
	// Guard the blocking os.* syscalls (ReadFile, MkdirAll, WriteFile) — these
	// cannot be interrupted by exec.CommandContext, so we check ctx upfront.
	select {
	case <-ctx.Done():
		return false
	default:
	}
	restored, hasRestored, lockErr := g.quarantinedRestoredContent(ctx, path)
	if lockErr != nil {
		slog.ErrorContext(
			ctx,
			"git-rest: quarantine refused: remote lock fields cannot be preserved",
			"path",
			path,
			"err",
			lockErr.Error(),
		)
		return false
	}
	destRel := quarantineDestPath(path, unixSeconds)
	raw, readErr := os.ReadFile(
		filepath.Join(g.repoPath, path),
	) // #nosec G304 -- path is conflict-reported, validated above
	if readErr != nil {
		g.metrics.IncResolverFailure(quarantineFailureIO)
		slog.ErrorContext(
			ctx,
			"git-rest: read conflicted file for quarantine failed",
			"path",
			path,
			"err",
			readErr.Error(),
		)
		return false
	}
	if rmErr := g.runCmd(ctx, g.repoPath, "rm", "--", path); rmErr != nil {
		g.metrics.IncResolverFailure(quarantineFailureIO)
		slog.ErrorContext(
			ctx,
			"git-rest: git rm source for quarantine failed",
			"path",
			path,
			"err",
			rmErr.Error(),
		)
		return false
	}
	destAbs := filepath.Join(g.repoPath, destRel)
	if mkErr := os.MkdirAll(filepath.Dir(destAbs), 0o750); mkErr != nil {
		g.metrics.IncResolverFailure(quarantineFailureIO)
		slog.ErrorContext(
			ctx,
			"git-rest: mkdir dest for quarantine failed",
			"path",
			path,
			"dest",
			destRel,
			"err",
			mkErr.Error(),
		)
		return false
	}
	if wErr := os.WriteFile(destAbs, raw, 0o600); wErr != nil { //nolint:gosec
		g.metrics.IncResolverFailure(quarantineFailureIO)
		slog.ErrorContext(
			ctx,
			"git-rest: write dest for quarantine failed",
			"path",
			path,
			"dest",
			destRel,
			"err",
			wErr.Error(),
		)
		return false
	}
	if addErr := g.runCmd(ctx, g.repoPath, "add", "--", destRel); addErr != nil {
		g.metrics.IncResolverFailure(quarantineFailureIO)
		slog.ErrorContext(
			ctx,
			"git-rest: git add dest for quarantine failed",
			"path",
			path,
			"dest",
			destRel,
			"err",
			addErr.Error(),
		)
		return false
	}
	if coErr := g.runCmd(ctx, g.repoPath, "checkout", "HEAD", "--", path); coErr != nil {
		g.metrics.IncResolverFailure(quarantineFailureIO)
		slog.ErrorContext(
			ctx,
			"git-rest: restore canonical after quarantine failed",
			"path",
			path,
			"err",
			coErr.Error(),
		)
		return false
	}
	slog.InfoContext(ctx, "git-rest: restored canonical after quarantine", "path", path)
	if hasRestored {
		if wErr := os.WriteFile(
			filepath.Join(g.repoPath, path),
			[]byte(restored),
			0o600,
		); wErr != nil {
			g.metrics.IncResolverFailure(quarantineFailureIO)
			slog.ErrorContext(
				ctx,
				"git-rest: write restored lock fields after quarantine failed",
				"path",
				path,
				"err",
				wErr.Error(),
			)
			return false
		}
		if addErr := g.runCmd(ctx, g.repoPath, "add", "--", path); addErr != nil {
			g.metrics.IncResolverFailure(quarantineFailureIO)
			slog.ErrorContext(
				ctx,
				"git-rest: stage restored lock fields after quarantine failed",
				"path",
				path,
				"err",
				addErr.Error(),
			)
			return false
		}
		slog.InfoContext(
			ctx,
			"git-rest: kept remote lock fields on quarantined path",
			"path",
			path,
		)
	}
	g.metrics.IncQuarantinedFiles()
	g.metrics.IncQuarantineCause(cause)
	slog.WarnContext(
		ctx,
		"git-rest: quarantined conflicted file",
		"path",
		path,
		"dest",
		destRel,
	)
	return true
}

// quarantinedRestoredContent returns the content the quarantined path is
// restored to when the lock path is enabled: HEAD's version with the remote
// (index stage 3) side's lock_* fields kept verbatim. ok is false when the lock
// path is disabled, HEAD's version cannot be read, or the rewrite changes
// nothing. A non-nil error fails closed: the remote lock state cannot be
// established while the restored page carries a lock key, so the quarantine
// must not commit a page without its lock.
func (g *git) quarantinedRestoredContent(
	ctx context.Context,
	path string,
) (string, bool, error) {
	if !g.lockEnabled {
		return "", false, nil
	}
	headContent, headErr := g.showFileAt(ctx, "HEAD", path)
	if headErr != nil {
		slog.WarnContext(
			ctx,
			"git-rest: quarantine could not read HEAD version for lock restore",
			"path",
			path,
			"err",
			headErr.Error(),
		)
		return "", false, nil
	}
	conflicted, conflictedErr := os.ReadFile(
		filepath.Join(g.repoPath, path),
	) // #nosec G304 -- path is conflict-reported, validated above
	if conflictedErr != nil {
		g.metrics.IncResolverFailure(quarantineFailureIO)
		return "", false, errors.Wrapf(
			ctx,
			ErrConflictResolutionFailed,
			"read conflicted file for lock restore: %v",
			conflictedErr,
		)
	}
	remote, present, readErr := remoteConflictSide(ctx, g.repoPath, path)
	updated, applyErr := applyRemoteLockFieldsFromRead(
		ctx,
		string(headContent),
		remote,
		present,
		readErr,
		contentCarriesLockField(string(conflicted)),
	)
	if applyErr != nil {
		return "", false, applyErr
	}
	if updated == string(headContent) {
		return "", false, nil
	}
	return updated, true, nil
}

// recoverAbandonedMerge aborts an interrupted merge (.git/MERGE_HEAD present).
// Returns (true, nil) when a merge was aborted, (false, nil) when none was present,
// and (true, ErrRepoUnrecoverable) when abort failed.
func (g *git) recoverAbandonedMerge(ctx context.Context) (bool, error) {
	mergeHeadFile := filepath.Join(g.repoPath, ".git", "MERGE_HEAD")
	if _, err := os.Stat(mergeHeadFile); err != nil {
		return false, nil
	}
	out, abortErr := g.runCmdRaw(ctx, g.repoPath, "merge", "--abort")
	if abortErr != nil {
		return true, errors.Wrapf(
			ctx,
			ErrRepoUnrecoverable,
			"git merge --abort failed: %s",
			strings.TrimSpace(string(out)),
		)
	}
	slog.InfoContext(ctx, "git-rest: recovered from abandoned merge")
	return true, nil
}

// recoverRepoState checks whether the repository is in an abandoned-rebase or
// bare-detached-HEAD state and heals it before the normal pull flow runs.
// Returns nil for a healthy repo (no-op, emits no log lines).
// Returns errors.Wrap(ErrRepoUnrecoverable, ...) for states that cannot be healed.
func (g *git) recoverRepoState(ctx context.Context) error {
	// Abandoned merge: .git/MERGE_HEAD present means a previous merge was interrupted
	// (e.g. process killed mid-merge or resolver panicked). Abort it so Pull can run cleanly.
	if recovered, err := g.recoverAbandonedMerge(ctx); recovered || err != nil {
		return err
	}

	rebaseMergeDir := filepath.Join(g.repoPath, ".git", "rebase-merge")
	rebaseApplyDir := filepath.Join(g.repoPath, ".git", "rebase-apply")

	_, errMerge := os.Stat(rebaseMergeDir)
	_, errApply := os.Stat(rebaseApplyDir)

	if errMerge == nil || errApply == nil {
		// Abandoned rebase: abort it so Pull can run the normal fetch→state-machine flow.
		out, err := g.runCmdRaw(ctx, g.repoPath, "rebase", "--abort")
		if err != nil {
			return errors.Wrapf(
				ctx,
				ErrRepoUnrecoverable,
				"git rebase --abort failed: %s",
				strings.TrimSpace(string(out)),
			)
		}
		headOut, _ := g.runCmdOutput(ctx, g.repoPath, "rev-parse", "--abbrev-ref", "HEAD")
		slog.InfoContext(
			ctx,
			"git-rest: recovered from abandoned rebase",
			"branch",
			strings.TrimSpace(string(headOut)),
		)
		return nil
	}

	// Check if HEAD is detached (no rebase in progress).
	headOut, err := g.runCmdOutput(ctx, g.repoPath, "rev-parse", "--abbrev-ref", "HEAD")
	if err != nil {
		// Cannot determine HEAD state — Pull's HEAD probe reports it as ErrRepoUnrecoverable.
		return nil
	}
	if strings.TrimSpace(string(headOut)) != "HEAD" {
		// HEAD is on a branch — healthy state, no-op.
		return nil
	}

	// Bare detached HEAD: resolve the default branch from refs/remotes/origin/HEAD.
	symrefOut, err := g.runCmdOutput(ctx, g.repoPath, "symbolic-ref", "refs/remotes/origin/HEAD")
	if err != nil {
		return errors.Wrap(
			ctx,
			ErrRepoUnrecoverable,
			"cannot determine default branch: refs/remotes/origin/HEAD not set",
		)
	}
	// symrefOut = "refs/remotes/origin/main\n" — strip the known prefix.
	const remotePrefix = "refs/remotes/origin/"
	trimmed := strings.TrimSpace(string(symrefOut))
	if !strings.HasPrefix(trimmed, remotePrefix) {
		return errors.Wrapf(
			ctx,
			ErrRepoUnrecoverable,
			"unexpected symbolic-ref format: %s",
			trimmed,
		)
	}
	branch := strings.TrimPrefix(trimmed, remotePrefix)

	if err := g.runCmd(ctx, g.repoPath, "checkout", branch); err != nil {
		return errors.Wrapf(
			ctx,
			ErrRepoUnrecoverable,
			"git checkout %s failed during detached-HEAD recovery",
			branch,
		)
	}
	if err := g.runCmd(ctx, g.repoPath, "branch", "--set-upstream-to=origin/"+branch, branch); err != nil {
		return errors.Wrapf(
			ctx,
			ErrRepoUnrecoverable,
			"git branch --set-upstream-to=origin/%s failed",
			branch,
		)
	}
	slog.InfoContext(ctx, "git-rest: recovered from detached HEAD", "branch", branch)
	return nil
}

// cleanupStaleLocksForCycle removes stale *.lock files under .git before a pull
// cycle. A lock is removed only when no live process holds an open file
// descriptor on it. When liveness cannot be determined the lock is left in place
// and a warning is logged — never fall back to an unconditional remove, which
// could delete the lock of a concurrent git process.
//
// Scope matches the boot-time cleanupStaleLocks in main.go: every *.lock under
// .git, not only index.lock. The boot cleanup stays unconditional because a lock
// present at boot can only belong to a process that no longer exists.
func (g *git) cleanupStaleLocksForCycle(ctx context.Context) error {
	return g.cleanupStaleLocks(ctx, lockHeldByProcess)
}

// cleanupStaleLocks walks every *.lock under .git and removes the ones the probe
// reports as not held by any live process. The probe is injected so the
// undetermined-liveness branch can be exercised without process-level state.
func (g *git) cleanupStaleLocks(
	ctx context.Context,
	probe func(context.Context, string) (bool, bool),
) error {
	gitDir := filepath.Join(g.repoPath, ".git")
	if _, err := os.Stat(gitDir); os.IsNotExist(err) {
		return nil
	} else if err != nil {
		return errors.Wrapf(ctx, err, "stat %s", gitDir)
	}
	return filepath.WalkDir(gitDir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			slog.WarnContext(
				ctx, "walk error during per-cycle lock cleanup", "path", path, "error", walkErr,
			)
			return nil
		}
		if d.IsDir() {
			// git never creates a lock under objects/, and that directory holds one
			// entry per loose object. Descending it on every pull cycle would cost
			// O(objects) on the mutex that serializes every API request.
			if d.Name() == "objects" {
				return fs.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".lock") {
			return nil
		}
		held, determined := probe(ctx, path)
		if !determined {
			slog.WarnContext(
				ctx, "stale lock liveness undetermined; leaving lock in place", "path", path,
			)
			return nil
		}
		if held {
			return nil
		}
		rmErr := os.Remove(
			path,
		) // #nosec G122 -- path is under the repo's own .git and the liveness probe cleared it
		if rmErr != nil {
			if !os.IsNotExist(rmErr) {
				slog.WarnContext(
					ctx,
					"failed to remove stale lock during pull cycle",
					"path",
					path,
					"error",
					rmErr,
				)
			}
			return nil
		}
		slog.InfoContext(ctx, "stale lock removed during pull cycle", "path", path)
		return nil
	})
}

// lockHeldByProcess reports whether any live process holds an open file
// descriptor on path, and whether that could be determined. The probe is
// deliberately a file-descriptor check: git creates *.lock files with
// O_CREAT|O_EXCL and never takes an OS lock on them, so flock/fcntl cannot see a
// live git process. darwin uses lsof; linux reads /proc/<pid>/fd and compares
// file identity with os.SameFile. If neither probe is available the result is
// (false, false) — the caller must leave the lock alone.
func lockHeldByProcess(ctx context.Context, path string) (bool, bool) {
	if _, err := os.Stat(path); err != nil {
		// The lock is already gone: there is nothing to protect, and that is a
		// determined answer. Probed before the backends so a missing path never
		// reaches lsof, which reports it on stderr and would read as undetermined.
		return false, os.IsNotExist(err)
	}
	if held, determined := lockHeldByLsof(ctx, path); determined {
		return held, true
	}
	return lockHeldByProc(ctx, path)
}

// parseLsofPIDList parses the output of `lsof -t`. A real lsof prints one bare
// pid per line and nothing else; every non-empty line must therefore be a
// positive decimal integer. Any other shape — a tab-separated listing, a path,
// a header, a warning — makes the whole output untrustworthy, and ok is false.
// Empty or whitespace-only output is likewise not evidence.
func parseLsofPIDList(out string) (pids []string, ok bool) {
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		digits := true
		for _, r := range line {
			if r < '0' || r > '9' {
				digits = false
				break
			}
		}
		pid, err := strconv.Atoi(line)
		if !digits || err != nil || pid <= 0 {
			return nil, false
		}
		pids = append(pids, line)
	}
	if len(pids) == 0 {
		return nil, false
	}
	return pids, true
}

// lockHeldByLsof probes with lsof. A real `lsof -t` prints one bare pid per line
// and exits 1 when nothing holds the file. A binary that prints anything else is
// not evidence: the agent image's /usr/bin/lsof is the busybox applet, which
// ignores -t and exits 0 with a full open-file listing. Such output is treated
// as undetermined so the /proc probe answers instead.
func lockHeldByLsof(ctx context.Context, path string) (bool, bool) {
	if _, err := exec.LookPath("lsof"); err != nil {
		return false, false
	}
	// #nosec G204 -- binary is hardcoded to "lsof"; path is an internal repo path
	out, err := exec.CommandContext(ctx, "lsof", "-t", path).Output()
	if err == nil {
		pids, ok := parseLsofPIDList(string(out))
		if !ok {
			return false, false
		}
		return len(pids) > 0, true
	}
	var exitErr *exec.ExitError
	if stderrors.As(err, &exitErr) && exitErr.ExitCode() == 1 && len(exitErr.Stderr) == 0 {
		// lsof exits 1 both when nothing holds the file and when it cannot inspect
		// it. Only an error-free exit is evidence, so a non-empty stderr stays
		// undetermined and the caller leaves the lock alone.
		return false, true
	}
	return false, false
}

// procFDScan classifies the outcome of inspecting one /proc/<pid>/fd directory.
type procFDScan int

const (
	// procScanVanished means the pid exited between listing /proc and reading its
	// fds. Benign: a dead process holds no lock.
	procScanVanished procFDScan = iota
	// procScanUnreadable means the pid exists but its fds could not be inspected,
	// so a holder under another uid would be invisible.
	procScanUnreadable
	// procScanReadable means every fd of the pid was inspected.
	procScanReadable
)

// scanProcFDs reports whether pidDir's process holds an open descriptor on
// lockInfo, and how conclusive the scan was.
func scanProcFDs(pidDir string, lockInfo os.FileInfo) (bool, procFDScan) {
	fdDir := filepath.Join(pidDir, "fd")
	fds, err := os.ReadDir(fdDir)
	if err != nil {
		if os.IsNotExist(err) {
			return false, procScanVanished
		}
		return false, procScanUnreadable
	}
	for _, fd := range fds {
		fdInfo, err := os.Stat(filepath.Join(fdDir, fd.Name()))
		if err != nil {
			continue
		}
		if os.SameFile(lockInfo, fdInfo) {
			return true, procScanReadable
		}
	}
	return false, procScanReadable
}

// isPIDDirName reports whether a /proc entry name is a pid.
func isPIDDirName(name string) bool {
	_, err := strconv.Atoi(name)
	return err == nil
}

// lockHeldByProc probes /proc/<pid>/fd, which exists on linux and not on macOS.
// A pid whose fd directory has vanished is skipped: the process exited, which is
// benign. A pid that exists but cannot be inspected is a visibility gap — a
// holder under another uid would be invisible — so the scan is not conclusive.
// The result is undetermined when no pid could be read or when any pid was
// visible-but-unreadable.
func lockHeldByProc(ctx context.Context, path string) (bool, bool) {
	lockInfo, err := os.Stat(path)
	if err != nil {
		// The lock vanished; there is nothing to protect.
		return false, os.IsNotExist(err)
	}
	procEntries, err := os.ReadDir("/proc")
	if err != nil {
		return false, false
	}
	readable, unreadable := 0, 0
	for _, entry := range procEntries {
		if !entry.IsDir() || !isPIDDirName(entry.Name()) {
			continue
		}
		held, scan := scanProcFDs(filepath.Join("/proc", entry.Name()), lockInfo)
		if held {
			return true, true
		}
		switch scan {
		case procScanReadable:
			readable++
		case procScanUnreadable:
			unreadable++
		}
		if ctx.Err() != nil {
			return false, false
		}
	}
	if readable == 0 || unreadable > 0 {
		return false, false
	}
	return false, true
}

// defaultFlushTimeout is the budget for the pre-pull flush when FLUSH_TIMEOUT
// is not set. It is deliberately independent of the pull budget: the retry
// fetch after a rejected push can take minutes while the server builds the
// pack, far longer than pullDeadline/3 allows.
const defaultFlushTimeout = libtime.Duration(10 * time.Minute)

// flushTimeoutOrDefault returns the configured flush budget, or the default
// when the field is unset (a git built by struct literal would otherwise get a
// zero budget).
func (g *git) flushTimeoutOrDefault() libtime.Duration {
	if g.flushTimeout <= 0 {
		return defaultFlushTimeout
	}
	return g.flushTimeout
}

// beginBackgroundFlush starts the pre-pull flush of the pending write set on a
// context detached from the caller's deadline and bounded by flushTimeout,
// unless a flush is already in flight; it returns a channel that is closed once
// the in-flight flush has finished. The flush holds g.mu only for its local
// work (reading the pending set, building the message and running git commit)
// and releases it before the push, so a lock take or release, a pull or an
// ordinary write acquires it and completes while the flush push is in flight. A
// flush that is cut by its own deadline logs git-rest: flush deadline exceeded.
func (g *git) beginBackgroundFlush(ctx context.Context) <-chan struct{} {
	g.flushMu.Lock()
	defer g.flushMu.Unlock()
	if g.flushDone != nil {
		return g.flushDone
	}
	done := make(chan struct{})
	g.flushDone = done
	timeout := g.flushTimeoutOrDefault().Duration()
	flushCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
	flushCtx, _ = withPushTiming(flushCtx)
	_ = run.Run(flushCtx, func(flushCtx context.Context) error {
		defer cancel()
		defer func() {
			g.flushMu.Lock()
			g.flushDone = nil
			g.flushMu.Unlock()
			close(done)
		}()
		if err := g.lockWithContext(flushCtx); err != nil {
			slog.WarnContext(ctx, "git-rest: flush lock wait cancelled", "error", err)
			return nil
		}
		lease := newRepoLockLease(g)
		defer lease.release()
		if len(g.pending) > 0 {
			slog.InfoContext(
				ctx,
				"git-rest: flush started",
				"flush_timeout", timeout.String(),
				"paths", len(g.pending),
			)
		}
		if err := g.flushPendingLocked(withRepoLockLease(flushCtx, lease)); err != nil {
			if errors.Is(flushCtx.Err(), context.DeadlineExceeded) {
				slog.WarnContext(
					ctx,
					"git-rest: flush deadline exceeded",
					"timeout", timeout.String(),
					"error", err,
				)
			}
			slog.WarnContext(ctx, "git-rest: flush pending writes before pull failed", "error", err)
		}
		return nil
	})
	return done
}

// Pull runs the pre-pull flush, then takes the repo mutex, skips a repo with no
// remote, heals any abandoned entry state (abandoned rebase / detached HEAD),
// resolves the upstream tracking ref from @{u} — never a hardcoded branch name
// — and delegates the sync itself to syncWithUpstream. See syncWithUpstream
// for the 4-state machine and for the dirty-working-tree rescue that the
// fast-forward case may trigger.
//
// The pre-pull flush runs in its own goroutine on a budget of its own
// (flushTimeout), independent of the pull deadline: on a large repository the
// retry fetch after a rejected push can take minutes while the server builds
// the pack, far longer than the pull budget allows. Pull waits for the flush
// only until its own context expires; a flush still running at the pull
// deadline keeps running on its budget, and the next pull cycle picks up its
// result.
func (g *git) Pull(ctx context.Context) error {
	ctx, _ = withPushTiming(ctx)
	start := g.currentDateTimeGetter.Now()
	defer func() {
		g.metrics.ObserveGitOperation("pull", time.Since(time.Time(start)).Seconds())
	}()

	flushDone := g.beginBackgroundFlush(ctx)
	select {
	case <-flushDone:
	case <-ctx.Done():
		slog.WarnContext(
			ctx,
			"git-rest: pull skipped: flush still running at pull deadline",
			"flush_timeout", g.flushTimeoutOrDefault().String(),
			"error", ctx.Err(),
		)
		return nil
	}

	if err := g.lockWithContext(ctx); err != nil {
		return errors.Wrap(ctx, err, "pull lock")
	}
	lease := newRepoLockLease(g)
	defer lease.release()
	ctx = withRepoLockLease(ctx, lease)
	// Refresh the backlog gauge once per pull cycle, after the merge attempt has
	// resolved. Registering this defer after the lease release defer keeps the
	// walk under the mutex when the lease is held and runs it on every exit path,
	// so a no-op pull still counts a deleted quarantine file down.
	defer g.refreshQuarantinedBacklog(ctx)

	pullStart := time.Now()
	pullDeadlineText := "none"
	if pullDeadline, ok := ctx.Deadline(); ok {
		pullDeadlineText = pullDeadline.Format(time.RFC3339Nano)
	}
	slog.InfoContext(
		ctx,
		"git-rest: pull budget pull_start="+pullStart.Format(time.RFC3339Nano)+
			" pull_deadline="+pullDeadlineText+
			" flush_timeout="+g.flushTimeoutOrDefault().String(),
	)

	if !g.hasRemote(ctx) {
		slog.DebugContext(ctx, "git pull skipped: no remote configured")
		return nil
	}

	// Clear locks left by a process that no longer exists before any git command
	// needs the index. A lock held by a live process is left alone.
	if err := g.cleanupStaleLocksForCycle(ctx); err != nil {
		slog.WarnContext(ctx, "stale lock cleanup failed", "error", err)
	}

	// Entry-state recovery: abort any abandoned rebase or restore a detached HEAD
	// before @{u} resolution, which fails on any non-branch HEAD.
	if err := g.recoverRepoState(ctx); err != nil {
		g.metrics.IncGitOperationError("pull")
		return err
	}

	// An unresolvable HEAD means there is no usable repository. Without this
	// check the @{u} lookup below reports "HEAD does not point to a branch",
	// which reads as a repository-state problem rather than the missing-clone
	// problem it is. Surface it as unrecoverable instead.
	if _, err := g.runCmdOutput(
		ctx, g.repoPath, "rev-parse", "--verify", "--quiet", "HEAD",
	); err != nil {
		g.metrics.IncGitOperationError("pull")
		return errors.Wrap(ctx, ErrRepoUnrecoverable, "HEAD cannot be resolved")
	}

	upstreamOut, err := g.runCmdOutput(
		ctx, g.repoPath, "rev-parse", "--abbrev-ref", "--symbolic-full-name", "@{u}",
	)
	if err != nil {
		g.metrics.IncGitOperationError("pull")
		return errors.Wrap(ctx, err, "no upstream configured")
	}
	upstream := strings.TrimSpace(string(upstreamOut))

	// Commit any pending write staged while the pre-pull flush was pushing, so
	// the sync's merges start from a clean tree instead of rescuing and resetting
	// an acknowledged write away.
	if err := g.commitPendingLocked(ctx); err != nil {
		g.metrics.IncGitOperationError("pull")
		return err
	}

	return g.syncWithUpstream(ctx, upstream)
}

// syncWithUpstream runs the deterministic 4-state sync against the resolved
// upstream tracking ref:
//   - local == remote        → no-op
//   - local clean, remote new → fast-forward (git merge --ff-only), with a
//     dirty-working-tree rescue when the merge refuses to clobber the tree
//   - local ahead, remote same → push
//   - diverged (both ahead)  → merge + push via pullMergeAndPush
//
// It recurses ONCE after a successful dirty-tree rescue, to re-evaluate the
// state machine. It must never call g.Pull(ctx): Pull holds g.mu for its whole
// body and sync.Mutex is not reentrant. Recursion depth is bounded to one — the
// rescue resets and cleans the working tree, so the re-evaluated pass can never
// take the dirty-tree branch again.
func (g *git) syncWithUpstream(ctx context.Context, upstream string) error {
	localSHA, remoteSHA, baseSHA, err := g.pullFetchSHAs(ctx, upstream)
	if err != nil {
		return err
	}

	switch {
	case localSHA == remoteSHA:
		return nil
	case localSHA == baseSHA:
		rescued, err := g.fastForwardOrRescue(ctx, upstream)
		if err != nil {
			return err
		}
		if rescued {
			return g.syncWithUpstream(ctx, upstream)
		}
		return nil
	case remoteSHA == baseSHA:
		if err := g.pushWithRetry(ctx, upstream); err != nil {
			g.metrics.IncGitOperationError("push")
			return errors.Wrap(ctx, err, "push failed")
		}
		return nil
	default:
		return g.pullMergeAndPush(ctx, upstream)
	}
}

// fastForwardOrRescue handles the localSHA == baseSHA case. Returns
// (rescued, err): rescued is true only when a dirty-working-tree rescue
// succeeded, which tells the caller to re-evaluate the state machine.
//
// The working tree is inspected BEFORE the merge is attempted, so the decision
// never depends on matching git's abort text. A failing git status reports a
// clean tree, so the merge is still attempted and its own error surfaces.
func (g *git) fastForwardOrRescue(ctx context.Context, upstream string) (bool, error) {
	dirty := g.workingTreeDirty(ctx)
	oldHead := g.headCommitSHA(ctx)

	mergeErr := g.runCmd(ctx, g.repoPath, "merge", "--ff-only", upstream)
	if mergeErr == nil {
		g.recordLockOnlyAdvance(ctx, oldHead)
		return false, nil
	}
	if !dirty {
		g.metrics.IncGitOperationError("pull")
		return false, errors.Wrap(ctx, mergeErr, "fast-forward merge failed")
	}
	if err := g.rescueDirtyTree(ctx, upstream, upstream); err != nil {
		// The pull did NOT succeed: the rescue push failed and the repo is left
		// dirty and not-ready, so the existing git-operation-error signal — and the
		// alert on it at helm/templates/alerts.yaml:16 — must still fire.
		g.metrics.IncGitOperationError("pull")
		return false, err
	}
	g.recordLockOnlyAdvance(ctx, oldHead)
	return true, nil
}

// workingTreeDirty reports whether `git status --porcelain` lists at least one
// path — a staged change, an unstaged change to a tracked file, a deletion, or an
// untracked file. A FAILING `git status` reports false, so the caller still
// attempts the merge and surfaces the merge's own error.
func (g *git) workingTreeDirty(ctx context.Context) bool {
	out, err := g.runCmdOutput(ctx, g.repoPath, "status", "--porcelain")
	if err != nil {
		slog.WarnContext(
			ctx,
			"git-rest: git status failed before fast-forward; treating tree as clean",
			"err",
			err.Error(),
		)
		return false
	}
	return strings.TrimSpace(string(out)) != ""
}

// createRescueCommit writes a commit object capturing the whole working-tree
// state — staged, unstaged, deletions and untracked, excluding .gitignore'd
// paths — against HEAD as parent, WITHOUT moving HEAD and WITHOUT touching the
// real index. Returns the commit SHA and the captured paths (repo-relative).
func (g *git) createRescueCommit(ctx context.Context) (string, []string, error) {
	indexDir, err := os.MkdirTemp("", "git-rest-rescue-index-*")
	if err != nil {
		return "", nil, errors.Wrap(ctx, err, "create temporary index dir")
	}
	defer func() { _ = os.RemoveAll(indexDir) }()
	// The temporary index path must NOT exist yet: git rejects a zero-byte index
	// with "index file smaller than expected".
	indexFile := filepath.Join(indexDir, "index")
	env := []string{"GIT_INDEX_FILE=" + indexFile}

	if err := g.runCmdEnv(ctx, g.repoPath, env, "add", "-A"); err != nil {
		return "", nil, errors.Wrap(ctx, err, "stage working tree into temporary index")
	}
	treeOut, err := g.runCmdOutputEnv(ctx, g.repoPath, env, "write-tree")
	if err != nil {
		return "", nil, errors.Wrap(ctx, err, "write rescue tree")
	}
	tree := strings.TrimSpace(string(treeOut))

	commitOut, err := g.runCmdOutput(
		ctx,
		g.repoPath,
		"commit-tree",
		tree,
		"-p",
		"HEAD",
		"-m",
		"git-rest: rescue dirty working tree",
	)
	if err != nil {
		return "", nil, errors.Wrap(ctx, err, "create rescue commit object")
	}
	commit := strings.TrimSpace(string(commitOut))

	pathsOut, err := g.runCmdOutput(ctx, g.repoPath, "diff", "--name-only", "HEAD", commit)
	if err != nil {
		return "", nil, errors.Wrap(ctx, err, "list rescued paths")
	}
	paths := make([]string, 0, 8)
	for _, line := range strings.Split(strings.TrimSpace(string(pathsOut)), "\n") {
		if line != "" {
			paths = append(paths, line)
		}
	}
	return commit, paths, nil
}

// rescueDirtyTree captures the whole working-tree state on a
// rescue/<timestamp> branch and pushes it to the upstream remote. Only after that
// push succeeds does it return the working tree to the reset state
// (reset --hard + clean -fd). It never discards a change: a failed push leaves
// HEAD unmoved, the working tree dirty, and the local rescue ref in place so the
// push can be retried by hand.
//
// resetRef is path-dependent and load-bearing: the fast-forward path passes the
// upstream tracking ref (its HEAD holds no unique commit), while the diverged,
// push-retry and startup paths pass "HEAD" so the local commits they are about
// to merge survive. It is never a hardcoded branch name.
func (g *git) rescueDirtyTree(ctx context.Context, upstream, resetRef string) error {
	branch := "rescue/" + g.currentDateTimeGetter.Now().UTC().Format("20060102T150405Z")

	commit, paths, err := g.createRescueCommit(ctx)
	if err != nil {
		return err
	}

	if err := g.runCmd(ctx, g.repoPath, "update-ref", "refs/heads/"+branch, commit); err != nil {
		return errors.Wrapf(ctx, err, "create local rescue ref %s", branch)
	}

	remote := strings.SplitN(upstream, "/", 2)[0]
	// The rescue push runs with the repository mutex held: a write that got the
	// mutex during the push would be staged and acknowledged and then wiped by
	// the reset --hard and clean -fd below. Rescues are rare, so the short push
	// under the mutex is the cheaper guarantee. The push metric's branch label
	// resolves the served branch via servedBranch(ctx); the rescued ref is
	// rescue/<ts>, not the served branch, but the served branch names the
	// repository the rescue push ran against.
	out, pushErr := g.runPushOnce(
		ctx,
		"push",
		remote,
		"refs/heads/"+branch+":refs/heads/"+branch,
	)
	if pushErr != nil {
		slog.ErrorContext(
			ctx,
			"rescue push failed, leaving repo for inspection",
			"branch",
			branch,
			"err",
			pushErr.Error(),
			"output",
			strings.TrimSpace(string(out)),
		)
		return errors.Wrapf(
			ctx,
			pushErr,
			"rescue push failed, leaving repo for inspection: %s",
			strings.TrimSpace(string(out)),
		)
	}

	slog.InfoContext(
		ctx,
		"rescue branch pushed",
		"branch",
		branch,
		"files",
		len(paths),
		"paths",
		strings.Join(paths, ","),
	)

	g.metrics.IncPullRescue()

	// Only now is the content safe on the remote, so only now may the local
	// working tree be returned to the upstream state.
	if err := g.runCmd(ctx, g.repoPath, "reset", "--hard", resetRef); err != nil {
		return errors.Wrapf(ctx, err, "reset --hard %s after rescue", resetRef)
	}
	if err := g.runCmd(ctx, g.repoPath, "clean", "-fd"); err != nil {
		return errors.Wrap(ctx, err, "git clean -fd after rescue")
	}
	return nil
}

// Clone clones remoteURL into the repository path.
func (g *git) Clone(ctx context.Context, remoteURL RemoteURL) error {
	if err := g.lockWithContext(ctx); err != nil {
		return errors.Wrap(ctx, err, "clone lock")
	}
	defer g.mu.Unlock()
	start := g.currentDateTimeGetter.Now()
	defer func() { g.metrics.ObserveGitOperation("clone", time.Since(time.Time(start)).Seconds()) }()
	return g.runCmd(
		ctx,
		filepath.Dir(g.repoPath),
		"clone",
		string(remoteURL),
		filepath.Base(g.repoPath),
	)
}

// Init initialises a new empty git repository at the repo path.
func (g *git) Init(ctx context.Context) error {
	if err := g.lockWithContext(ctx); err != nil {
		return errors.Wrap(ctx, err, "init lock")
	}
	defer g.mu.Unlock()
	start := g.currentDateTimeGetter.Now()
	defer func() { g.metrics.ObserveGitOperation("init", time.Since(time.Time(start)).Seconds()) }()
	if err := g.runCmd(ctx, g.repoPath, "init"); err != nil {
		g.metrics.IncGitOperationError("init")
		return errors.Wrap(ctx, err, "git init")
	}
	return nil
}

// ConfigureUser sets the git user.name and user.email in the repository config.
// Empty strings are skipped. This runs once at startup before concurrent operations.
func (g *git) ConfigureUser(ctx context.Context, name string, email string) error {
	if name != "" {
		if err := g.runCmd(ctx, g.repoPath, "config", "user.name", name); err != nil {
			return errors.Wrapf(ctx, err, "set git user.name %s", name)
		}
	}
	if email != "" {
		if err := g.runCmd(ctx, g.repoPath, "config", "user.email", email); err != nil {
			return errors.Wrapf(ctx, err, "set git user.email %s", email)
		}
	}
	return nil
}

// packMemoryConfig bounds how much memory git may spend building a packfile.
//
// The values are deliberately conservative. A repack that takes longer is
// cheap; a repack that OOMKills the container is not.
var packMemoryConfig = []struct{ key, value string }{
	// pack.windowMemory defaults to unlimited and pack.deltaCacheSize to 256m.
	// Together they let a single pack-objects allocate several hundred MiB on a
	// repository this size, which is most of a 512Mi cgroup on its own.
	{"pack.windowMemory", "64m"},
	{"pack.deltaCacheSize", "32m"},
	{"pack.threads", "1"},
}

// ConfigurePackMemory bounds the memory git may use when it builds a packfile,
// writing the limits into the repository config.
//
// It exists because git's auto-maintenance runs on git's own schedule, inside
// this container, with no awareness of the container's memory limit. `git gc`
// forks `git repack` which forks `git pack-objects`, and pack-objects' default
// budget is sized for a workstation rather than a 512Mi cgroup. Measured on
// 2026-09-29: one pack-objects held 393 MiB of RSS against a cgroup anonymous
// figure of 375 MiB, driving the vault to its limit and OOMKilling it — which in
// turn stalled every task-file write the agent platform depends on.
//
// The repository config is the right home rather than the process environment:
// auto-maintenance is triggered from inside arbitrary git commands, so a limit
// that only applies to the commands this service launches directly would not
// bind the one that actually matters.
//
// This runs once at startup, before concurrent operations.
func (g *git) ConfigurePackMemory(ctx context.Context) error {
	for _, entry := range packMemoryConfig {
		if err := g.runCmd(ctx, g.repoPath, "config", entry.key, entry.value); err != nil {
			return errors.Wrapf(ctx, err, "set git %s %s", entry.key, entry.value)
		}
	}
	return nil
}

// maintenanceConfig turns off both ways git starts maintenance on its own.
var maintenanceConfig = []struct{ key, value string }{
	// gc.auto=0 disables the loose-object and pack-count triggers of `git gc --auto`.
	{"gc.auto", "0"},
	// maintenance.auto=false stops commands such as commit, fetch and merge from
	// spawning `git maintenance run --auto` at all.
	{"maintenance.auto", "false"},
}

// ConfigureMaintenance disables git's auto-maintenance, writing the settings
// into the repository config.
//
// It exists because auto-maintenance decides for itself when to run, and on a
// large repository in a CPU-limited container it can run back to back. Measured
// on 2026-12-08: one vault ran `git gc` -> `git prune` with no gap for more than
// a day, each run about 30 minutes, and the container was throttled in 197 of
// 296 CFS periods — which starved every read and write the agent platform
// sends through this service.
//
// The repository config is the right home for the same reason as
// ConfigurePackMemory: auto-maintenance is triggered from inside arbitrary git
// commands, so only a setting every invocation reads can stop it.
//
// With these set, nothing collects garbage unless GarbageCollect is called.
//
// This runs once at startup, before concurrent operations.
func (g *git) ConfigureMaintenance(ctx context.Context) error {
	for _, entry := range maintenanceConfig {
		if err := g.runCmd(ctx, g.repoPath, "config", entry.key, entry.value); err != nil {
			return errors.Wrapf(ctx, err, "set git %s %s", entry.key, entry.value)
		}
	}
	return nil
}

// GarbageCollect runs one `git gc` and records its duration. It runs
// `git gc --no-prune` while the repack loop is enabled (RepackInterval > 0) and
// plain `git gc` otherwise.
//
// It is serialized with Repack on the maintenance mutex: one waits for the
// other, honouring ctx. It deliberately does not take g.mu: a gc on a large
// repository takes many minutes, and holding the mutex would block every file
// operation for that long, so file reads and writes continue while it runs.
//
// The marker is stamped before the gc starts, so the schedule is anchored on
// the last attempt and not the last success. A gc that takes the process down
// with it — an OOMKill, or a restart that cuts it short — would otherwise be
// overdue at every start and run again immediately, which is the back-to-back
// gc this schedule exists to prevent.
func (g *git) GarbageCollect(ctx context.Context) error {
	if err := g.lockMaintenance(ctx); err != nil {
		return err
	}
	defer g.maintenanceMu.Unlock()
	if err := g.stampGarbageCollect(ctx); err != nil {
		return errors.Wrap(ctx, err, "record gc start time")
	}
	args := g.gcArgs()
	slog.InfoContext(ctx, "git-rest: git gc starting", "args", strings.Join(args, " "))
	start := g.currentDateTimeGetter.Now()
	err := g.runCmd(ctx, g.repoPath, args...)
	g.metrics.ObserveGitOperation("gc", time.Since(time.Time(start)).Seconds())
	if err != nil {
		g.metrics.IncGitOperationError("gc")
		return errors.Wrap(ctx, err, "git gc")
	}
	return nil
}

// gcArgs returns the arguments for the gc command: `git gc --no-prune` while
// the repack loop is enabled (RepackInterval > 0), plain `git gc` otherwise.
func (g *git) gcArgs() []string {
	if g.repackInterval > 0 {
		return []string{"gc", "--no-prune"}
	}
	return []string{"gc"}
}

// gcMarkerName is the file inside .git whose modification time records when
// GarbageCollect was last started. It lives in .git so it is never committed
// and shares the repository's volume, which is what makes it survive a restart.
const gcMarkerName = "git-rest-gc-last-run"

func (g *git) gcMarkerPath() string {
	return filepath.Join(g.repoPath, ".git", gcMarkerName)
}

// stampGarbageCollect sets the marker's modification time to now, creating it
// when absent.
func (g *git) stampGarbageCollect(ctx context.Context) error {
	path := g.gcMarkerPath()
	// #nosec G304 -- path is the repository's own .git directory plus a constant name
	file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return errors.Wrapf(ctx, err, "open gc marker %s", path)
	}
	if err := file.Close(); err != nil {
		return errors.Wrapf(ctx, err, "close gc marker %s", path)
	}
	now := time.Time(g.currentDateTimeGetter.Now())
	if err := os.Chtimes(path, now, now); err != nil {
		return errors.Wrapf(ctx, err, "set gc marker time %s", path)
	}
	return nil
}

// LastGarbageCollect returns the marker's modification time. When the marker
// does not exist it is created with the current time and that time is returned.
func (g *git) LastGarbageCollect(ctx context.Context) (time.Time, error) {
	path := g.gcMarkerPath()
	info, err := os.Stat(path)
	if err == nil {
		return info.ModTime(), nil
	}
	if !os.IsNotExist(err) {
		return time.Time{}, errors.Wrapf(ctx, err, "stat gc marker %s", path)
	}
	if err := g.stampGarbageCollect(ctx); err != nil {
		return time.Time{}, errors.Wrap(ctx, err, "stamp gc marker")
	}
	return time.Time(g.currentDateTimeGetter.Now()), nil
}

// pruneExpire is the default age cutoff for unreachable loose objects removed
// by the git prune step after each repack.
const pruneExpire = libtime.Duration(15 * time.Minute)

// pruneExpireOrDefault returns the configured prune expiry, or the default
// when the field is unset (zero or negative).
func (g *git) pruneExpireOrDefault() libtime.Duration {
	if g.pruneExpire <= 0 {
		return pruneExpire
	}
	return g.pruneExpire
}

// pruneExpireArg renders the prune expiry as the git argument
// `--expire=<seconds>.seconds.ago`. git's --expire takes an approxidate, not a
// Go duration: `15m` is misparsed as ~13 days ago and `30m` as now, so the
// duration is converted to whole seconds. A positive sub-second expiry would
// floor to `--expire=0.seconds.ago` (prune everything, including in-flight lock
// commits), so the rendered seconds are clamped to at least one.
func pruneExpireArg(expire libtime.Duration) string {
	seconds := int64(expire.Duration() / time.Second)
	if seconds < 1 {
		seconds = 1
	}
	return fmt.Sprintf("--expire=%d.seconds.ago", seconds)
}

// Repack runs one `git repack -d` and then one `git prune` for unreachable
// loose objects older than the configured prune expiry.
//
// It is serialized with GarbageCollect on the maintenance mutex: one waits for
// the other, honouring ctx, and Repack holds the lock across both git repack -d
// and git prune. It deliberately does not take g.mu: file reads and writes
// continue while it runs. Without -a/-A it packs only the loose objects into a
// new pack and removes the loose copies of the packed objects, leaving existing
// packs untouched.
//
// The marker is stamped before the repack starts, so the schedule is anchored
// on the last attempt and not the last success.
func (g *git) Repack(ctx context.Context) error {
	if err := g.lockMaintenance(ctx); err != nil {
		return err
	}
	defer g.maintenanceMu.Unlock()
	if err := g.stampRepack(ctx); err != nil {
		return errors.Wrap(ctx, err, "record repack start time")
	}
	start := g.currentDateTimeGetter.Now()
	err := g.runCmd(ctx, g.repoPath, "repack", "-d")
	g.metrics.ObserveGitOperation("repack", time.Since(time.Time(start)).Seconds())
	if err != nil {
		g.metrics.IncGitOperationError("repack")
		return errors.Wrap(ctx, err, "git repack -d")
	}
	g.prune(ctx)
	return nil
}

// prune removes unreachable loose objects older than the configured prune
// expiry. It does not take g.mu. A failure is logged and recorded in the prune
// error counter but never returned: the repack itself succeeded and the loop
// must keep running; unreachable objects stay loose until the next tick.
func (g *git) prune(ctx context.Context) {
	arg := pruneExpireArg(g.pruneExpireOrDefault())
	slog.InfoContext(ctx, "git-rest: scheduled repack prune started", "expire", arg)
	start := g.currentDateTimeGetter.Now()
	err := g.runCmd(ctx, g.repoPath, "prune", arg)
	g.metrics.ObserveGitOperation("prune", time.Since(time.Time(start)).Seconds())
	if err != nil {
		g.metrics.IncGitOperationError("prune")
		slog.WarnContext(ctx, "git-rest: scheduled repack prune failed", "error", err)
		return
	}
	slog.InfoContext(ctx, "git-rest: scheduled repack prune finished")
}

// repackMarkerName is the file inside .git whose modification time records
// when Repack was last started. It lives in .git so it is never committed
// and shares the repository's volume, which is what makes it survive a restart.
const repackMarkerName = "git-rest-repack-last-run"

func (g *git) repackMarkerPath() string {
	return filepath.Join(g.repoPath, ".git", repackMarkerName)
}

// stampRepack sets the marker's modification time to now, creating it when
// absent.
func (g *git) stampRepack(ctx context.Context) error {
	path := g.repackMarkerPath()
	// #nosec G304 -- path is the repository's own .git directory plus a constant name
	file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return errors.Wrapf(ctx, err, "open repack marker %s", path)
	}
	if err := file.Close(); err != nil {
		return errors.Wrapf(ctx, err, "close repack marker %s", path)
	}
	now := time.Time(g.currentDateTimeGetter.Now())
	if err := os.Chtimes(path, now, now); err != nil {
		return errors.Wrapf(ctx, err, "set repack marker time %s", path)
	}
	return nil
}

// LastRepack returns the marker's modification time. When the marker does not
// exist it is created with the current time and that time is returned.
func (g *git) LastRepack(ctx context.Context) (time.Time, error) {
	path := g.repackMarkerPath()
	info, err := os.Stat(path)
	if err == nil {
		return info.ModTime(), nil
	}
	if !os.IsNotExist(err) {
		return time.Time{}, errors.Wrapf(ctx, err, "stat repack marker %s", path)
	}
	if err := g.stampRepack(ctx); err != nil {
		return time.Time{}, errors.Wrap(ctx, err, "stamp repack marker")
	}
	return time.Time(g.currentDateTimeGetter.Now()), nil
}

// hasRemote reports whether the repository has at least one configured remote.
// It runs git remote and returns true when the output is non-empty.
// On error (e.g. invalid repo), returns true so the caller proceeds and fails naturally.
func (g *git) hasRemote(ctx context.Context) bool {
	out, err := g.runCmdOutput(ctx, g.repoPath, "remote")
	if err != nil {
		return true
	}
	return strings.TrimSpace(string(out)) != ""
}

// Status returns the current working-tree and push-pending state.
func (g *git) Status(ctx context.Context) (Status, error) {
	if err := g.lockWithContext(ctx); err != nil {
		return Status{}, errors.Wrap(ctx, err, "status lock")
	}
	defer g.mu.Unlock()

	var s Status

	out, err := g.runCmdOutput(ctx, g.repoPath, "status", "--porcelain")
	if err != nil {
		return s, errors.Wrap(ctx, err, "git status --porcelain")
	}
	s.Clean = strings.TrimSpace(string(out)) == ""

	// Check for commits not yet pushed; if no upstream is configured, treat as no push pending.
	out, err = g.runCmdOutput(ctx, g.repoPath, "log", "@{u}..HEAD", "--oneline")
	if err != nil {
		s.NoPushPending = true
	} else {
		s.NoPushPending = strings.TrimSpace(string(out)) == ""
	}

	return s, nil
}
