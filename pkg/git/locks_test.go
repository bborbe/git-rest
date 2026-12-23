// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package git_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	libtime "github.com/bborbe/time"

	"github.com/bborbe/git-rest/mocks"
	"github.com/bborbe/git-rest/pkg/git"
)

const lockTestValidUntil = "2099-01-01T00:00:00Z"

func lockTestRequest(id string, keys ...string) git.LockRequest {
	if len(keys) == 0 {
		keys = []string{"task/test"}
	}
	return git.LockRequest{
		LockCluster:    "nuke",
		LockJob:        "job-1",
		LockID:         id,
		LockValidUntil: lockTestValidUntil,
		LockKeys:       keys,
	}
}

func newLockFixture(t *testing.T) (bare, clone string, client git.Git) {
	t.Helper()
	root := t.TempDir()
	bare = filepath.Join(root, "origin.git")
	mustGit(t, root, "init", "--bare", bare)
	seed := filepath.Join(root, "seed")
	mustGit(t, root, "init", seed)
	configureClaimIdentity(t, seed)
	mustGit(t, seed, "checkout", "-b", "main")
	if err := os.MkdirAll(filepath.Join(seed, "25 Tasks"), 0750); err != nil {
		t.Fatalf("mkdir tasks: %v", err)
	}
	taskContent := "---\ntitle: Task One\nphase: execution\n---\n# Task\n\nbody\n"
	if err := os.WriteFile(
		filepath.Join(seed, "25 Tasks", "task.md"),
		[]byte(taskContent),
		0600,
	); err != nil {
		t.Fatalf("write task: %v", err)
	}
	if err := os.WriteFile(
		filepath.Join(seed, "25 Tasks", "other.md"),
		[]byte("---\ntitle: Other\n---\nbody\n"),
		0600,
	); err != nil {
		t.Fatalf("write other task: %v", err)
	}
	mustGit(t, seed, "add", "-A")
	mustGit(t, seed, "commit", "-m", "init")
	mustGit(t, seed, "remote", "add", "origin", bare)
	mustGit(t, seed, "push", "origin", "main")
	mustGit(t, bare, "symbolic-ref", "HEAD", "refs/heads/main")

	clone = filepath.Join(root, "clone")
	mustGit(t, root, "clone", bare, clone)
	configureClaimIdentity(t, clone)
	client = git.New(
		clone,
		&noopMetrics{},
		libtime.NewCurrentDateTime(),
		"",
		git.NewMarkerResolver(clone),
		git.WithLockEnabled(true),
		git.WithCluster("test"),
	)
	return bare, clone, client
}

func installRejectAllPushHook(t *testing.T, bare, logPath string) {
	t.Helper()
	hooksDir := filepath.Join(bare, "hooks")
	if err := os.MkdirAll(hooksDir, 0o750); err != nil {
		t.Fatalf("mkdir hooks: %v", err)
	}
	hook := "#!/bin/sh\n" +
		"while read old new ref; do\n" +
		"  echo \"$new\" >> " + shellQuote(logPath) + "\n" +
		"done\n" +
		"exit 1\n"
	if err := os.WriteFile(filepath.Join(hooksDir, "pre-receive"), []byte(hook), 0o755); err != nil {
		t.Fatalf("write pre-receive: %v", err)
	}
	mustGit(t, bare, "config", "core.hooksPath", "hooks")
}

func installRejectLockPushHook(t *testing.T, bare, logPath string) {
	t.Helper()
	hooksDir := filepath.Join(bare, "hooks")
	if err := os.MkdirAll(hooksDir, 0o750); err != nil {
		t.Fatalf("mkdir hooks: %v", err)
	}
	hook := "#!/bin/sh\n" +
		"reject=0\n" +
		"while read old new ref; do\n" +
		"  msg=$(git cat-file -p \"$new\" 2>/dev/null | tail -n +6 | head -n 1)\n" +
		"  case \"$msg\" in\n" +
		"    'git-rest: lock '*|'git-rest: release '*) echo \"$new\" >> " +
		shellQuote(logPath) + "; reject=1;;\n" +
		"  esac\n" +
		"done\n" +
		"exit $reject\n"
	if err := os.WriteFile(filepath.Join(hooksDir, "pre-receive"), []byte(hook), 0o755); err != nil {
		t.Fatalf("write pre-receive: %v", err)
	}
	mustGit(t, bare, "config", "core.hooksPath", "hooks")
}

func TestLockTakeRejectedCommitAppearsInNoHistory(t *testing.T) {
	bare, clone, client := newLockFixture(t)
	logPath := filepath.Join(t.TempDir(), "rejected.log")
	installRejectAllPushHook(t, bare, logPath)
	preHead := strings.TrimSpace(mustGit(t, clone, "rev-parse", "main"))

	_, err := client.TakeLock(context.Background(), "25 Tasks/task.md", lockTestRequest("lock-1"))
	if !errors.Is(err, git.ErrLockConflict) {
		t.Fatalf("expected ErrLockConflict, got %v", err)
	}

	logged, readErr := os.ReadFile(logPath)
	if readErr != nil {
		t.Fatalf("read hook log: %v", readErr)
	}
	shas := strings.Fields(string(logged))
	if len(shas) == 0 {
		t.Fatalf("hook logged no rejected commit")
	}
	if got := strings.TrimSpace(mustGit(t, clone, "rev-parse", "main")); got != preHead {
		t.Fatalf("local branch moved: got %s want %s", got, preHead)
	}
	reflog := mustGit(t, clone, "reflog", "show", "main")
	refs := mustGit(t, clone, "for-each-ref")
	for _, sha := range shas {
		if strings.Contains(reflog, sha) {
			t.Fatalf("rejected commit %s appears in reflog", sha)
		}
		if strings.Contains(refs, sha) {
			t.Fatalf("rejected commit %s appears in a ref", sha)
		}
		cmd := exec.Command("git", "-C", bare, "cat-file", "-e", sha)
		if err := cmd.Run(); err == nil {
			t.Fatalf("rejected commit %s exists in bare remote", sha)
		}
	}
	fresh := filepath.Join(t.TempDir(), "fresh")
	mustGit(t, filepath.Dir(fresh), "clone", bare, fresh)
	content, err := os.ReadFile(filepath.Join(fresh, "25 Tasks", "task.md"))
	if err != nil {
		t.Fatalf("read fresh task: %v", err)
	}
	if strings.Contains(string(content), "lock_") {
		t.Fatalf("fresh clone carries lock fields:\n%s", content)
	}
}

// lockWorkFixture is a bare remote, a clone with one local unpushed commit and
// a coalescing lock-enabled client.
type lockWorkFixture struct {
	root   string
	bare   string
	work   string
	fake   *mocks.FakeMetrics
	client git.Git
}

func newLockWorkFixture(t *testing.T, localContent string) *lockWorkFixture {
	t.Helper()
	root := t.TempDir()
	bare := filepath.Join(root, "origin.git")
	mustGit(t, root, "init", "--bare", bare)
	seed := filepath.Join(root, "seed")
	mustGit(t, root, "init", seed)
	configureClaimIdentity(t, seed)
	mustGit(t, seed, "checkout", "-b", "main")
	if err := os.MkdirAll(filepath.Join(seed, "25 Tasks"), 0750); err != nil {
		t.Fatalf("mkdir tasks: %v", err)
	}
	if err := os.WriteFile(
		filepath.Join(seed, "25 Tasks", "task.md"),
		[]byte("---\ntitle: Task One\nphase: execution\n---\nbody\n"),
		0600,
	); err != nil {
		t.Fatalf("write task: %v", err)
	}
	if err := os.WriteFile(filepath.Join(seed, "local.md"), []byte("base\n"), 0600); err != nil {
		t.Fatalf("write local: %v", err)
	}
	mustGit(t, seed, "add", "-A")
	mustGit(t, seed, "commit", "-m", "init")
	mustGit(t, seed, "remote", "add", "origin", bare)
	mustGit(t, seed, "push", "origin", "main")
	mustGit(t, bare, "symbolic-ref", "HEAD", "refs/heads/main")

	work := filepath.Join(root, "work")
	mustGit(t, root, "clone", bare, work)
	configureClaimIdentity(t, work)
	if err := os.WriteFile(filepath.Join(work, "local.md"), []byte(localContent), 0600); err != nil {
		t.Fatalf("write local commit: %v", err)
	}
	mustGit(t, work, "add", "local.md")
	mustGit(t, work, "commit", "-m", "local ordinary change")

	fake := &mocks.FakeMetrics{}
	client := git.New(
		work,
		fake,
		libtime.NewCurrentDateTime(),
		"",
		git.NewMarkerResolver(work),
		git.WithCoalesce(git.CoalesceConfig{
			Enabled:  true,
			Delay:    10 * time.Minute,
			MaxDelay: 10 * time.Minute,
		}),
		git.WithLockEnabled(true),
	)
	return &lockWorkFixture{root: root, bare: bare, work: work, fake: fake, client: client}
}

func assertFreshOrdinaryFiles(t *testing.T, root, bare string, want map[string]string) {
	t.Helper()
	fresh := filepath.Join(root, "fresh")
	mustGit(t, root, "clone", bare, fresh)
	for path, content := range want {
		data, err := os.ReadFile(filepath.Join(fresh, path))
		if err != nil {
			t.Fatalf("read fresh %s: %v", path, err)
		}
		if string(data) != content {
			t.Fatalf("fresh %s = %q, want %q", path, data, content)
		}
	}
	task, err := os.ReadFile(filepath.Join(fresh, "25 Tasks", "task.md"))
	if err != nil {
		t.Fatalf("read fresh task: %v", err)
	}
	if strings.Contains(string(task), "lock_") {
		t.Fatalf("fresh task still has lock fields:\n%s", task)
	}
}

func TestLockLocalUnpushedWorkSurvivesLock(t *testing.T) {
	f := newLockWorkFixture(t, "local commit\n")
	ctx := context.Background()
	if err := f.client.WriteFile(ctx, "queued.md", []byte("queued write\n")); err != nil {
		t.Fatalf("queued write: %v", err)
	}
	if got := lastPendingCount(t, f.fake); got != 1 {
		t.Fatalf("expected pending 1 after queue, got %d", got)
	}
	if _, err := f.client.TakeLock(ctx, "25 Tasks/task.md", lockTestRequest("lock-1")); err != nil {
		t.Fatalf("TakeLock: %v", err)
	}
	if got := lastPendingCount(t, f.fake); got != 1 {
		t.Fatalf("pending changed after take: %d", got)
	}
	if _, err := f.client.ReleaseLock(ctx, "25 Tasks/task.md", "lock-1"); err != nil {
		t.Fatalf("ReleaseLock: %v", err)
	}
	if got := lastPendingCount(t, f.fake); got != 1 {
		t.Fatalf("pending changed after release: %d", got)
	}
	if err := f.client.FlushPending(ctx); err != nil {
		t.Fatalf("FlushPending: %v", err)
	}
	if err := f.client.Pull(ctx); err != nil {
		t.Fatalf("Pull: %v", err)
	}
	assertFreshOrdinaryFiles(t, f.root, f.bare, map[string]string{
		"local.md":  "local commit\n",
		"queued.md": "queued write\n",
	})
}

func TestLockRejectedLockPushLeavesLocalWork(t *testing.T) {
	f := newLockWorkFixture(t, "local\n")
	preHead := strings.TrimSpace(mustGit(t, f.work, "rev-parse", "main"))
	installRejectLockPushHook(t, f.bare, filepath.Join(f.root, "rejected.log"))
	ctx := context.Background()
	if err := f.client.WriteFile(ctx, "queued.md", []byte("queued\n")); err != nil {
		t.Fatalf("queued write: %v", err)
	}
	if _, err := f.client.TakeLock(ctx, "25 Tasks/task.md", lockTestRequest("lock-1")); !errors.Is(
		err,
		git.ErrLockConflict,
	) {
		t.Fatalf("expected ErrLockConflict, got %v", err)
	}
	if got := strings.TrimSpace(mustGit(t, f.work, "rev-parse", "main")); got != preHead {
		t.Fatalf("local branch moved: got %s want %s", got, preHead)
	}
	if got := lastPendingCount(t, f.fake); got != 1 {
		t.Fatalf("pending write lost: got %d", got)
	}
	if err := f.client.FlushPending(ctx); err != nil {
		t.Fatalf("FlushPending: %v", err)
	}
	assertFreshOrdinaryFiles(t, f.root, f.bare, map[string]string{
		"local.md":  "local\n",
		"queued.md": "queued\n",
	})
}

func TestLockLastKnownRemoteHeadFollowsFetchAndPush(t *testing.T) {
	bare, _, client := newLockFixture(t)
	ctx := context.Background()
	initial := remoteHead(t, bare)
	got, err := git.LastKnownRemoteHeadForTest(ctx, client)
	if err != nil {
		t.Fatalf("lastKnownRemoteHead before any fetch: %v", err)
	}
	if got != initial {
		t.Fatalf("lastKnownRemoteHead = %s, want %s", got, initial)
	}

	result, err := client.TakeLock(ctx, "25 Tasks/task.md", lockTestRequest("lock-1"))
	if err != nil {
		t.Fatalf("TakeLock: %v", err)
	}
	got, err = git.LastKnownRemoteHeadForTest(ctx, client)
	if err != nil {
		t.Fatalf("lastKnownRemoteHead after take: %v", err)
	}
	if got != result.HeadSHA {
		t.Fatalf("lastKnownRemoteHead = %s, want %s", got, result.HeadSHA)
	}

	// Another writer pushes a new lock commit; ReadLock's fetch advances the
	// recorded head.
	other := filepath.Join(t.TempDir(), "other")
	mustGit(t, filepath.Dir(other), "clone", bare, other)
	configureClaimIdentity(t, other)
	otherClient := git.New(
		other,
		&noopMetrics{},
		libtime.NewCurrentDateTime(),
		"",
		git.NewMarkerResolver(other),
		git.WithLockEnabled(true),
	)
	otherResult, err := otherClient.TakeLock(
		ctx,
		"25 Tasks/other.md",
		lockTestRequest("lock-2", "task/other"),
	)
	if err != nil {
		t.Fatalf("other TakeLock: %v", err)
	}
	state, err := client.ReadLock(ctx, "25 Tasks/task.md")
	if err != nil {
		t.Fatalf("ReadLock: %v", err)
	}
	if state.HeadSHA != otherResult.HeadSHA {
		t.Fatalf("ReadLock head = %s, want %s", state.HeadSHA, otherResult.HeadSHA)
	}
	got, err = git.LastKnownRemoteHeadForTest(ctx, client)
	if err != nil {
		t.Fatalf("lastKnownRemoteHead after read: %v", err)
	}
	if got != otherResult.HeadSHA {
		t.Fatalf("lastKnownRemoteHead = %s, want %s", got, otherResult.HeadSHA)
	}
}

func remoteHead(t *testing.T, bare string) string {
	t.Helper()
	return strings.TrimSpace(mustGit(t, bare, "rev-parse", "refs/heads/main"))
}

func lastPendingCount(t *testing.T, fake *mocks.FakeMetrics) int {
	t.Helper()
	n := fake.SetWritePendingCallCount()
	if n == 0 {
		return 0
	}
	return fake.SetWritePendingArgsForCall(n - 1)
}
