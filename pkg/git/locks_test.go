// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package git_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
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

func newLockFixture(t ginkgoTestT) (bare, clone string, client git.Git) {
	t.Helper()
	return newLockFixtureCore(t, nil, libtime.NewCurrentDateTime())
}

func newLockFixtureWithFiles(
	t ginkgoTestT,
	files map[string]string,
	options ...git.GitOption,
) (bare, clone string, client git.Git) {
	t.Helper()
	return newLockFixtureCore(t, files, libtime.NewCurrentDateTime(), options...)
}

func newLockFixtureCore(
	t ginkgoTestT,
	files map[string]string,
	clock libtime.CurrentDateTimeGetter,
	options ...git.GitOption,
) (bare, clone string, client git.Git) {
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
	taskContent := "---\ntitle: Task One\nstatus: in_progress\nphase: execution\n---\n# Task\n\nbody\n"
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
	for path, content := range files {
		fullPath := filepath.Join(seed, path)
		if err := os.MkdirAll(filepath.Dir(fullPath), 0750); err != nil {
			t.Fatalf("mkdir %s: %v", path, err)
		}
		if err := os.WriteFile(fullPath, []byte(content), 0600); err != nil {
			t.Fatalf("write %s: %v", path, err)
		}
	}
	mustGit(t, seed, "add", "-A")
	mustGit(t, seed, "commit", "-m", "init")
	mustGit(t, seed, "remote", "add", "origin", bare)
	mustGit(t, seed, "push", "origin", "main")
	mustGit(t, bare, "symbolic-ref", "HEAD", "refs/heads/main")

	clone = filepath.Join(root, "clone")
	mustGit(t, root, "clone", bare, clone)
	configureClaimIdentity(t, clone)
	allOptions := make([]git.GitOption, 0, 2+len(options))
	allOptions = append(allOptions, git.WithLockEnabled(true), git.WithCluster("test"))
	allOptions = append(allOptions, options...)
	client = git.New(
		clone,
		&noopMetrics{},
		clock,
		"",
		git.NewMarkerResolver(clone),
		allOptions...,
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
		"  msg=$(git log -1 --format=%s \"$new\" 2>/dev/null)\n" +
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

func remoteHead(t ginkgoTestT, bare string) string {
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

// installRejectFirstLockPushHook installs a pre-receive hook that logs every
// pushed commit subject and rejects the first lock or release push, creating
// marker so a test can observe when that rejection happened.
func installRejectFirstLockPushHook(t *testing.T, bare, marker, logPath string) {
	t.Helper()
	hooksDir := filepath.Join(bare, "hooks")
	if err := os.MkdirAll(hooksDir, 0o750); err != nil {
		t.Fatalf("mkdir hooks: %v", err)
	}
	hook := "#!/bin/sh\n" +
		"reject=0\n" +
		"while read old new ref; do\n" +
		"  msg=$(git log -1 --format=%s \"$new\" 2>/dev/null)\n" +
		"  echo \"$msg\" >> " + shellQuote(logPath) + "\n" +
		"  case \"$msg\" in\n" +
		"    'git-rest: lock '*|'git-rest: release '*)\n" +
		"      if [ ! -f " + shellQuote(marker) + " ]; then\n" +
		"        touch " + shellQuote(marker) + "\n" +
		"        reject=1\n" +
		"      fi\n" +
		"      ;;\n" +
		"  esac\n" +
		"done\n" +
		"exit $reject\n"
	if err := os.WriteFile(filepath.Join(hooksDir, "pre-receive"), []byte(hook), 0o755); err != nil {
		t.Fatalf("write pre-receive: %v", err)
	}
	mustGit(t, bare, "config", "core.hooksPath", "hooks")
}

func waitForFile(t *testing.T, path string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", path)
}

func captureSlog(t ginkgoTestT) *bytes.Buffer {
	t.Helper()
	buf := &bytes.Buffer{}
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(buf, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return buf
}

func TestLockTakeSkipsBrokenSiblingsWithoutLockFields(t *testing.T) {
	broken := "---\ntitle: [unclosed\n---\nbody\n"
	_, _, client := newLockFixtureWithFiles(t, map[string]string{
		"25 Tasks/broken1.md": broken,
		"25 Tasks/broken2.md": broken,
		"25 Tasks/broken3.md": broken,
	})
	if _, err := client.TakeLock(
		context.Background(),
		"25 Tasks/task.md",
		lockTestRequest("lock-1"),
	); err != nil {
		t.Fatalf("TakeLock with broken siblings without locks: %v", err)
	}
}

func TestLockTakeBlockedByBrokenSiblingWithLiveLock(t *testing.T) {
	sibling := "---\n" +
		"title: [unclosed\n" +
		"lock_id: \"sibling-lock\"\n" +
		"lock_valid_until: \"2099-01-01T00:00:00Z\"\n" +
		"lock_keys: [\"pr/o/r/1\"]\n" +
		"---\nbody\n"
	_, _, client := newLockFixtureWithFiles(t, map[string]string{
		"25 Tasks/broken.md": sibling,
	})
	_, err := client.TakeLock(
		context.Background(),
		"25 Tasks/task.md",
		lockTestRequest("lock-1", "pr/o/r/1"),
	)
	var held *git.LockHeldError
	if !errors.As(err, &held) {
		t.Fatalf("expected LockHeldError, got %v", err)
	}
	if held.LockID != "sibling-lock" {
		t.Fatalf("blocking lock id = %q, want sibling-lock", held.LockID)
	}
}

func TestLockTakeBrokenSiblingWithUnreadableKeysBlocksOnlyItself(t *testing.T) {
	logs := captureSlog(t)
	sibling := "---\n" +
		"title: [unclosed\n" +
		"lock_id: \"sibling-lock\"\n" +
		"lock_valid_until: \"2099-01-01T00:00:00Z\"\n" +
		"lock_keys: [unclosed\n" +
		"---\nbody\n"
	_, _, client := newLockFixtureWithFiles(t, map[string]string{
		"25 Tasks/broken.md": sibling,
	})
	ctx := context.Background()
	if _, err := client.TakeLock(
		ctx,
		"25 Tasks/task.md",
		lockTestRequest("lock-1"),
	); err != nil {
		t.Fatalf("TakeLock on another page blocked by unreadable sibling: %v", err)
	}
	if !strings.Contains(
		logs.String(),
		"git-rest: sibling page with unreadable lock keys blocks only itself",
	) {
		t.Fatalf("missing unreadable-keys warning:\n%s", logs.String())
	}
	if !strings.Contains(logs.String(), "25 Tasks/broken.md") {
		t.Fatalf("warning does not name sibling path:\n%s", logs.String())
	}
	_, err := client.TakeLock(
		ctx,
		"25 Tasks/broken.md",
		lockTestRequest("lock-2", "task/broken"),
	)
	if !errors.Is(err, git.ErrMissingFrontmatter) {
		t.Fatalf("take of broken page: expected ErrMissingFrontmatter, got %v", err)
	}
	var held *git.LockHeldError
	if errors.As(err, &held) {
		t.Fatalf("take of broken page returned lock-held error: %v", err)
	}
}

func TestLockTakeSkipWarningLoggedOncePerHead(t *testing.T) {
	logs := captureSlog(t)
	broken := "---\ntitle: [unclosed\n---\nbody\n"
	bare, _, client := newLockFixtureWithFiles(
		t,
		map[string]string{
			"25 Tasks/broken1.md": broken,
			"25 Tasks/broken2.md": broken,
			"25 Tasks/broken3.md": broken,
		},
		git.WithLockBackoffForTest(func(int) time.Duration { return time.Millisecond }),
	)
	installRejectAllPushHook(t, bare, filepath.Join(t.TempDir(), "rejected.log"))
	for i := 0; i < 2; i++ {
		_, err := client.TakeLock(
			context.Background(),
			"25 Tasks/task.md",
			lockTestRequest("lock-1"),
		)
		if !errors.Is(err, git.ErrLockConflict) {
			t.Fatalf("take %d: expected ErrLockConflict, got %v", i, err)
		}
	}
	if got := strings.Count(
		logs.String(),
		"unreadable task pages without lock fields skipped",
	); got != 1 {
		t.Fatalf("expected 1 skip warning, got %d:\n%s", got, logs.String())
	}
	if !strings.Contains(logs.String(), "count=3") {
		t.Fatalf("skip warning missing count=3:\n%s", logs.String())
	}
}

func TestLockTakeReleasesRepositoryMutexDuringBackoff(t *testing.T) {
	bare, _, client := newLockFixtureWithFiles(
		t,
		nil,
		git.WithLockBackoffForTest(func(int) time.Duration { return 2 * time.Second }),
	)
	root := t.TempDir()
	marker := filepath.Join(root, "first-reject.marker")
	logPath := filepath.Join(root, "push-order.log")
	installRejectFirstLockPushHook(t, bare, marker, logPath)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	type takeOutcome struct {
		result git.LockResult
		err    error
	}
	done := make(chan takeOutcome, 1)
	go func() {
		result, err := client.TakeLock(ctx, "25 Tasks/task.md", lockTestRequest("lock-1"))
		done <- takeOutcome{result: result, err: err}
	}()
	waitForFile(t, marker, 10*time.Second)

	if err := client.WriteFile(ctx, "ordinary.md", []byte("ordinary\n")); err != nil {
		t.Fatalf("WriteFile during lock backoff: %v", err)
	}
	select {
	case outcome := <-done:
		t.Fatalf("TakeLock returned before WriteFile completed: %+v", outcome)
	default:
	}

	var outcome takeOutcome
	select {
	case outcome = <-done:
	case <-time.After(20 * time.Second):
		t.Fatalf("timed out waiting for TakeLock retry")
	}
	if outcome.err != nil {
		t.Fatalf("TakeLock: %v", outcome.err)
	}
	logged, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read hook log: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(logged)), "\n")
	writeIdx := -1
	secondLockIdx := -1
	lockCount := 0
	for i, line := range lines {
		if strings.Contains(line, "create ordinary.md") {
			writeIdx = i
		}
		if strings.Contains(line, "lock 25 Tasks/task.md") {
			lockCount++
			if lockCount == 2 {
				secondLockIdx = i
			}
		}
	}
	if writeIdx < 0 {
		t.Fatalf("hook log has no WriteFile push:\n%s", logged)
	}
	if secondLockIdx < 0 {
		t.Fatalf("hook log has no second lock push:\n%s", logged)
	}
	if writeIdx >= secondLockIdx {
		t.Fatalf(
			"WriteFile push (line %d) did not precede second lock push (line %d):\n%s",
			writeIdx,
			secondLockIdx,
			logged,
		)
	}
}

func TestLockTakeStopsWhenValidityExpiresDuringRetries(t *testing.T) {
	t0 := time.Date(2026, 12, 23, 18, 0, 0, 0, time.UTC)
	root := t.TempDir()
	marker := filepath.Join(root, "first-reject.marker")
	clock := libtime.CurrentDateTimeGetterFunc(func() libtime.DateTime {
		if _, err := os.Stat(marker); err == nil {
			return libtime.DateTime(t0.Add(2 * time.Minute))
		}
		return libtime.DateTime(t0)
	})
	bare, _, client := newLockFixtureCore(
		t,
		nil,
		clock,
		git.WithLockBackoffForTest(func(int) time.Duration { return time.Millisecond }),
	)
	logPath := filepath.Join(root, "push.log")
	installRejectFirstLockPushHook(t, bare, marker, logPath)

	request := lockTestRequest("lock-1")
	request.LockValidUntil = t0.Add(time.Minute).Format(time.RFC3339)
	_, err := client.TakeLock(context.Background(), "25 Tasks/task.md", request)
	if !errors.Is(err, git.ErrLockConflict) {
		t.Fatalf("expected ErrLockConflict, got %v", err)
	}
	logged, readErr := os.ReadFile(logPath)
	if readErr != nil {
		t.Fatalf("read hook log: %v", readErr)
	}
	lines := strings.FieldsFunc(string(logged), func(r rune) bool { return r == '\n' })
	if len(lines) != 1 {
		t.Fatalf("expected exactly 1 push attempt, got %d:\n%s", len(lines), logged)
	}
}

func TestLockTakeStopsWhenValidityExpiresWhileWaitingForMutex(t *testing.T) {
	t0 := time.Date(2026, 12, 23, 18, 0, 0, 0, time.UTC)
	root := t.TempDir()
	expired := filepath.Join(root, "expired.marker")
	clock := libtime.CurrentDateTimeGetterFunc(func() libtime.DateTime {
		if _, err := os.Stat(expired); err == nil {
			return libtime.DateTime(t0.Add(2 * time.Minute))
		}
		return libtime.DateTime(t0)
	})
	bare, _, client := newLockFixtureCore(
		t,
		nil,
		clock,
		git.WithLockBackoffForTest(func(int) time.Duration { return time.Millisecond }),
	)
	release := git.HoldRepoLockForTest(client)

	request := lockTestRequest("lock-1")
	request.LockValidUntil = t0.Add(time.Minute).Format(time.RFC3339)
	done := make(chan error, 1)
	go func() {
		_, err := client.TakeLock(context.Background(), "25 Tasks/task.md", request)
		done <- err
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, priority := git.RepoMutexWaitersForTest(client); priority > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("TakeLock never queued on the repository mutex")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if err := os.WriteFile(expired, []byte("expired\n"), 0600); err != nil {
		t.Fatalf("write marker: %v", err)
	}
	release()
	var err error
	select {
	case err = <-done:
	case <-time.After(20 * time.Second):
		t.Fatalf("timed out waiting for TakeLock")
	}
	if !errors.Is(err, git.ErrLockConflict) {
		t.Fatalf("expected ErrLockConflict after validity expired during the wait, got %v", err)
	}
	subjects := mustGit(t, bare, "log", "--format=%s", "main")
	if strings.TrimSpace(subjects) != "init" {
		t.Fatalf("expected only the init commit on the remote, got:\n%s", subjects)
	}
}

func TestLockReleaseRemovesQuotedLockFields(t *testing.T) {
	quoted := "---\ntitle: Task One\n" +
		"\"lock_cluster\": \"nuke\"\n" +
		"\"lock_job\": \"job-1\"\n" +
		"\"lock_id\": \"lock-1\"\n" +
		"\"lock_valid_until\": \"2099-01-01T00:00:00Z\"\n" +
		"\"lock_keys\": [\"task/test\"]\n" +
		"---\nbody\n"
	bare, _, client := newLockFixtureWithFiles(
		t,
		map[string]string{"25 Tasks/task.md": quoted},
	)
	if _, err := client.ReleaseLock(context.Background(), "25 Tasks/task.md", "lock-1"); err != nil {
		t.Fatalf("ReleaseLock: %v", err)
	}
	content := mustGit(t, bare, "show", "main:25 Tasks/task.md")
	if strings.Contains(content, "lock_") {
		t.Fatalf("quoted lock fields survived release:\n%s", content)
	}
	if !strings.Contains(content, "title: Task One") {
		t.Fatalf("release dropped ordinary frontmatter:\n%s", content)
	}
}

func TestLockTakeReplacesQuotedExpiredLockFields(t *testing.T) {
	quoted := "---\ntitle: Task One\n" +
		"\"lock_cluster\": \"nuke\"\n" +
		"\"lock_job\": \"old-job\"\n" +
		"\"lock_id\": \"old-lock\"\n" +
		"\"lock_valid_until\": \"2020-01-01T00:00:00Z\"\n" +
		"\"lock_keys\": [\"task/old\"]\n" +
		"---\nbody\n"
	bare, _, client := newLockFixtureWithFiles(
		t,
		map[string]string{"25 Tasks/task.md": quoted},
	)
	result, err := client.TakeLock(
		context.Background(),
		"25 Tasks/task.md",
		lockTestRequest("lock-1"),
	)
	if err != nil {
		t.Fatalf("TakeLock: %v", err)
	}
	if result.LockID != "lock-1" {
		t.Fatalf("expected lock-1, got %q", result.LockID)
	}
	content := mustGit(t, bare, "show", "main:25 Tasks/task.md")
	if strings.Contains(content, "\"lock_") {
		t.Fatalf("quoted lock key survived take:\n%s", content)
	}
	if got := strings.Count(content, "lock_id:"); got != 1 {
		t.Fatalf("expected exactly one lock_id line, got %d:\n%s", got, content)
	}
	if strings.Contains(content, "old-lock") || strings.Contains(content, "task/old") {
		t.Fatalf("stale lock values survived take:\n%s", content)
	}
}

func TestLockRefusesNonSimpleLockFields(t *testing.T) {
	cases := map[string]string{
		"nested lock_keys": "---\ntitle: Task One\n" +
			"lock_id: \"lock-1\"\n" +
			"lock_valid_until: \"2099-01-01T00:00:00Z\"\n" +
			"lock_keys:\n  - [\"task/test\"]\n" +
			"---\nbody\n",
		"escaped key alone": "---\ntitle: Task One\n" +
			"\"lock_cluster\": \"nuke\"\n\"lock_job\": \"job-1\"\n" +
			"\"lock\\u005fid\": \"lock-1\"\n" +
			"\"lock_valid_until\": \"2099-01-01T00:00:00Z\"\n" +
			"\"lock_keys\": [\"task/test\"]\n---\nbody\n",
		"escaped key duplicate": "---\ntitle: Task One\n" +
			"lock_id: \"lock-1\"\n\"lock\\u005fid\": \"lock-1\"\n" +
			"lock_valid_until: \"2099-01-01T00:00:00Z\"\n---\nbody\n",
		"explicit key alone": "---\ntitle: Task One\n" +
			"lock_cluster: \"nuke\"\nlock_job: \"job-1\"\n" +
			"? lock_id\n: \"lock-1\"\n" +
			"lock_valid_until: \"2099-01-01T00:00:00Z\"\n" +
			"lock_keys: [\"task/test\"]\n---\nbody\n",
		"explicit key duplicate": "---\ntitle: Task One\n" +
			"lock_id: \"lock-1\"\n? lock_id\n: \"lock-1\"\n" +
			"lock_valid_until: \"2099-01-01T00:00:00Z\"\n---\nbody\n",
	}
	for name, content := range cases {
		t.Run(name, func(t *testing.T) {
			bare, _, client := newLockFixtureWithFiles(
				t,
				map[string]string{"25 Tasks/task.md": content},
			)
			before := strings.TrimSpace(mustGit(t, bare, "rev-parse", "refs/heads/main"))
			_, takeErr := client.TakeLock(
				context.Background(),
				"25 Tasks/task.md",
				lockTestRequest("lock-2"),
			)
			if !errors.Is(takeErr, git.ErrLockFieldsReadonly) {
				t.Fatalf("expected ErrLockFieldsReadonly from take, got %v", takeErr)
			}
			_, releaseErr := client.ReleaseLock(context.Background(), "25 Tasks/task.md", "lock-1")
			if !errors.Is(releaseErr, git.ErrLockFieldsReadonly) {
				t.Fatalf("expected ErrLockFieldsReadonly from release, got %v", releaseErr)
			}
			after := strings.TrimSpace(mustGit(t, bare, "rev-parse", "refs/heads/main"))
			if after != before {
				t.Fatalf("remote head moved from %s to %s", before, after)
			}
			if got := mustGit(t, bare, "show", "refs/heads/main:25 Tasks/task.md"); got != content {
				t.Fatalf("remote task file changed:\n%s", got)
			}
		})
	}
}

func TestLockFetchesNoTags(t *testing.T) {
	bare, clone, client := newLockFixture(t)
	ctx := context.Background()
	mustGit(t, bare, "tag", "read-tag", "refs/heads/main")
	if _, err := client.ReadLock(ctx, "25 Tasks/task.md"); err != nil {
		t.Fatalf("ReadLock: %v", err)
	}
	if tags := strings.TrimSpace(mustGit(t, clone, "tag", "--list")); tags != "" {
		t.Fatalf("ReadLock fetched tags into the shared repo: %s", tags)
	}
	mustGit(t, bare, "tag", "take-tag", "refs/heads/main")
	if _, err := client.TakeLock(ctx, "25 Tasks/task.md", lockTestRequest("lock-1")); err != nil {
		t.Fatalf("TakeLock: %v", err)
	}
	if tags := strings.TrimSpace(mustGit(t, clone, "tag", "--list")); tags != "" {
		t.Fatalf("TakeLock fetched tags into the shared repo: %s", tags)
	}
}

func TestLockTakeSeesLockInSiblingWithLeadingSpaceName(t *testing.T) {
	locked := "---\ntitle: Locked\nlock_cluster: \"nuke\"\nlock_job: \"job-1\"\n" +
		"lock_id: \"space-lock\"\nlock_valid_until: \"2099-01-01T00:00:00Z\"\n" +
		"lock_keys: [\"task/test\"]\n---\nbody\n"
	_, _, client := newLockFixtureWithFiles(
		t,
		map[string]string{"25 Tasks/ locked.md": locked},
	)
	_, err := client.TakeLock(
		context.Background(),
		"25 Tasks/task.md",
		lockTestRequest("lock-1", "task/test"),
	)
	var held *git.LockHeldError
	if !errors.As(err, &held) {
		t.Fatalf("expected LockHeldError from leading-space sibling, got %v", err)
	}
	if held.LockID != "space-lock" {
		t.Fatalf("blocking lock_id = %q, want space-lock", held.LockID)
	}
}

func TestLockGuardUsesHeadFetchedByPushRetry(t *testing.T) {
	bare, _, client := newLockFixture(t)
	ctx := context.Background()
	if err := client.Pull(ctx); err != nil {
		t.Fatalf("Pull: %v", err)
	}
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
	if _, err := otherClient.TakeLock(ctx, "25 Tasks/task.md", lockTestRequest("lock-1")); err != nil {
		t.Fatalf("other TakeLock: %v", err)
	}
	remoteContent := mustGit(t, bare, "show", "refs/heads/main:25 Tasks/task.md")

	local := "---\ntitle: Task One\nstatus: in_progress\nphase: execution\n" +
		"note: local\n---\n# Task\n\nbody\n"
	err := client.WriteFile(ctx, "25 Tasks/task.md", []byte(local))
	if err == nil {
		t.Fatalf("expected the conflicting push to fail")
	}
	if errors.Is(err, git.ErrLockFieldsReadonly) {
		t.Fatalf("unexpected lock-fields refusal on the local write: %v", err)
	}

	candidate := strings.Replace(remoteContent, "body\n", "body edited\n", 1)
	err = client.WriteFile(ctx, "25 Tasks/task.md", []byte(candidate))
	if errors.Is(err, git.ErrLockFieldsReadonly) {
		t.Fatalf("guard refused a write matching the head fetched by push retry: %v", err)
	}
}

func TestLockRewritesBlockAndMultilineLockKeys(t *testing.T) {
	ctx := context.Background()
	expired := "\"2020-01-01T00:00:00Z\""
	head := "---\ntitle: Task One\nlock_id: \"lock-1\"\nlock_valid_until: " + expired + "\n"
	tail := "---\n# Task\n\nbody\n"
	cases := map[string]string{
		"blank line in block list": head +
			"lock_keys:\n  - \"task/a\"\n\n  - \"task/b\"\n" + tail,
		"comment line in block list": head +
			"lock_keys:\n  - \"task/a\"\n  # comment\n  - \"task/b\"\n" + tail,
		"unindented block list items": head +
			"lock_keys:\n- \"task/a\"\n- \"task/b\"\n" + tail,
		"multiline flow list closing bracket at column 0": head +
			"lock_keys: [\n  \"task/a\",\n  \"task/b\"\n]\n" + tail,
		"CRLF line ends": strings.ReplaceAll(head+
			"lock_keys:\n  - \"task/a\"\n\n  - \"task/b\"\n"+tail, "\n", "\r\n"),
		"lock field last before closing delimiter": "---\ntitle: Task One\n" +
			"lock_keys: [\"task/a\"]\nlock_id: \"lock-1\"\nlock_valid_until: " + expired + "\n" + tail,
	}
	for name, content := range cases {
		t.Run(name, func(t *testing.T) {
			runLockRewriteCase(ctx, t, content)
		})
	}
}

func runLockRewriteCase(ctx context.Context, t *testing.T, content string) {
	t.Helper()
	bare, _, client := newLockFixtureWithFiles(
		t,
		map[string]string{"25 Tasks/task.md": content},
	)
	if _, err := client.ReleaseLock(ctx, "25 Tasks/task.md", "lock-1"); err != nil {
		t.Fatalf("ReleaseLock: %v", err)
	}
	released := mustGit(t, bare, "show", "refs/heads/main:25 Tasks/task.md")
	if strings.Contains(released, "lock_") {
		t.Fatalf("release left lock lines:\n%s", released)
	}
	checkRewrittenLockPage(t, released, "", nil)

	if _, err := client.TakeLock(
		ctx,
		"25 Tasks/task.md",
		lockTestRequest("lock-2", "task/new"),
	); err != nil {
		t.Fatalf("TakeLock: %v", err)
	}
	taken := mustGit(t, bare, "show", "refs/heads/main:25 Tasks/task.md")
	checkRewrittenLockPage(t, taken, "lock-2", []string{"task/new"})

	bare2, _, client2 := newLockFixtureWithFiles(
		t,
		map[string]string{"25 Tasks/task.md": content},
	)
	if _, err := client2.TakeLock(
		ctx,
		"25 Tasks/task.md",
		lockTestRequest("lock-2", "task/new"),
	); err != nil {
		t.Fatalf("direct TakeLock: %v", err)
	}
	taken2 := mustGit(t, bare2, "show", "refs/heads/main:25 Tasks/task.md")
	checkRewrittenLockPage(t, taken2, "lock-2", []string{"task/new"})
}

func checkRewrittenLockPage(t *testing.T, after, wantID string, wantKeys []string) {
	t.Helper()
	fields, hasFM, err := git.ParseLockFieldsForTest([]byte(after))
	if err != nil || !hasFM {
		t.Fatalf("rewritten page not readable: %v\n%s", err, after)
	}
	if fields.LockID != wantID {
		t.Fatalf("lock_id = %q, want %q:\n%s", fields.LockID, wantID, after)
	}
	if !slices.Equal(fields.LockKeys, wantKeys) {
		t.Fatalf("lock_keys = %v, want %v:\n%s", fields.LockKeys, wantKeys, after)
	}
	if !strings.Contains(after, "title: Task One") || !strings.Contains(after, "# Task") {
		t.Fatalf("other content lost:\n%s", after)
	}
}

func TestLockRewriteKeepsTrailingCommentAboveNextField(t *testing.T) {
	ctx := context.Background()
	content := "---\ntitle: Task One\nlock_id: \"lock-1\"\n" +
		"lock_valid_until: \"2020-01-01T00:00:00Z\"\nlock_keys: [\"task/a\"]\n\n" +
		"# note\nstatus: in_progress\n---\n# Task\n\nbody\n"
	bare, _, client := newLockFixtureWithFiles(
		t,
		map[string]string{"25 Tasks/task.md": content},
	)
	if _, err := client.ReleaseLock(ctx, "25 Tasks/task.md", "lock-1"); err != nil {
		t.Fatalf("ReleaseLock: %v", err)
	}
	released := mustGit(t, bare, "show", "refs/heads/main:25 Tasks/task.md")
	if !strings.Contains(released, "\n\n# note\nstatus: in_progress\n") {
		t.Fatalf("release dropped the trailing blank/comment lines:\n%s", released)
	}

	bare2, _, client2 := newLockFixtureWithFiles(
		t,
		map[string]string{"25 Tasks/task.md": content},
	)
	if _, err := client2.TakeLock(
		ctx,
		"25 Tasks/task.md",
		lockTestRequest("lock-2", "task/new"),
	); err != nil {
		t.Fatalf("TakeLock: %v", err)
	}
	taken := mustGit(t, bare2, "show", "refs/heads/main:25 Tasks/task.md")
	if !strings.Contains(taken, "\n\n# note\nstatus: in_progress\n") {
		t.Fatalf("take dropped the trailing blank/comment lines:\n%s", taken)
	}
	checkRewrittenLockPage(t, taken, "lock-2", []string{"task/new"})
}

func TestLockReleasePageWithOnlyLockFields(t *testing.T) {
	content := "---\nlock_cluster: \"nuke\"\nlock_job: \"job-1\"\n" +
		"lock_id: \"lock-1\"\nlock_valid_until: \"2020-01-01T00:00:00Z\"\n" +
		"lock_keys: [\"task/a\"]\n---\nbody\n"
	bare, _, client := newLockFixtureWithFiles(
		t,
		map[string]string{"25 Tasks/task.md": content},
	)
	if _, err := client.ReleaseLock(
		context.Background(),
		"25 Tasks/task.md",
		"lock-1",
	); err != nil {
		t.Fatalf("ReleaseLock: %v", err)
	}
	released := mustGit(t, bare, "show", "refs/heads/main:25 Tasks/task.md")
	if released != "---\n---\nbody\n" {
		t.Fatalf("released page = %q, want an empty frontmatter and the body", released)
	}
}

func TestLockLenientReadsAllKeys(t *testing.T) {
	ctx := context.Background()
	cases := map[string]string{
		"duplicate lock_keys": "---\ntitle: Sibling\nlock_id: \"sib-lock\"\n" +
			"lock_valid_until: \"2099-01-01T00:00:00Z\"\n" +
			"lock_keys:\n  - \"task/a\"\nlock_keys:\n  - \"task/b\"\n: : :\n---\nbody\n",
		"block item with comment": "---\ntitle: Sibling\nlock_id: \"sib-lock\"\n" +
			"lock_valid_until: \"2099-01-01T00:00:00Z\"\n" +
			"lock_keys:\n  - \"task/a\"\n  - task/b # note\n: : :\n---\nbody\n",
		"flow list item with comment": "---\ntitle: Sibling\nlock_id: \"sib-lock\"\n" +
			"lock_valid_until: \"2099-01-01T00:00:00Z\"\n" +
			"lock_keys: [\n  \"task/a\",\n  task/b # note\n]\n: : :\n---\nbody\n",
	}
	for name, broken := range cases {
		t.Run(name, func(t *testing.T) {
			for _, key := range []string{"task/a", "task/b"} {
				_, _, client := newLockFixtureWithFiles(
					t,
					map[string]string{"25 Tasks/other.md": broken},
				)
				_, err := client.TakeLock(
					ctx,
					"25 Tasks/task.md",
					lockTestRequest("lock-2", key),
				)
				var held *git.LockHeldError
				if !errors.As(err, &held) {
					t.Fatalf("expected LockHeldError for %s, got %v", key, err)
				}
				if held.LockID != "sib-lock" {
					t.Fatalf("blocking lock_id = %q, want sib-lock", held.LockID)
				}
			}
		})
	}
}

func TestLockTakeBlockedByBrokenSiblingBlockKeysWithBlankLine(t *testing.T) {
	broken := "---\ntitle: Sibling\nlock_id: \"sib-lock\"\n" +
		"lock_valid_until: \"2099-01-01T00:00:00Z\"\n" +
		"lock_keys:\n  - \"task/a\"\n\n  - \"task/b\"\n: : :\n---\nbody\n"
	_, _, client := newLockFixtureWithFiles(
		t,
		map[string]string{"25 Tasks/other.md": broken},
	)
	_, err := client.TakeLock(
		context.Background(),
		"25 Tasks/task.md",
		lockTestRequest("lock-2", "task/b"),
	)
	var held *git.LockHeldError
	if !errors.As(err, &held) {
		t.Fatalf("expected LockHeldError for task/b from broken sibling, got %v", err)
	}
	if held.LockID != "sib-lock" {
		t.Fatalf("blocking lock_id = %q, want sib-lock", held.LockID)
	}
}

func TestLockReadAnswersWhileRepositoryMutexHeld(t *testing.T) {
	bare, clone, client := newLockFixture(t)
	marker := installClaimPreReceiveHook(t, bare, 30)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	writeDone := make(chan error, 1)
	go func() {
		writeDone <- client.WriteFile(ctx, "ordinary.md", []byte("ordinary\n"))
	}()
	waitForFile(t, marker, 10*time.Second)

	// The sleeping first push has already launched its hook; point the hook
	// path at an empty value so the second clone's push is not slowed.
	mustGit(t, bare, "config", "core.hooksPath", "")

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
		git.WithCluster("test"),
	)
	otherResult, err := otherClient.TakeLock(
		ctx,
		"25 Tasks/task.md",
		lockTestRequest("lock-2"),
	)
	if err != nil {
		t.Fatalf("other TakeLock: %v", err)
	}

	remoteRefBefore := strings.TrimSpace(
		mustGit(t, clone, "rev-parse", "refs/remotes/origin/main"),
	)
	localHeadBefore := strings.TrimSpace(mustGit(t, clone, "rev-parse", "refs/heads/main"))
	_, fetchHeadErrBefore := os.Stat(filepath.Join(clone, ".git", "FETCH_HEAD"))
	fetchHeadPresentBefore := fetchHeadErrBefore == nil

	readCtx, readCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer readCancel()
	start := time.Now()
	state, err := client.ReadLock(readCtx, "25 Tasks/task.md")
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("ReadLock: %v", err)
	}
	if elapsed > 10*time.Second {
		t.Fatalf("ReadLock took %s, want <= 10s", elapsed)
	}
	if state.LockID != "lock-2" {
		t.Fatalf("ReadLock lock_id = %q, want lock-2", state.LockID)
	}
	if state.HeadSHA != otherResult.HeadSHA {
		t.Fatalf("ReadLock head = %s, want %s", state.HeadSHA, otherResult.HeadSHA)
	}
	assertReadWroteNoSharedRefs(t, clone, remoteRefBefore, localHeadBefore, fetchHeadPresentBefore)

	cancel()
	select {
	case <-writeDone:
	case <-time.After(10 * time.Second):
		t.Fatalf("slow WriteFile did not stop after cancel")
	}
}

// assertReadWroteNoSharedRefs checks that a read left remote-tracking refs,
// the local branch and FETCH_HEAD unchanged and deleted its private read refs.
func assertReadWroteNoSharedRefs(
	t *testing.T,
	clone, remoteRefBefore, localHeadBefore string,
	fetchHeadPresentBefore bool,
) {
	t.Helper()
	if got := strings.TrimSpace(
		mustGit(t, clone, "rev-parse", "refs/remotes/origin/main"),
	); got != remoteRefBefore {
		t.Fatalf("ReadLock changed refs/remotes/origin/main: %s -> %s", remoteRefBefore, got)
	}
	if got := strings.TrimSpace(
		mustGit(t, clone, "rev-parse", "refs/heads/main"),
	); got != localHeadBefore {
		t.Fatalf("ReadLock changed refs/heads/main: %s -> %s", localHeadBefore, got)
	}
	_, fetchHeadErrAfter := os.Stat(filepath.Join(clone, ".git", "FETCH_HEAD"))
	if fetchHeadPresentBefore != (fetchHeadErrAfter == nil) {
		t.Fatalf("ReadLock changed FETCH_HEAD presence")
	}
	if refs := strings.TrimSpace(
		mustGit(t, clone, "for-each-ref", "refs/git-rest/lock-read"),
	); refs != "" {
		t.Fatalf("private read refs left behind: %s", refs)
	}
}

func TestLockReadConcurrent(t *testing.T) {
	bare, clone, client := newLockFixture(t)
	marker := installClaimPreReceiveHook(t, bare, 30)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	writeDone := make(chan error, 1)
	go func() {
		writeDone <- client.WriteFile(ctx, "ordinary.md", []byte("ordinary\n"))
	}()
	waitForFile(t, marker, 10*time.Second)

	const readers = 8
	states := make([]git.LockState, readers)
	errs := make([]error, readers)
	readCtx, readCancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer readCancel()
	var wg sync.WaitGroup
	for i := 0; i < readers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			states[i], errs[i] = client.ReadLock(readCtx, "25 Tasks/task.md")
		}(i)
	}
	wg.Wait()
	for i := 0; i < readers; i++ {
		if errs[i] != nil {
			t.Fatalf("read %d: %v", i, errs[i])
		}
		if states[i].HeadSHA == "" {
			t.Fatalf("read %d returned empty head_sha", i)
		}
	}
	if refs := strings.TrimSpace(
		mustGit(t, clone, "for-each-ref", "refs/git-rest/lock-read"),
	); refs != "" {
		t.Fatalf("private read refs left behind: %s", refs)
	}
	cancel()
	select {
	case <-writeDone:
	case <-time.After(10 * time.Second):
		t.Fatalf("slow WriteFile did not stop after cancel")
	}
}

func TestLockReadParallelWhileRemoteAdvances(t *testing.T) {
	const pushes = 8
	extra := make(map[string]string, pushes)
	for i := 0; i < pushes; i++ {
		extra[fmt.Sprintf("25 Tasks/task-%d.md", i)] = fmt.Sprintf(
			"---\ntitle: Task %d\nphase: execution\n---\nbody\n",
			i,
		)
	}
	bare, clone, client := newLockFixtureWithFiles(t, extra)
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
		git.WithCluster("test"),
	)

	pusherDone := make(chan error, 1)
	firstPushed := make(chan struct{})
	go func() {
		for i := 0; i < pushes; i++ {
			path := fmt.Sprintf("25 Tasks/task-%d.md", i)
			req := lockTestRequest(fmt.Sprintf("lock-%d", i), fmt.Sprintf("task/%d", i))
			if _, err := otherClient.TakeLock(context.Background(), path, req); err != nil {
				pusherDone <- err
				return
			}
			if i == 0 {
				close(firstPushed)
			}
		}
		pusherDone <- nil
	}()
	select {
	case <-firstPushed:
	case err := <-pusherDone:
		t.Fatalf("pusher ended early: %v", err)
	case <-time.After(30 * time.Second):
		t.Fatalf("timed out waiting for first push")
	}

	const readers = 8
	results := make([]lockReadStartResult, readers)
	var wg sync.WaitGroup
	for i := 0; i < readers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i] = readLockWithStartHead(context.Background(), bare, client)
		}(i)
	}
	wg.Wait()
	if err := <-pusherDone; err != nil {
		t.Fatalf("pusher: %v", err)
	}
	for i, result := range results {
		if result.err != nil {
			t.Fatalf("read %d: %v", i, result.err)
		}
		assertDescendant(t, bare, result.startHead, result.state.HeadSHA, i)
	}
	if refs := strings.TrimSpace(
		mustGit(t, clone, "for-each-ref", "refs/git-rest/lock-read"),
	); refs != "" {
		t.Fatalf("private read refs left behind: %s", refs)
	}
}

// lockReadStartResult is one concurrent read's start head and result.
type lockReadStartResult struct {
	startHead string
	state     git.LockState
	err       error
}

// readLockWithStartHead records the remote head before starting one ReadLock.
func readLockWithStartHead(
	ctx context.Context,
	bare string,
	client git.Git,
) lockReadStartResult {
	out, err := exec.Command("git", "-C", bare, "rev-parse", "refs/heads/main").Output()
	if err != nil {
		return lockReadStartResult{err: err}
	}
	startHead := strings.TrimSpace(string(out))
	state, err := client.ReadLock(ctx, "25 Tasks/task.md")
	return lockReadStartResult{startHead: startHead, state: state, err: err}
}

// assertDescendant fails when returnedHead is not equal to or a descendant of
// startHead in the bare remote.
func assertDescendant(t *testing.T, bare, startHead, returnedHead string, index int) {
	t.Helper()
	out, err := exec.Command(
		"git",
		"-C",
		bare,
		"merge-base",
		"--is-ancestor",
		startHead,
		returnedHead,
	).CombinedOutput()
	if err != nil {
		t.Fatalf(
			"read %d: returned head %s is not a descendant of start head %s: %v %s",
			index,
			returnedHead,
			startHead,
			err,
			out,
		)
	}
}
