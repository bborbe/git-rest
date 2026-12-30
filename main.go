// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

import (
	"context"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/bborbe/errors"
	libhttp "github.com/bborbe/http"
	liblog "github.com/bborbe/log"
	"github.com/bborbe/run"
	libsentry "github.com/bborbe/sentry"
	"github.com/bborbe/service"
	libtime "github.com/bborbe/time"
	gorillamux "github.com/gorilla/mux"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/bborbe/git-rest/pkg/factory"
	"github.com/bborbe/git-rest/pkg/flusher"
	"github.com/bborbe/git-rest/pkg/gc"
	"github.com/bborbe/git-rest/pkg/git"
	"github.com/bborbe/git-rest/pkg/memprof"
	"github.com/bborbe/git-rest/pkg/metrics"
	"github.com/bborbe/git-rest/pkg/puller"
)

func main() {
	app := &application{}
	os.Exit(service.Main(context.Background(), app, &app.SentryDSN, &app.SentryProxy))
}

type application struct {
	SentryDSN             string            `required:"false" arg:"sentry-dsn"               env:"SENTRY_DSN"               usage:"Sentry DSN"                                                                                                                                                                                            display:"length"`
	SentryProxy           string            `required:"false" arg:"sentry-proxy"             env:"SENTRY_PROXY"             usage:"Sentry Proxy"`
	Listen                string            `required:"true"  arg:"listen"                   env:"LISTEN"                   usage:"HTTP listen address"                                                                                                                                                                                                    default:":9090"`
	Repo                  string            `required:"true"  arg:"repo"                     env:"REPO"                     usage:"path to git repository on disk"`
	PullInterval          libtime.Duration  `required:"false" arg:"pull-interval"            env:"PULL_INTERVAL"            usage:"git pull interval"                                                                                                                                                                                                      default:"30s"`
	PullTimeout           libtime.Duration  `required:"false" arg:"pull-timeout"             env:"PULL_TIMEOUT"             usage:"per-pull timeout; subprocess is aborted if it exceeds this duration (0 = no timeout)"                                                                                                                                   default:"60s"`
	FlushTimeout          libtime.Duration  `required:"false" arg:"flush-timeout"            env:"FLUSH_TIMEOUT"            usage:"budget for the pre-pull flush, independent of the pull timeout; the retry fetch after a rejected push can take minutes (0 = default 10m)"                                                                               default:"10m"`
	GCInterval            libtime.Duration  `required:"false" arg:"gc-interval"              env:"GC_INTERVAL"              usage:"how often git-rest runs git gc; git's own auto-maintenance is disabled, so this is the only gc. 0 disables it."                                                                                                         default:"24h"`
	RepackInterval        libtime.Duration  `required:"false" arg:"repack-interval"          env:"REPACK_INTERVAL"          usage:"how often git-rest runs git repack -d to pack loose objects; 0 disables it."                                                                                                                                            default:"0"`
	PruneExpire           libtime.Duration  `required:"false" arg:"prune-expire"             env:"PRUNE_EXPIRE"             usage:"how old unreachable loose objects must be before the scheduled repack prunes them; must be greater than 0 when --repack-interval is enabled."                                                                           default:"15m"`
	BuildGitVersion       string            `required:"false" arg:"build-git-version"        env:"BUILD_GIT_VERSION"        usage:"Build Git version"                                                                                                                                                                                                      default:"dev"`
	BuildGitCommit        string            `required:"false" arg:"build-git-commit"         env:"BUILD_GIT_COMMIT"         usage:"Build Git commit hash"                                                                                                                                                                                                  default:"none"`
	BuildDate             *libtime.DateTime `required:"false" arg:"build-date"               env:"BUILD_DATE"               usage:"Build timestamp (RFC3339)"`
	GitSSHKey             git.SSHKeyPath    `required:"false" arg:"git-ssh-key"              env:"GIT_SSH_KEY"              usage:"Path to SSH private key for git operations"`
	GitSSHCommand         string            `required:"false" arg:"git-ssh-command"          env:"GIT_SSH_COMMAND"          usage:"Full SSH command for git network ops (overrides default derived from --git-ssh-key). Empty = derive from --git-ssh-key."`
	GitRemoteURL          git.RemoteURL     `required:"false" arg:"git-remote-url"           env:"GIT_REMOTE_URL"           usage:"Git remote URL to clone from on startup"`
	GitUserName           string            `required:"false" arg:"git-user-name"            env:"GIT_USER_NAME"            usage:"Git author name for commits"`
	GitUserEmail          string            `required:"false" arg:"git-user-email"           env:"GIT_USER_EMAIL"           usage:"Git author email for commits"`
	GatewaySecret         string            `required:"false" arg:"gateway-secret"           env:"GATEWAY_SECRET"           usage:"Shared secret required in X-Gateway-Secret header for /api/v1/* requests. Empty = no auth (backward compatible)."                                                                                      display:"length"`
	VaultWrite            bool              `required:"false" arg:"vault-write"              env:"VAULT_WRITE_MODE"         usage:"When true, use YAMLMergeResolver for merge conflicts (deep-merges YAML frontmatter). Default false uses MarkerResolver (preserves <<<<<<< markers)."                                                                    default:"false"`
	VaultAPIURL           string            `required:"false" arg:"vault-api-url"            env:"VAULT_API_URL"            usage:"Base URL of the vault-api that owns the merge rules. Set on vault-write pods to resolve conflicts through POST /api/v1/merge and fall back to YAMLMergeResolver. Empty keeps YAMLMergeResolver alone."`
	VaultAPISecret        string            `required:"false" arg:"vault-api-secret"         env:"VAULT_API_SECRET"         usage:"Value sent as X-Gateway-Secret on merge requests to vault-api. vault-api refuses to merge without its own GATEWAY_SECRET set, so this must match it."                                                  display:"length"`
	MemReportInterval     libtime.Duration  `required:"false" arg:"mem-report-interval"      env:"MEM_REPORT_INTERVAL"      usage:"how often to sample process memory; 0 disables the reporter"                                                                                                                                                            default:"30s"`
	MemReportThreshold    int               `required:"false" arg:"mem-report-threshold-mib" env:"MEM_REPORT_THRESHOLD_MIB" usage:"log an allocation breakdown once the Go heap reaches this many MiB; the cgroup limit is measured separately as a percentage of memory.max"                                                                              default:"256"`
	MemReportTopN         int               `required:"false" arg:"mem-report-top-n"         env:"MEM_REPORT_TOP_N"         usage:"how many largest allocation sites to log per report"                                                                                                                                                                    default:"10"`
	WriteCoalesce         bool              `required:"false" arg:"write-coalesce"           env:"WRITE_COALESCE"           usage:"Coalesce file writes into one commit and one push per window. false restores synchronous write-commit-push."                                                                                                            default:"true"`
	WriteCoalesceDelay    libtime.Duration  `required:"false" arg:"write-coalesce-delay"     env:"WRITE_COALESCE_DELAY"     usage:"Flush after the pending set has been quiet for this long."                                                                                                                                                              default:"30s"`
	WriteCoalesceMaxDelay libtime.Duration  `required:"false" arg:"write-coalesce-max-delay" env:"WRITE_COALESCE_MAX_DELAY" usage:"Flush when the oldest pending write is this old, even under continuous writes."                                                                                                                                         default:"120s"`
	LockEnabled           bool              `required:"false" arg:"lock-enabled"             env:"LOCK_ENABLED"             usage:"Enable the task-file lock endpoints and lock code path. Default false."                                                                                                                                                 default:"false"`
	LockFetchTimeout      libtime.Duration  `required:"false" arg:"lock-fetch-timeout"       env:"LOCK_FETCH_TIMEOUT"       usage:"Timeout for the lock path's git fetch of the served branch."                                                                                                                                                            default:"5s"`
	Cluster               string            `required:"false" arg:"cluster"                  env:"CLUSTER"                  usage:"Cluster label for the push and lock-attempt metrics."                                                                                                                                                                   default:"unknown"`
}

// validate rejects a configuration that cannot work. A prune expiry below one
// second would floor to `--expire=0.seconds.ago` (prune everything, including
// in-flight lock commits), so it is a startup error when the repack loop is
// enabled rather than a silent skip. When the repack loop is disabled the value
// is irrelevant.
func (a *application) validate(ctx context.Context) error {
	if a.RepackInterval > 0 && a.PruneExpire < libtime.Duration(time.Second) {
		return errors.Errorf(
			ctx,
			"prune-expire must be at least 1s when repack-interval is enabled, got %s",
			a.PruneExpire.String(),
		)
	}
	return nil
}

func (a *application) Run(ctx context.Context, sentryClient libsentry.Client) error {
	if err := a.validate(ctx); err != nil {
		return err
	}
	metrics.NewBuildInfoMetrics(a.BuildGitVersion, a.BuildGitCommit).SetBuildInfo(a.BuildDate)

	if err := a.bootstrap(ctx); err != nil {
		return errors.Wrap(ctx, err, "bootstrap failed")
	}

	if a.GatewaySecret == "" {
		slog.WarnContext(ctx, "gateway-secret not set", "reason", "git-rest API is unauthenticated")
	}

	gitClient, err := a.createGitClient(ctx)
	if err != nil {
		return errors.Wrap(ctx, err, "create git client failed")
	}

	// Both are unconditional. configureUserIfSet writes the pack limits only when
	// a git user is configured, but the scheduled gc runs in every deployment and
	// its repack must be memory-bounded in every one of them.
	if err := gitClient.ConfigurePackMemory(ctx); err != nil {
		return errors.Wrap(ctx, err, "configure git pack memory limits")
	}
	if err := gitClient.ConfigureMaintenance(ctx); err != nil {
		return errors.Wrap(ctx, err, "disable git auto-maintenance")
	}

	if err := gitClient.RecoverPendingWrites(ctx); err != nil {
		slog.WarnContext(ctx, "boot recovery of pending writes failed", "error", err)
	}

	syncOnStartup(ctx, gitClient)

	return service.Run(ctx,
		a.createGitRefresher(gitClient),
		a.createWriteFlusher(gitClient),
		a.createShutdownFlusher(gitClient),
		a.createHTTPServer(gitClient, metrics.NewMetrics(), a.Repo),
		a.createMemoryReporter(),
		a.createGarbageCollector(gitClient),
		a.createRepacker(gitClient),
	)
}

func (a *application) bootstrap(ctx context.Context) error {
	sshCommand := resolveGitSSHCommand(a.GitSSHCommand, string(a.GitSSHKey))

	if err := cleanupStaleLocks(ctx, a.Repo); err != nil {
		return errors.Wrap(ctx, err, "cleanup stale locks")
	}
	if err := a.initIfNeeded(ctx); err != nil {
		return errors.Wrap(ctx, err, "init if needed")
	}
	if err := a.cloneIfNeeded(ctx); err != nil {
		return errors.Wrap(ctx, err, "clone if needed")
	}
	if err := a.configureUserIfSet(ctx); err != nil {
		return errors.Wrap(ctx, err, "configure user if set")
	}
	if err := recoverUntracked(ctx, a.Repo, sshCommand); err != nil {
		return errors.Wrap(ctx, err, "recover untracked")
	}
	return nil
}

// cleanupStaleLocks removes any *.lock files under repoDir/.git at startup.
// Single-replica StatefulSet means any lock present at boot is stale —
// the binary just started and holds no other handles. Best-effort:
// individual errors are logged but never abort startup.
// No-op when .git/ does not exist (pre-init / pre-clone).
func cleanupStaleLocks(ctx context.Context, repoDir string) error {
	gitDir := filepath.Join(repoDir, ".git")
	if _, err := os.Stat(gitDir); os.IsNotExist(err) {
		return nil
	} else if err != nil {
		return errors.Wrapf(ctx, err, "stat %s", gitDir)
	}
	return filepath.WalkDir(gitDir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			slog.WarnContext(ctx, "walk error during lock cleanup", "path", path, "error", walkErr)
			return nil
		}
		if d.IsDir() {
			return nil
		}
		if !strings.HasSuffix(path, ".lock") {
			return nil
		}
		rmErr := os.Remove(path) // #nosec G122 -- boot-time only, single-replica StatefulSet
		if rmErr != nil && !os.IsNotExist(rmErr) {
			slog.WarnContext(ctx, "failed to remove stale lock", "path", path, "error", rmErr)
			return nil
		}
		slog.InfoContext(ctx, "removed stale lock", "path", path)
		return nil
	})
}

// recoverUntracked detects untracked files in the working tree and commits
// them with a recovery message. Called from bootstrap() after init/clone/
// configure. git-rest is the sole writer (single-replica StatefulSet), so
// any untracked file at startup is an orphan partial write whose `git add`
// never ran (e.g. process killed between os.WriteFile and the commit step).
//
// Push is NOT performed here — the periodic puller and the next API call's
// push already handle remote sync; doing it here would duplicate retry logic.
//
// Best-effort: errors are logged and do NOT abort startup. A failure here
// just means the untracked files stay uncommitted; readiness is unaffected
// because it tracks whether the served repository path is readable.
//
// No-op when:
//   - .git/ does not exist (pre-init / pre-clone)
//   - the working tree is clean (no untracked files)
func recoverUntracked(ctx context.Context, repoDir, sshCommand string) error {
	gitDir := filepath.Join(repoDir, ".git")
	if _, err := os.Stat(gitDir); os.IsNotExist(err) {
		return nil
	} else if err != nil {
		return errors.Wrapf(ctx, err, "stat %s", gitDir)
	}

	out, err := runGitCmd(ctx, repoDir, sshCommand, "status", "--short")
	if err != nil {
		slog.WarnContext(ctx, "git status failed during untracked recovery", "error", err)
		return nil
	}
	if !hasUntracked(out) {
		return nil
	}

	slog.InfoContext(ctx, "recovering untracked files from prior crash")
	if _, err := runGitCmd(ctx, repoDir, sshCommand, "add", "-A"); err != nil {
		slog.WarnContext(ctx, "git add -A failed during recovery", "error", err)
		return nil
	}
	if _, err := runGitCmd(ctx, repoDir, sshCommand, "commit", "-m", "git-rest: recover untracked from prior crash"); err != nil {
		slog.WarnContext(ctx, "git commit failed during recovery", "error", err)
		return nil
	}
	slog.InfoContext(ctx, "recovered untracked files into a commit")
	return nil
}

// hasUntracked reports whether `git status --short` output contains any
// untracked-file lines (prefix `??`).
func hasUntracked(statusOutput string) bool {
	for _, line := range strings.Split(statusOutput, "\n") {
		if strings.HasPrefix(line, "??") {
			return true
		}
	}
	return false
}

// syncOnStartupTimeout is the hard ceiling for the boot-time sync.
const syncOnStartupTimeout = 60 * time.Second

// flushTickInterval is how often the flusher asks the git client whether the
// pending set is due. The due decision itself uses the configured delays.
const flushTickInterval = time.Second

// shutdownFlushDeadline bounds the SIGTERM flush. When it expires the process
// exits anyway; the staged paths stay on disk for boot recovery.
const shutdownFlushDeadline = 10 * time.Second

// syncOnStartup runs one best-effort sync against the upstream tracking ref
// before the HTTP server starts serving. It delegates to Pull so the startup
// path uses the same four-state machine — and therefore the same
// dirty-working-tree rescue — as every later cycle.
//
// A failure is warn-logged and never aborts startup: the puller retries on its
// next interval. It must run after createGitClient, because the client is what
// exposes Pull.
func syncOnStartup(ctx context.Context, g git.Git) {
	ctx, cancel := context.WithTimeout(ctx, syncOnStartupTimeout)
	defer cancel()

	if err := g.Pull(ctx); err != nil {
		slog.WarnContext(ctx, "startup git pull failed (puller will retry)", "error", err)
		return
	}
	slog.InfoContext(ctx, "startup git pull succeeded")
}

// resolveGitSSHCommand returns the SSH command git should use for network
// operations. Precedence:
//
//  1. Explicit override (gitSSHCommand non-empty)        — used as-is
//  2. Derived from sshKeyPath (sshKeyPath non-empty)     — `ssh -i <key>
//     -o UserKnownHostsFile=/dev/null
//     -o StrictHostKeyChecking=no`
//  3. Both empty (local-only deployment)                 — empty string;
//     callers MUST NOT
//     set GIT_SSH_COMMAND
//     when this is empty
//
// The derived form matches the format used by pkg/git/git.go's runCmd so the
// boot-time path and the periodic puller authenticate identically.
func resolveGitSSHCommand(gitSSHCommand, sshKeyPath string) string {
	if gitSSHCommand != "" {
		return gitSSHCommand
	}
	if sshKeyPath != "" {
		return "ssh -i " + sshKeyPath + " -o UserKnownHostsFile=/dev/null -o StrictHostKeyChecking=no"
	}
	return ""
}

// selectResolver returns the ConflictResolver this pod should use.
// Vault-write pods get the YAMLMergeResolver (deep-merges YAML frontmatter on
// conflict); all other pods keep the MarkerResolver (commits with <<<<<<< /
// ======= / >>>>>>> markers intact). One resolver per process — never per-request.
//
// A vault-write pod configured with a vault-api URL gets the vault-api resolver
// instead, with the YAML resolver kept as its per-path fallback: vault-api owns
// the per-key merge rules and this process is the only one that sees the three
// sides, so the split is by capability, not by preference. With no URL set the
// behaviour is exactly what it was before the flag existed.
func (a *application) selectResolver(m metrics.Metrics) git.ConflictResolver {
	if a.VaultWrite {
		yamlResolver := git.NewYAMLMergeResolver(
			a.Repo,
			m,
			git.WithRemoteLockFields(a.LockEnabled),
		)
		if a.VaultAPIURL == "" {
			return yamlResolver
		}
		return git.NewVaultAPIMergeResolver(
			a.Repo,
			git.NewHTTPVaultAPIMergeClient(a.VaultAPIURL, a.VaultAPISecret),
			yamlResolver,
			m,
			git.WithRemoteLockFields(a.LockEnabled),
		)
	}
	return git.NewMarkerResolver(a.Repo)
}

// runGitCmd runs `git -C repoDir <args>` and returns combined output.
// It exists so recoverUntracked stays self-contained in main.go, matching
// the no-pkg/git-dependency pattern used by cleanupStaleLocks.
// When sshCommand is non-empty, GIT_SSH_COMMAND is set on the child process.
func runGitCmd(ctx context.Context, repoDir, sshCommand string, args ...string) (string, error) {
	full := append([]string{"-C", repoDir}, args...)
	cmd := exec.CommandContext(
		ctx,
		"git",
		full...) // #nosec G204 -- args caller-controlled, internal use
	if sshCommand != "" {
		cmd.Env = append(os.Environ(), "GIT_SSH_COMMAND="+sshCommand)
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		return string(out), errors.Wrapf(ctx, err, "git %v: %s", args, string(out))
	}
	return string(out), nil
}

func (a *application) initIfNeeded(ctx context.Context) error {
	// Only run when no remote URL is configured.
	if a.GitRemoteURL != "" {
		return nil
	}
	gitDir := filepath.Join(a.Repo, ".git")
	if _, err := os.Stat(gitDir); err == nil {
		// .git already exists — repo is ready, nothing to do.
		return nil
	}
	// Reject --repo pointing at an existing file (not a directory).
	if info, err := os.Stat(a.Repo); err == nil && !info.IsDir() {
		return errors.Errorf(ctx, "repo path %s exists but is not a directory", a.Repo)
	}
	// Create the directory tree.
	if err := os.MkdirAll(a.Repo, 0o750); err != nil { //nolint:gosec
		return errors.Wrapf(ctx, err, "create repo directory %s", a.Repo)
	}
	m := metrics.NewMetrics()
	tmpGit := factory.CreateGitClient(
		a.Repo,
		m,
		libtime.NewCurrentDateTime(),
		a.GitSSHKey,
		a.selectResolver(m),
	)
	if err := tmpGit.Init(ctx); err != nil {
		return errors.Wrapf(ctx, err, "git init %s", a.Repo)
	}
	return nil
}

// cloneIfNeeded ensures a repository exists at a.Repo before the puller runs.
//
// A directory whose .git exists but cannot resolve HEAD is not a usable
// repository: git reports "No commits yet", every pull fails at @{u}, and the
// state lives on the volume, so no restart changes anything. Such a directory
// is treated as absent and re-cloned from a.GitRemoteURL.
func (a *application) cloneIfNeeded(ctx context.Context) error {
	if a.GitRemoteURL == "" {
		return nil
	}
	gitDir := filepath.Join(a.Repo, ".git")
	if _, err := os.Stat(gitDir); err == nil {
		if headResolvable(ctx, a.Repo) {
			return nil
		}
		return a.recloneHeadless(ctx)
	}
	// A non-empty directory without .git is the residue of a swap interrupted
	// after .git was removed. git clone refuses a non-empty destination, so it
	// takes the same scratch-clone-then-swap path as the HEAD-less case.
	if repoHasEntries(a.Repo) {
		return a.recloneHeadless(ctx)
	}
	if err := os.MkdirAll(a.Repo, 0o750); err != nil { //nolint:gosec
		return errors.Wrapf(ctx, err, "create repo directory %s", a.Repo)
	}
	m := metrics.NewMetrics()
	tmpGit := factory.CreateGitClient(
		a.Repo,
		m,
		libtime.NewCurrentDateTime(),
		a.GitSSHKey,
		a.selectResolver(m),
	)
	if err := tmpGit.Clone(ctx, a.GitRemoteURL); err != nil {
		return errors.Wrapf(ctx, err, "clone %s", a.GitRemoteURL)
	}
	return nil
}

// repoHasEntries reports whether repoDir exists and holds at least one entry.
func repoHasEntries(repoDir string) bool {
	entries, err := os.ReadDir(repoDir)
	if err != nil {
		return false
	}
	return len(entries) > 0
}

// headResolvable reports whether repoDir holds a repository whose HEAD points
// at a commit. An unborn HEAD — a freshly `git init`ed directory, or the
// residue of a clone that died before any ref arrived — reports false.
func headResolvable(ctx context.Context, repoDir string) bool {
	_, err := runGitCmd(ctx, repoDir, "", "rev-parse", "--verify", "--quiet", "HEAD")
	return err == nil
}

// recloneHeadless replaces a repository directory whose .git cannot resolve
// HEAD with a fresh clone of a.GitRemoteURL.
//
// The clone is built inside a scratch directory under a.Repo first, so a failed
// clone discards nothing: the remote being unreachable, or the disk filling up,
// leaves the existing residue exactly where it was. Only after the clone
// succeeds are the local-only paths logged and the residue removed.
func (a *application) recloneHeadless(ctx context.Context) error {
	localPaths := repoPathsExceptGit(a.Repo)

	tmpDir, err := os.MkdirTemp(a.Repo, ".git-rest-reclone-")
	if err != nil {
		return errors.Wrapf(ctx, err, "create re-clone directory in %s", a.Repo)
	}
	defer func() {
		if rmErr := os.RemoveAll(tmpDir); rmErr != nil {
			slog.WarnContext(
				ctx,
				"remove re-clone directory failed",
				"path",
				tmpDir,
				"error",
				rmErr,
			)
		}
	}()

	m := metrics.NewMetrics()
	tmpGit := factory.CreateGitClient(
		tmpDir,
		m,
		libtime.NewCurrentDateTime(),
		a.GitSSHKey,
		a.selectResolver(m),
	)
	if err := tmpGit.Clone(ctx, a.GitRemoteURL); err != nil {
		return errors.Wrapf(ctx, err, "clone %s", a.GitRemoteURL)
	}

	out, err := runGitCmd(ctx, tmpDir, "", "ls-tree", "-r", "--name-only", "HEAD")
	if err != nil {
		return errors.Wrapf(ctx, err, "list remote paths for %s", a.GitRemoteURL)
	}
	remotePaths := parsePathSet(out)

	discarded := 0
	for _, path := range localPaths {
		if _, ok := remotePaths[path]; ok {
			continue
		}
		discarded++
		slog.WarnContext(
			ctx,
			"git-rest: discarding local-only path before re-clone",
			"path", path,
			"remote", string(a.GitRemoteURL),
		)
	}

	if err := removeRepoEntries(ctx, a.Repo, filepath.Base(tmpDir)); err != nil {
		return err
	}
	if err := moveEntriesInto(ctx, tmpDir, a.Repo); err != nil {
		return err
	}

	slog.InfoContext(
		ctx,
		"git-rest: re-cloned repository with unresolvable HEAD",
		"remote", string(a.GitRemoteURL),
		"discarded_paths", discarded,
	)
	return nil
}

// repoPathsExceptGit returns the slash-separated relative paths of every
// non-directory entry under repoDir, excluding the top-level .git directory.
// Symlinks are reported as paths and never followed.
func repoPathsExceptGit(repoDir string) []string {
	var paths []string
	_ = filepath.WalkDir(repoDir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if path == repoDir {
			return nil
		}
		rel, relErr := filepath.Rel(repoDir, path)
		if relErr != nil {
			return nil
		}
		if d.IsDir() {
			if rel == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		paths = append(paths, filepath.ToSlash(rel))
		return nil
	})
	return paths
}

// parsePathSet turns newline-separated git path output into a set of
// slash-separated paths.
func parsePathSet(output string) map[string]struct{} {
	set := make(map[string]struct{})
	for _, line := range strings.Split(output, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		set[filepath.ToSlash(line)] = struct{}{}
	}
	return set
}

// removeRepoEntries deletes every entry in repoDir except keepName. Removal is
// confined to repoDir and never follows a symlink: os.RemoveAll unlinks a
// symlinked entry rather than traversing it.
func removeRepoEntries(ctx context.Context, repoDir, keepName string) error {
	entries, err := os.ReadDir(repoDir)
	if err != nil {
		return errors.Wrapf(ctx, err, "read %s", repoDir)
	}
	for _, entry := range entries {
		if entry.Name() == keepName {
			continue
		}
		target := filepath.Join(repoDir, entry.Name())
		if err := os.RemoveAll(target); err != nil {
			return errors.Wrapf(ctx, err, "remove %s", target)
		}
	}
	return nil
}

// moveEntriesInto moves every entry of srcDir into dstDir. The .git directory is
// moved last, so an interrupted swap leaves dstDir without a resolvable HEAD and
// the next start re-clones instead of serving a partial working tree.
func moveEntriesInto(ctx context.Context, srcDir, dstDir string) error {
	entries, err := os.ReadDir(srcDir)
	if err != nil {
		return errors.Wrapf(ctx, err, "read %s", srcDir)
	}
	move := func(entry os.DirEntry) error {
		from := filepath.Join(srcDir, entry.Name())
		to := filepath.Join(dstDir, entry.Name())
		if err := os.Rename(from, to); err != nil {
			return errors.Wrapf(ctx, err, "move %s to %s", from, to)
		}
		return nil
	}
	for _, entry := range entries {
		if entry.Name() == ".git" {
			continue
		}
		if err := move(entry); err != nil {
			return err
		}
	}
	for _, entry := range entries {
		if entry.Name() != ".git" {
			continue
		}
		if err := move(entry); err != nil {
			return err
		}
	}
	return nil
}

func (a *application) configureUserIfSet(ctx context.Context) error {
	if a.GitUserName == "" && a.GitUserEmail == "" {
		return nil
	}
	gitDir := filepath.Join(a.Repo, ".git")
	if _, err := os.Stat(gitDir); err != nil {
		return errors.Wrapf(ctx, err, "repo %s has no .git directory", a.Repo)
	}
	m := metrics.NewMetrics()
	gitClient := factory.CreateGitClient(
		a.Repo,
		m,
		libtime.NewCurrentDateTime(),
		a.GitSSHKey,
		a.selectResolver(m),
	)
	if err := gitClient.ConfigureUser(ctx, a.GitUserName, a.GitUserEmail); err != nil {
		return errors.Wrap(ctx, err, "configure git user")
	}
	if err := gitClient.ConfigurePackMemory(ctx); err != nil {
		return errors.Wrap(ctx, err, "configure git pack memory limits")
	}
	return nil
}

func (a *application) createGitClient(ctx context.Context) (git.Git, error) {
	if _, err := os.Stat(filepath.Join(a.Repo, ".git")); err != nil {
		return nil, errors.Wrapf(ctx, err, "repo %s has no .git directory", a.Repo)
	}

	if a.GitSSHKey != "" {
		if _, err := os.Stat(string(a.GitSSHKey)); err != nil {
			return nil, errors.Wrapf(ctx, err, "ssh key file %s", a.GitSSHKey)
		}
	}

	m := metrics.NewMetrics()
	gitClient := factory.CreateGitClient(
		a.Repo,
		m,
		libtime.NewCurrentDateTime(),
		a.GitSSHKey,
		a.selectResolver(m),
		git.WithCoalesce(a.coalesceConfig()),
		git.WithClaimMirrorPullInterval(a.PullInterval),
		git.WithFlushTimeout(a.FlushTimeout),
		git.WithLockEnabled(a.LockEnabled),
		git.WithLockFetchTimeout(a.LockFetchTimeout),
		git.WithCluster(a.Cluster),
		git.WithPruneExpire(a.PruneExpire),
		git.WithRepackInterval(a.RepackInterval),
	)
	if err := gitClient.ConfigureClaimMirror(ctx); err != nil {
		slog.WarnContext(
			ctx,
			"git-rest: claim mirror configuration failed; claim reads will use the live origin",
			"error",
			err,
		)
	}
	return gitClient, nil
}

// createMemoryReporter returns a run.Func that samples process memory and logs
// an allocation breakdown once it crosses the configured threshold.
//
// A non-positive interval or threshold disables the reporter. The disabled path
// blocks on ctx until shutdown rather than returning, because a run.Func that
// returns tears down the whole service group.
func (a *application) createMemoryReporter() run.Func {
	return func(ctx context.Context) error {
		interval := time.Duration(a.MemReportInterval)
		if interval <= 0 || a.MemReportThreshold <= 0 {
			slog.InfoContext(
				ctx,
				"memory reporter disabled",
				"reason", "interval or threshold not positive",
				"interval", interval.String(),
				"threshold_mib", a.MemReportThreshold,
			)
			<-ctx.Done()
			return ctx.Err()
		}
		// The guard above is what makes this conversion safe: without it a
		// negative threshold would wrap to a huge uint64 and the reporter would
		// never fire, silently.
		thresholdBytes := uint64(
			a.MemReportThreshold,
		) * 1024 * 1024 //nolint:gosec // guarded positive above
		slog.InfoContext(
			ctx,
			"memory reporter started",
			"interval", interval.String(),
			"threshold_mib", a.MemReportThreshold,
			"top_n", a.MemReportTopN,
		)
		return memprof.New(interval, thresholdBytes, a.MemReportTopN).Run(ctx)
	}
}

func (a *application) createGitRefresher(gitClient git.Git) run.Func {
	return func(ctx context.Context) error {
		return puller.New(gitClient, a.PullInterval, time.Duration(a.PullTimeout)).Run(ctx)
	}
}

// createGarbageCollector runs git gc on git-rest's own schedule. git's
// auto-maintenance is disabled at startup, so this is the only gc that runs.
func (a *application) createGarbageCollector(gitClient git.Git) run.Func {
	return func(ctx context.Context) error {
		return gc.New(gitClient, a.GCInterval, libtime.NewCurrentDateTime()).Run(ctx)
	}
}

// createRepacker runs git repack -d on git-rest's own schedule. It packs loose
// objects into a new pack without pruning, so the loose set stays bounded
// between the daily gc runs. A zero interval disables it.
func (a *application) createRepacker(gitClient git.Git) run.Func {
	return func(ctx context.Context) error {
		return gc.NewRepack(gitClient, a.RepackInterval, libtime.NewCurrentDateTime()).Run(ctx)
	}
}

func (a *application) coalesceConfig() git.CoalesceConfig {
	return git.CoalesceConfig{
		Enabled:  a.WriteCoalesce,
		Delay:    time.Duration(a.WriteCoalesceDelay),
		MaxDelay: time.Duration(a.WriteCoalesceMaxDelay),
	}
}

func (a *application) createWriteFlusher(gitClient git.Git) run.Func {
	return func(ctx context.Context) error {
		return flusher.New(gitClient, libtime.Duration(flushTickInterval)).Run(ctx)
	}
}

// createShutdownFlusher returns a run.Func that flushes pending writes when the
// service context is cancelled. The flush runs on a context detached from
// cancellation so the 10 s deadline, not the already-cancelled service
// context, bounds it.
func (a *application) createShutdownFlusher(gitClient git.Git) run.Func {
	return func(ctx context.Context) error {
		<-ctx.Done()
		flushCtx, cancel := context.WithTimeout(
			context.WithoutCancel(ctx),
			shutdownFlushDeadline,
		)
		defer cancel()
		if err := gitClient.FlushPending(flushCtx); err != nil {
			if flushCtx.Err() != nil {
				slog.InfoContext(
					ctx,
					"git-rest: flush deadline exceeded",
					"deadline", shutdownFlushDeadline.String(),
				)
				return nil
			}
			slog.WarnContext(ctx, "git-rest: shutdown flush failed", "error", err)
		}
		return nil
	}
}

// newRouter builds the HTTP handler tree: the authenticated /api/v1 subrouter
// (file routes and claim-ref routes) plus the always-unauthenticated probes.
func newRouter(
	ctx context.Context,
	gitClient git.Git,
	m metrics.Metrics,
	repoPath string,
	gatewaySecret string,
	lockEnabled bool,
) http.Handler {
	getH := factory.CreateFilesGetHandler(gitClient)
	postH := factory.CreateFilesPostHandler(gitClient)
	deleteH := factory.CreateFilesDeleteHandler(gitClient)
	listH := factory.CreateFilesListHandler(gitClient)
	healthzH := factory.CreateHealthzHandler()
	readinessH := factory.CreateReadinessHandler(repoPath)

	router := gorillamux.NewRouter().SkipClean(true)

	// API subrouter — optionally wrapped with gateway secret auth.
	// Probes are NOT registered here so they are never wrapped by auth.
	apiRouter := router.PathPrefix("/api/v1").Subrouter()
	if gatewaySecret != "" {
		apiRouter.Use(factory.CreateGatewaySecretMiddleware(gatewaySecret))
	}
	apiRouter.Handle("/files/{path:.*}", factory.CreateFilesDispatchHandler(getH, listH)).
		Methods(http.MethodGet)
	apiRouter.Handle("/files/{path:.*}", postH).Methods(http.MethodPost)
	apiRouter.Handle("/files/{path:.*}", deleteH).Methods(http.MethodDelete)
	apiRouter.Handle("/refs", factory.CreateRefsGetHandler(gitClient, m)).
		Methods(http.MethodGet)
	apiRouter.Handle("/refs/{key:.*}", factory.CreateRefsPutHandler(gitClient, m)).
		Methods(http.MethodPut)
	apiRouter.Handle("/refs/{key:.*}", factory.CreateRefsDeleteHandler(gitClient, m)).
		Methods(http.MethodDelete)
	if lockEnabled {
		apiRouter.Handle("/locks/{path:.*}", factory.CreateLocksTakeHandler(gitClient)).
			Methods(http.MethodPost)
		apiRouter.Handle("/locks/{path:.*}", factory.CreateLocksReadHandler(gitClient)).
			Methods(http.MethodGet)
		apiRouter.Handle("/locks/{path:.*}", factory.CreateLocksReleaseHandler(gitClient)).
			Methods(http.MethodDelete)
	}

	// Probe routes — always unauthenticated (kubelet + Prometheus have no secret).
	router.Handle("/healthz", healthzH)
	router.Handle("/readiness", readinessH)
	router.Handle("/metrics", promhttp.Handler())
	router.Handle("/gc", libhttp.NewGarbageCollectorHandler())
	router.Handle(
		"/setloglevel/{level}",
		liblog.NewSetLoglevelHandler(ctx, liblog.NewLogLevelSetter(2, 5*time.Minute)),
	)

	return router
}

func (a *application) createHTTPServer(
	gitClient git.Git,
	m metrics.Metrics,
	repoPath string,
) run.Func {
	return func(ctx context.Context) error {
		return libhttp.NewServer(
			a.Listen,
			factory.CreateMetricsMiddleware(
				m,
				newRouter(ctx, gitClient, m, repoPath, a.GatewaySecret, a.LockEnabled),
			),
			func(o *libhttp.ServerOptions) {
				o.ReadTimeout = 60 * time.Second
				o.WriteTimeout = 60 * time.Second
				o.IdleTimeout = 120 * time.Second
			},
		).Run(ctx)
	}
}
