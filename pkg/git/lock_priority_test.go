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

const (
	lockPriorityOrdinaryInitial = "---\ntitle: Ordinary\nstatus: in_progress\n---\nbody v0\n"
	lockPriorityLockedInitial   = "---\ntitle: Locked\nstatus: in_progress\n---\nbody v0\n"
)

// newLockPriorityCoalesceFixture builds a bare origin, a seed with two
// frontmatter task files under tasks/, a work clone and a lock-enabled client
// with coalescing enabled on a long delay.
func newLockPriorityCoalesceFixture(
	t *testing.T,
) (git.Git, *mocks.FakeMetrics, string, string) {
	t.Helper()
	root := t.TempDir()
	bare := filepath.Join(root, "origin.git")
	mustGit(t, root, "init", "--bare", bare)

	seed := filepath.Join(root, "seed")
	mustGit(t, root, "init", seed)
	configureClaimIdentity(t, seed)
	mustGit(t, seed, "checkout", "-b", "main")
	if err := os.MkdirAll(filepath.Join(seed, "tasks"), 0750); err != nil {
		t.Fatalf("mkdir tasks: %v", err)
	}
	if err := os.WriteFile(
		filepath.Join(seed, "tasks", "ordinary.md"),
		[]byte(lockPriorityOrdinaryInitial),
		0600,
	); err != nil {
		t.Fatalf("write ordinary task: %v", err)
	}
	if err := os.WriteFile(
		filepath.Join(seed, "tasks", "locked.md"),
		[]byte(lockPriorityLockedInitial),
		0600,
	); err != nil {
		t.Fatalf("write locked task: %v", err)
	}
	mustGit(t, seed, "add", "-A")
	mustGit(t, seed, "commit", "-m", "init")
	mustGit(t, seed, "remote", "add", "origin", bare)
	mustGit(t, seed, "push", "origin", "main")
	mustGit(t, bare, "symbolic-ref", "HEAD", "refs/heads/main")

	work := filepath.Join(root, "work")
	mustGit(t, root, "clone", bare, work)
	configureClaimIdentity(t, work)

	fake := &mocks.FakeMetrics{}
	client := git.New(
		work,
		fake,
		libtime.NewCurrentDateTime(),
		"",
		git.NewMarkerResolver(work),
		git.WithLockEnabled(true),
		git.WithCluster("test"),
		git.WithCoalesce(git.CoalesceConfig{
			Enabled:  true,
			Delay:    10 * time.Minute,
			MaxDelay: 10 * time.Minute,
		}),
	)
	return client, fake, work, bare
}

func newLockClientAt(t *testing.T, repo string) git.Git {
	t.Helper()
	return git.New(
		repo,
		&noopMetrics{},
		libtime.NewCurrentDateTime(),
		"",
		git.NewMarkerResolver(repo),
		git.WithLockEnabled(true),
		git.WithCluster("test"),
	)
}

func gitIsAncestor(t *testing.T, repo, ancestor, descendant string) bool {
	t.Helper()
	cmd := exec.Command("git", "merge-base", "--is-ancestor", ancestor, descendant)
	cmd.Dir = repo
	err := cmd.Run()
	if err == nil {
		return true
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
		return false
	}
	t.Fatalf("git merge-base --is-ancestor %s %s: %v", ancestor, descendant, err)
	return false
}

func commitFiles(t *testing.T, repo, commit string) []string {
	t.Helper()
	out := mustGit(t, repo, "show", "--name-only", "--format=", commit)
	var files []string
	for _, line := range strings.Split(out, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			files = append(files, line)
		}
	}
	return files
}

func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

func nonMergeCommits(t *testing.T, repo, rangeSpec string) []string {
	t.Helper()
	return strings.Fields(mustGit(t, repo, "rev-list", "--no-merges", rangeSpec))
}

func waitForRepoMutexWaiters(t *testing.T, client git.Git, ordinary, priority int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		gotOrdinary, gotPriority := git.RepoMutexWaitersForTest(client)
		if gotOrdinary == ordinary && gotPriority == priority {
			return
		}
		time.Sleep(time.Millisecond)
	}
	gotOrdinary, gotPriority := git.RepoMutexWaitersForTest(client)
	t.Fatalf(
		"repo mutex waiters ordinary=%d priority=%d, want ordinary=%d priority=%d",
		gotOrdinary,
		gotPriority,
		ordinary,
		priority,
	)
}

// TestLockPriorityNotBatchedWithOrdinaryWrite covers AC9's first half and AC15
// overlap: a lock commit is its own commit and does not absorb a pending
// ordinary write; the later flush merges the lock commit while keeping the
// remote's lock fields.
func TestLockPriorityNotBatchedWithOrdinaryWrite(t *testing.T) {
	ctx := context.Background()
	client, fake, work, bare := newLockPriorityCoalesceFixture(t)
	preLockHead := remoteHead(t, bare)

	ordinaryContent := []byte(
		"---\ntitle: Ordinary\nstatus: in_progress\nphase: execution\n---\nbody v2\n",
	)
	if err := client.WriteFile(ctx, "tasks/ordinary.md", ordinaryContent); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if got := lastPendingCount(t, fake); got != 1 {
		t.Fatalf("pending count after write = %d, want 1", got)
	}
	if got := strings.TrimSpace(mustGit(t, work, "rev-parse", "HEAD")); got != preLockHead {
		t.Fatalf("ordinary write committed before flush: HEAD %s, want %s", got, preLockHead)
	}

	lockResult, err := client.TakeLock(ctx, "tasks/locked.md", lockTestRequest("lock-1"))
	if err != nil {
		t.Fatalf("TakeLock: %v", err)
	}
	assertLockCommitBeforeFlush(t, bare, lockResult.HeadSHA, preLockHead)
	if got := lastPendingCount(t, fake); got != 1 {
		t.Fatalf("pending count after take = %d, want 1", got)
	}

	if err := client.FlushPending(ctx); err != nil {
		t.Fatalf("FlushPending: %v", err)
	}
	assertMergedLockAndOrdinary(t, bare, preLockHead, lockResult.HeadSHA, ordinaryContent)
}

func assertLockCommitBeforeFlush(t *testing.T, bare, lockCommit, preLockHead string) {
	t.Helper()
	if got := remoteHead(t, bare); got != lockCommit {
		t.Fatalf("remote head = %s, want lock commit %s", got, lockCommit)
	}
	if got := mustGit(t, bare, "show", lockCommit+":tasks/ordinary.md"); got !=
		lockPriorityOrdinaryInitial {
		t.Fatalf("remote ordinary file changed before flush:\n%s", got)
	}
	if got := mustGit(t, bare, "show", lockCommit+":tasks/locked.md"); !strings.Contains(
		got,
		`lock_id: "lock-1"`,
	) {
		t.Fatalf("lock commit does not carry lock fields:\n%s", got)
	}
	lockParent := strings.TrimSpace(mustGit(t, bare, "rev-parse", lockCommit+"^"))
	if lockParent != preLockHead {
		t.Fatalf("lock commit parent = %s, want pre-lock head %s", lockParent, preLockHead)
	}
	lockFiles := commitFiles(t, bare, lockCommit)
	if len(lockFiles) != 1 || lockFiles[0] != "tasks/locked.md" {
		t.Fatalf("lock commit files = %v, want [tasks/locked.md]", lockFiles)
	}
}

func assertMergedLockAndOrdinary(
	t *testing.T,
	bare, preLockHead, lockCommit string,
	ordinaryContent []byte,
) {
	t.Helper()
	finalHead := remoteHead(t, bare)
	if finalHead == lockCommit {
		t.Fatal("flush did not advance the remote head")
	}
	if !gitIsAncestor(t, bare, lockCommit, finalHead) {
		t.Fatalf("lock commit %s is not an ancestor of final head %s", lockCommit, finalHead)
	}
	lockedAtFinal := mustGit(t, bare, "show", finalHead+":tasks/locked.md")
	if !strings.Contains(lockedAtFinal, `lock_id: "lock-1"`) {
		t.Fatalf("lock fields lost after flush:\n%s", lockedAtFinal)
	}
	if got := mustGit(t, bare, "show", finalHead+":tasks/ordinary.md"); got != string(
		ordinaryContent,
	) {
		t.Fatalf("remote ordinary file after flush = %q, want %q", got, ordinaryContent)
	}
	var ordinaryCommit string
	for _, commit := range nonMergeCommits(t, bare, preLockHead+".."+finalHead) {
		files := commitFiles(t, bare, commit)
		hasLocked := containsString(files, "tasks/locked.md")
		hasOrdinary := containsString(files, "tasks/ordinary.md")
		if hasLocked && hasOrdinary {
			t.Fatalf(
				"non-merge commit %s carries both a lock_ change and the ordinary change: %v",
				commit,
				files,
			)
		}
		if hasOrdinary {
			ordinaryCommit = commit
		}
	}
	if ordinaryCommit == "" {
		t.Fatal("no non-merge ordinary flush commit found")
	}
	ordinaryFiles := commitFiles(t, bare, ordinaryCommit)
	if len(ordinaryFiles) != 1 || ordinaryFiles[0] != "tasks/ordinary.md" {
		t.Fatalf("flush commit files = %v, want [tasks/ordinary.md]", ordinaryFiles)
	}
	ordinaryParent := strings.TrimSpace(mustGit(t, bare, "rev-parse", ordinaryCommit+"^"))
	if ordinaryParent != preLockHead {
		t.Fatalf("ordinary commit parent = %s, want pre-lock head %s", ordinaryParent, preLockHead)
	}
}

type lockTakeOutcome struct {
	result git.LockResult
	err    error
}

// TestLockPriorityServedBeforeQueuedOrdinaryFlush covers AC9's second half: a
// lock request is served before an ordinary flush that queued first.
//
// Discrimination proof:
//
//	Temporarily routing TakeLock back through the plain FIFO lane
//	(g.lockWithContext) made this test fail:
//	  lock_priority_test.go:302: repo mutex waiters ordinary=2 priority=0, want ordinary=1 priority=1
//	  --- FAIL: TestLockPriorityServedBeforeQueuedOrdinaryFlush (10.12s)
//	With the priority lane restored it passes:
//	  --- PASS: TestLockPriorityServedBeforeQueuedOrdinaryFlush (0.43s)
func TestLockPriorityServedBeforeQueuedOrdinaryFlush(t *testing.T) {
	ctx := context.Background()
	client, _, _, bare := newLockPriorityCoalesceFixture(t)
	preLockHead := remoteHead(t, bare)

	ordinaryContent := []byte(
		"---\ntitle: Ordinary\nstatus: in_progress\nphase: execution\n---\nbody v2\n",
	)
	if err := client.WriteFile(ctx, "tasks/ordinary.md", ordinaryContent); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	release := git.HoldRepoLockForTest(client)
	flushDone := make(chan error, 1)
	go func() { flushDone <- client.FlushPending(ctx) }()
	waitForRepoMutexWaiters(t, client, 1, 0)

	takeDone := make(chan lockTakeOutcome, 1)
	start := time.Now()
	go func() {
		result, err := client.TakeLock(ctx, "tasks/locked.md", lockTestRequest("lock-1"))
		takeDone <- lockTakeOutcome{result: result, err: err}
	}()
	waitForRepoMutexWaiters(t, client, 1, 1)
	release()

	var take lockTakeOutcome
	select {
	case take = <-takeDone:
	case <-time.After(30 * time.Second):
		t.Fatal("TakeLock did not complete promptly; it may have waited for the coalesce window")
	}
	if elapsed := time.Since(start); elapsed >= time.Minute {
		t.Fatalf("TakeLock took %s, want well under the 10-minute coalesce window", elapsed)
	}
	if take.err != nil {
		t.Fatalf("TakeLock: %v", take.err)
	}
	select {
	case err := <-flushDone:
		if err != nil {
			t.Fatalf("FlushPending: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("FlushPending did not complete")
	}
	assertLockServedBeforeFlush(t, bare, preLockHead, take.result.HeadSHA, ordinaryContent)
}

func assertLockServedBeforeFlush(
	t *testing.T,
	bare, preLockHead, lockCommit string,
	ordinaryContent []byte,
) {
	t.Helper()
	lockParent := strings.TrimSpace(mustGit(t, bare, "rev-parse", lockCommit+"^"))
	if lockParent != preLockHead {
		t.Fatalf(
			"lock commit parent = %s, want pre-lock head %s (lock was not served before the flush)",
			lockParent,
			preLockHead,
		)
	}
	finalHead := remoteHead(t, bare)
	if !gitIsAncestor(t, bare, lockCommit, finalHead) {
		t.Fatalf("lock commit %s is not reachable from final head %s", lockCommit, finalHead)
	}
	ordinaryCommits := strings.Fields(
		mustGit(t, bare, "log", "--no-merges", "--format=%H", preLockHead+".."+finalHead,
			"--", "tasks/ordinary.md"),
	)
	if len(ordinaryCommits) == 0 {
		t.Fatal("no ordinary flush commit found on the remote")
	}
	flushCommit := ordinaryCommits[0]
	if gitIsAncestor(t, bare, flushCommit, lockCommit) {
		t.Fatalf(
			"ordinary flush commit %s is an ancestor of lock commit %s; lock was not served first",
			flushCommit,
			lockCommit,
		)
	}
	if !gitIsAncestor(t, bare, flushCommit, finalHead) {
		t.Fatalf("ordinary commit %s is not reachable from final head %s", flushCommit, finalHead)
	}
	if got := mustGit(t, bare, "show", finalHead+":tasks/ordinary.md"); got != string(
		ordinaryContent,
	) {
		t.Fatalf("remote ordinary file = %q, want %q", got, ordinaryContent)
	}
}

// TestLockPriorityLockWaitsForRepositoryMutexThenRechecks covers the failure
// mode "Lock request while a pull/merge runs": the lock take waits for the
// repository mutex, re-fetches and re-checks the new head, and an ordinary
// merge never combines two lock states.
func TestLockPriorityLockWaitsForRepositoryMutexThenRechecks(t *testing.T) {
	t.Run(
		"competing lock pushed while mutex held",
		testLockPriorityCompetingLockWhileMutexHeld,
	)

	t.Run(
		"slow pull merges live competing lock then take re-checks",
		testLockPrioritySlowPullLiveLock,
	)

	t.Run(
		"slow pull merges expired lock then take commits on fetched head",
		testLockPrioritySlowPullExpiredLock,
	)
}

func newLockOtherClone(t *testing.T, bare string) string {
	t.Helper()
	other := filepath.Join(t.TempDir(), "other")
	mustGit(t, filepath.Dir(other), "clone", bare, other)
	configureClaimIdentity(t, other)
	return other
}

func startTakeLock(
	ctx context.Context,
	client git.Git,
	path, lockID string,
) <-chan lockTakeOutcome {
	takeDone := make(chan lockTakeOutcome, 1)
	go func() {
		result, err := client.TakeLock(ctx, path, lockTestRequest(lockID))
		takeDone <- lockTakeOutcome{result: result, err: err}
	}()
	return takeDone
}

func waitTakeLock(
	t *testing.T,
	takeDone <-chan lockTakeOutcome,
	timeout time.Duration,
) lockTakeOutcome {
	t.Helper()
	select {
	case take := <-takeDone:
		return take
	case <-time.After(timeout):
		t.Fatal("TakeLock did not return")
		return lockTakeOutcome{}
	}
}

func waitPull(t *testing.T, pullDone <-chan error, timeout time.Duration) {
	t.Helper()
	select {
	case err := <-pullDone:
		if err != nil {
			t.Fatalf("Pull: %v", err)
		}
	case <-time.After(timeout):
		t.Fatal("Pull did not finish")
	}
}

func requireHeldLock(t *testing.T, err error, wantLockID string) {
	t.Helper()
	var held *git.LockHeldError
	if !errors.As(err, &held) {
		t.Fatalf("TakeLock err = %v, want *LockHeldError", err)
	}
	if held.LockID != wantLockID {
		t.Fatalf("held lock id = %q, want %s", held.LockID, wantLockID)
	}
}

func writeLockPriorityLocalCommit(t *testing.T, clone, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(clone, name), []byte(content), 0600); err != nil {
		t.Fatalf("write local: %v", err)
	}
	mustGit(t, clone, "add", name)
	mustGit(t, clone, "commit", "-m", "local ordinary change")
}

func testLockPriorityCompetingLockWhileMutexHeld(t *testing.T) {
	ctx := context.Background()
	bare, clone, client := newLockFixtureWithFiles(t, nil)
	preHead := remoteHead(t, bare)

	release := git.HoldRepoLockForTest(client)
	other := newLockOtherClone(t, bare)
	otherResult, err := newLockClientAt(t, other).TakeLock(
		ctx,
		"25 Tasks/task.md",
		lockTestRequest("lock-2"),
	)
	if err != nil {
		t.Fatalf("other TakeLock: %v", err)
	}

	takeDone := startTakeLock(ctx, client, "25 Tasks/task.md", "lock-1")
	waitForRepoMutexWaiters(t, client, 0, 1)
	release()
	take := waitTakeLock(t, takeDone, 15*time.Second)
	requireHeldLock(t, take.err, "lock-2")

	if got := remoteHead(t, bare); got != otherResult.HeadSHA {
		t.Fatalf("remote head = %s, want competing lock %s", got, otherResult.HeadSHA)
	}
	content := mustGit(t, bare, "show", otherResult.HeadSHA+":25 Tasks/task.md")
	if !strings.Contains(content, `lock_id: "lock-2"`) ||
		strings.Contains(content, "lock-1") {
		t.Fatalf("remote task file carries wrong lock:\n%s", content)
	}
	if got := strings.TrimSpace(
		mustGit(t, bare, "rev-list", "--count", preHead+".."+remoteHead(t, bare)),
	); got != "1" {
		t.Fatalf("remote advanced by %s commits, want 1 (no losing lock commit)", got)
	}
	if got := strings.TrimSpace(mustGit(t, clone, "rev-parse", "main")); got != preHead {
		t.Fatalf("local branch moved: %s, want %s", got, preHead)
	}
}

func testLockPrioritySlowPullLiveLock(t *testing.T) {
	ctx := context.Background()
	bare, clone, client := newLockFixtureWithFiles(t, nil)
	baseHead := remoteHead(t, bare)
	writeLockPriorityLocalCommit(t, clone, "local.md", "local\n")

	other := newLockOtherClone(t, bare)
	otherResult, err := newLockClientAt(t, other).TakeLock(
		ctx,
		"25 Tasks/task.md",
		lockTestRequest("lock-2"),
	)
	if err != nil {
		t.Fatalf("other TakeLock: %v", err)
	}

	marker := installClaimPreReceiveHook(t, bare, 2)
	pullDone := make(chan error, 1)
	go func() { pullDone <- client.Pull(ctx) }()
	waitForFile(t, marker, 15*time.Second)

	takeDone := startTakeLock(ctx, client, "25 Tasks/task.md", "lock-1")
	waitForRepoMutexWaiters(t, client, 0, 1)
	waitPull(t, pullDone, 30*time.Second)
	take := waitTakeLock(t, takeDone, 30*time.Second)
	requireHeldLock(t, take.err, "lock-2")

	mergedHead := remoteHead(t, bare)
	if mergedHead == baseHead || mergedHead == otherResult.HeadSHA {
		t.Fatalf("expected a pushed merge commit, got %s", mergedHead)
	}
	mergedContent := mustGit(t, bare, "show", mergedHead+":25 Tasks/task.md")
	remoteContent := mustGit(t, bare, "show", otherResult.HeadSHA+":25 Tasks/task.md")
	if mergedContent != remoteContent {
		t.Fatalf(
			"merge did not keep the remote lock state verbatim:\nmerged:\n%s\nremote:\n%s",
			mergedContent,
			remoteContent,
		)
	}
	if strings.Count(mergedContent, "lock_id:") != 1 {
		t.Fatalf("merged task file carries more than one lock state:\n%s", mergedContent)
	}
	if strings.Contains(mergedContent, "lock-1") {
		t.Fatalf("merged task file carries the losing lock:\n%s", mergedContent)
	}
	if got := strings.Count(
		mustGit(t, bare, "log", "--format=%s", mergedHead),
		"git-rest: lock 25 Tasks/task.md",
	); got != 1 {
		t.Fatalf("remote has %d lock commits, want 1 (no losing attempt)", got)
	}
}

func testLockPrioritySlowPullExpiredLock(t *testing.T) {
	ctx := context.Background()
	bare, clone, client := newLockFixtureWithFiles(t, nil)
	writeLockPriorityLocalCommit(t, clone, "local.md", "local\n")
	localHead := strings.TrimSpace(mustGit(t, clone, "rev-parse", "main"))

	other := newLockOtherClone(t, bare)
	expiredContent := "---\ntitle: Task One\nstatus: in_progress\nphase: execution\n" +
		"lock_cluster: \"nuke\"\nlock_job: \"job-1\"\nlock_id: \"lock-old\"\n" +
		"lock_valid_until: \"2020-01-01T00:00:00Z\"\nlock_keys: [\"task/test\"]\n" +
		"---\n# Task\n\nbody\n"
	if err := os.WriteFile(
		filepath.Join(other, "25 Tasks", "task.md"),
		[]byte(expiredContent),
		0600,
	); err != nil {
		t.Fatalf("write expired lock: %v", err)
	}
	mustGit(t, other, "add", "25 Tasks/task.md")
	mustGit(t, other, "commit", "-m", "git-rest: lock 25 Tasks/task.md")
	mustGit(t, other, "push", "origin", "main")
	remoteLockCommit := remoteHead(t, bare)

	marker := installClaimPreReceiveHook(t, bare, 2)
	pullDone := make(chan error, 1)
	go func() { pullDone <- client.Pull(ctx) }()
	waitForFile(t, marker, 15*time.Second)

	takeDone := startTakeLock(ctx, client, "25 Tasks/task.md", "lock-1")
	waitForRepoMutexWaiters(t, client, 0, 1)
	waitPull(t, pullDone, 30*time.Second)
	take := waitTakeLock(t, takeDone, 30*time.Second)
	if take.err != nil {
		t.Fatalf("TakeLock: %v", take.err)
	}
	lockCommit := take.result.HeadSHA
	fetchedHead := strings.TrimSpace(mustGit(t, bare, "rev-parse", lockCommit+"^"))
	parents := strings.Fields(
		mustGit(t, bare, "rev-list", "--parents", "-n", "1", fetchedHead),
	)
	if len(parents) != 3 {
		t.Fatalf("fetched head %s is not the pull merge commit: %v", fetchedHead, parents)
	}
	if !containsString(parents[1:], localHead) ||
		!containsString(parents[1:], remoteLockCommit) {
		t.Fatalf(
			"fetched head parents %v do not include local %s and remote %s",
			parents[1:],
			localHead,
			remoteLockCommit,
		)
	}
	if got := mustGit(t, bare, "show", fetchedHead+":25 Tasks/task.md"); got != expiredContent {
		t.Fatalf("merge changed the remote lock state:\n%s", got)
	}
	lockFiles := commitFiles(t, bare, lockCommit)
	if len(lockFiles) != 1 || lockFiles[0] != "25 Tasks/task.md" {
		t.Fatalf("lock commit files = %v, want [25 Tasks/task.md]", lockFiles)
	}
	lockedContent := mustGit(t, bare, "show", lockCommit+":25 Tasks/task.md")
	if !strings.Contains(lockedContent, `lock_id: "lock-1"`) ||
		strings.Count(lockedContent, "lock_id:") != 1 {
		t.Fatalf("lock commit content unexpected:\n%s", lockedContent)
	}
}

// TestLockPriorityTwoTakesInOneInstanceSerialize proves two concurrent takes
// on one task file in one instance serialize on the repository mutex: one wins
// and the other re-checks and sees the winner's live lock.
func TestLockPriorityTwoTakesInOneInstanceSerialize(t *testing.T) {
	bare, _, client := newLockFixtureWithFiles(t, nil)
	preHead := remoteHead(t, bare)

	type outcome struct {
		id  string
		err error
	}
	start := make(chan struct{})
	results := make(chan outcome, 2)
	for _, id := range []string{"lock-a", "lock-b"} {
		id := id
		go func() {
			<-start
			_, err := client.TakeLock(context.Background(), "25 Tasks/task.md", lockTestRequest(id))
			results <- outcome{id: id, err: err}
		}()
	}
	close(start)

	var winnerID, loserID string
	for i := 0; i < 2; i++ {
		out := <-results
		if out.err == nil {
			winnerID = out.id
			continue
		}
		var held *git.LockHeldError
		if !errors.As(out.err, &held) {
			t.Fatalf("loser %s err = %v, want *LockHeldError", out.id, out.err)
		}
		loserID = out.id
	}
	if winnerID == "" || loserID == "" {
		t.Fatalf("expected one winner and one held take, got winner=%q loser=%q", winnerID, loserID)
	}

	head := remoteHead(t, bare)
	content := mustGit(t, bare, "show", head+":25 Tasks/task.md")
	if !strings.Contains(content, `lock_id: "`+winnerID+`"`) {
		t.Fatalf("remote task file missing winner %s:\n%s", winnerID, content)
	}
	if strings.Contains(content, loserID) {
		t.Fatalf("remote task file carries loser %s:\n%s", loserID, content)
	}
	if got := strings.TrimSpace(
		mustGit(t, bare, "rev-list", "--count", preHead+".."+head),
	); got != "1" {
		t.Fatalf("remote advanced by %s commits, want 1", got)
	}
}
