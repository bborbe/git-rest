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
	priorityOrdinarySeed    = "---\ntitle: Ordinary Task\nstatus: todo\nphase: execution\n---\n# Ordinary\n\nseed\n"
	priorityOrdinaryUpdated = "---\ntitle: Ordinary Task\nstatus: todo\nphase: execution\n---\n# Ordinary\n\nupdated\n"
	priorityLockedSeed      = "---\ntitle: Locked Task\nstatus: in_progress\nphase: execution\n---\n# Locked\n\nbody\n"
)

func lockPriorityLongCoalesce() git.GitOption {
	return git.WithCoalesce(git.CoalesceConfig{
		Enabled:  true,
		Delay:    10 * time.Minute,
		MaxDelay: 10 * time.Minute,
	})
}

// newLockPriorityFixture builds a bare origin seeded with two frontmatter task
// files under tasks/, a work clone, and a lock-enabled client with the extra
// options applied.
func newLockPriorityFixture(
	t *testing.T,
	options ...git.GitOption,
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
	for path, content := range map[string]string{
		"tasks/ordinary.md": priorityOrdinarySeed,
		"tasks/locked.md":   priorityLockedSeed,
	} {
		if err := os.WriteFile(filepath.Join(seed, path), []byte(content), 0600); err != nil {
			t.Fatalf("write seed %s: %v", path, err)
		}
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
	allOptions := make([]git.GitOption, 0, 2+len(options))
	allOptions = append(allOptions, git.WithLockEnabled(true), git.WithCluster("test"))
	allOptions = append(allOptions, options...)
	client := git.New(
		work,
		fake,
		libtime.NewCurrentDateTime(),
		"",
		git.NewMarkerResolver(work),
		allOptions...,
	)
	return client, fake, work, bare
}

// newLockPriorityPeer clones bare into a second directory and returns a
// lock-enabled client for it.
func newLockPriorityPeer(t *testing.T, bare string) (string, git.Git) {
	t.Helper()
	peer := filepath.Join(t.TempDir(), "peer")
	mustGit(t, filepath.Dir(peer), "clone", bare, peer)
	configureClaimIdentity(t, peer)
	client := git.New(
		peer,
		&noopMetrics{},
		libtime.NewCurrentDateTime(),
		"",
		git.NewMarkerResolver(peer),
		git.WithLockEnabled(true),
		git.WithCluster("test"),
	)
	return peer, client
}

func isAncestor(t *testing.T, repo, ancestor, descendant string) bool {
	t.Helper()
	cmd := exec.Command("git", "-C", repo, "merge-base", "--is-ancestor", ancestor, descendant)
	err := cmd.Run()
	if err == nil {
		return true
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
		return false
	}
	t.Fatalf("merge-base --is-ancestor %s %s: %v", ancestor, descendant, err)
	return false
}

func commitChangedPaths(t *testing.T, repo, commit string) []string {
	t.Helper()
	return strings.Fields(mustGit(t, repo, "show", "--name-only", "--format=", commit))
}

func containsPath(paths []string, want string) bool {
	for _, path := range paths {
		if path == want {
			return true
		}
	}
	return false
}

func countCommitsWithSubject(t *testing.T, repo, rev, subject string) int {
	t.Helper()
	count := 0
	for _, line := range strings.Split(mustGit(t, repo, "log", "--format=%s", rev), "\n") {
		if strings.TrimSpace(line) == subject {
			count++
		}
	}
	return count
}

// TestLockPriorityNotBatchedWithOrdinaryWrite covers AC9 (a lock commit is
// never batched into the coalesced pending-write flush) and the AC15 overlap
// (an ordinary write still lands later, merging with the lock commit while
// keeping the remote's lock fields verbatim).
//
//nolint:gocognit,funlen // linear end-to-end scenario with explicit assertions
func TestLockPriorityNotBatchedWithOrdinaryWrite(t *testing.T) {
	ctx := context.Background()
	client, fake, _, bare := newLockPriorityFixture(t, lockPriorityLongCoalesce())
	baseHead := remoteHead(t, bare)

	if err := client.WriteFile(ctx, "tasks/ordinary.md", []byte(priorityOrdinaryUpdated)); err != nil {
		t.Fatalf("write ordinary task: %v", err)
	}
	if got := lastPendingCount(t, fake); got != 1 {
		t.Fatalf("pending count after write = %d, want 1", got)
	}

	result, err := client.TakeLock(ctx, "tasks/locked.md", lockTestRequest("lock-1"))
	if err != nil {
		t.Fatalf("TakeLock: %v", err)
	}
	if result.HeadSHA == baseHead {
		t.Fatalf("TakeLock did not advance the remote head from %s", baseHead)
	}

	lockHead := remoteHead(t, bare)
	if lockHead != result.HeadSHA {
		t.Fatalf("remote head = %s, want lock commit %s", lockHead, result.HeadSHA)
	}
	if parent := strings.TrimSpace(mustGit(t, bare, "rev-parse", lockHead+"^")); parent != baseHead {
		t.Fatalf("lock commit parent = %s, want pre-lock head %s", parent, baseHead)
	}
	if got := mustGit(t, bare, "show", "main:tasks/ordinary.md"); got != priorityOrdinarySeed {
		t.Fatalf("ordinary write reached the remote with the lock commit: %q", got)
	}
	if got := lastPendingCount(t, fake); got != 1 {
		t.Fatalf(
			"pending count after TakeLock = %d, want 1 (lock must not flush or absorb it)",
			got,
		)
	}
	if lockFiles := commitChangedPaths(t, bare, lockHead); len(lockFiles) != 1 ||
		lockFiles[0] != "tasks/locked.md" {
		t.Fatalf("lock commit changed %v, want only tasks/locked.md", lockFiles)
	}

	if err := client.FlushPending(ctx); err != nil {
		t.Fatalf("FlushPending: %v", err)
	}
	finalHead := remoteHead(t, bare)
	if !isAncestor(t, bare, lockHead, finalHead) {
		t.Fatalf("lock commit %s is not an ancestor of final remote head %s", lockHead, finalHead)
	}
	if got := mustGit(t, bare, "show", "main:tasks/ordinary.md"); got != priorityOrdinaryUpdated {
		t.Fatalf("ordinary write missing from remote after flush: %q", got)
	}
	if got := mustGit(t, bare, "show", "main:tasks/locked.md"); !strings.Contains(
		got,
		`lock_id: "lock-1"`,
	) {
		t.Fatalf("lock fields lost after flush merge:\n%s", got)
	}

	// No non-merge commit carries both a lock_ change and the ordinary change:
	// the lock commit touches only the locked task, the flush commit only the
	// ordinary task.
	commits := strings.Fields(
		mustGit(t, bare, "rev-list", "--no-merges", baseHead+".."+finalHead),
	)
	if len(commits) != 2 {
		t.Fatalf("want 2 non-merge commits between base and final, got %v", commits)
	}
	var flushCommit string
	for _, commit := range commits {
		files := commitChangedPaths(t, bare, commit)
		touchesOrdinary := containsPath(files, "tasks/ordinary.md")
		touchesLocked := containsPath(files, "tasks/locked.md")
		if commit == lockHead {
			if touchesOrdinary || !touchesLocked {
				t.Fatalf("lock commit %s changed %v", commit, files)
			}
			continue
		}
		flushCommit = commit
		if touchesLocked || !touchesOrdinary {
			t.Fatalf("ordinary flush commit %s changed %v", commit, files)
		}
	}
	if flushCommit == "" {
		t.Fatal("no ordinary flush commit found")
	}
	if isAncestor(t, bare, flushCommit, lockHead) {
		t.Fatalf("ordinary flush commit %s is an ancestor of lock commit %s", flushCommit, lockHead)
	}
}

// TestLockPriorityServedBeforeQueuedOrdinaryFlush covers AC9's second half: a
// lock request arriving while an ordinary-write flush waits for the repository
// mutex is served first, and the lock take does not wait for the coalesce
// window.
//
// Discrimination proof (2026-12-24):
//   - Temporarily routing TakeLock through the plain FIFO lane (the priority
//     helper returned false, g.mu.Lock(ctx)) made this test fail:
//     "lock_priority_test.go:286: TakeLock did not register as a priority
//     waiter" ... "FAIL github.com/bborbe/git-rest/pkg/git 5.229s"
//   - Restoring the priority lane made it pass:
//     "PASS: TestLockPriorityServedBeforeQueuedOrdinaryFlush (0.67s)" ...
//     "ok github.com/bborbe/git-rest/pkg/git 0.678s"
//
//nolint:funlen // linear end-to-end scenario with explicit assertions
func TestLockPriorityServedBeforeQueuedOrdinaryFlush(t *testing.T) {
	ctx := context.Background()
	client, _, _, bare := newLockPriorityFixture(t, lockPriorityLongCoalesce())
	if err := client.WriteFile(ctx, "tasks/ordinary.md", []byte(priorityOrdinaryUpdated)); err != nil {
		t.Fatalf("write ordinary task: %v", err)
	}
	preLockHead := remoteHead(t, bare)

	release := git.HoldRepoLockForTest(client)
	flushDone := make(chan error, 1)
	go func() {
		flushDone <- client.FlushPending(ctx)
	}()
	if !waitFor(t, 5*time.Second, func() bool {
		ordinary, _ := git.RepoMutexWaitersForTest(client)
		return ordinary >= 1
	}) {
		release()
		t.Fatal("FlushPending did not register as an ordinary waiter")
	}

	type takeOutcome struct {
		result git.LockResult
		err    error
	}
	takeDone := make(chan takeOutcome, 1)
	takeStart := time.Now()
	go func() {
		result, err := client.TakeLock(ctx, "tasks/locked.md", lockTestRequest("lock-1"))
		takeDone <- takeOutcome{result: result, err: err}
	}()
	if !waitFor(t, 5*time.Second, func() bool {
		_, priority := git.RepoMutexWaitersForTest(client)
		return priority >= 1
	}) {
		release()
		t.Fatal("TakeLock did not register as a priority waiter")
	}
	release()

	var take takeOutcome
	select {
	case take = <-takeDone:
	case <-time.After(30 * time.Second):
		t.Fatal("timed out waiting for TakeLock")
	}
	elapsed := time.Since(takeStart)
	if take.err != nil {
		t.Fatalf("TakeLock: %v", take.err)
	}
	if elapsed >= 10*time.Minute {
		t.Fatalf("TakeLock took %s; it waited for the coalesce window", elapsed)
	}
	if elapsed >= 2*time.Minute {
		t.Fatalf("TakeLock took %s; unexpectedly slow", elapsed)
	}
	select {
	case err := <-flushDone:
		if err != nil {
			t.Fatalf("FlushPending: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("timed out waiting for FlushPending")
	}

	lockHead := take.result.HeadSHA
	if parent := strings.TrimSpace(mustGit(t, bare, "rev-parse", lockHead+"^")); parent != preLockHead {
		t.Fatalf(
			"lock commit parent = %s, want pre-lock head %s (lock waited behind the ordinary flush)",
			parent,
			preLockHead,
		)
	}
	finalHead := remoteHead(t, bare)
	if !isAncestor(t, bare, lockHead, finalHead) {
		t.Fatalf("lock commit %s not reachable from final remote head %s", lockHead, finalHead)
	}
	if got := mustGit(t, bare, "show", "main:tasks/ordinary.md"); got != priorityOrdinaryUpdated {
		t.Fatalf("ordinary write missing from remote: %q", got)
	}
	if got := mustGit(t, bare, "show", "main:tasks/locked.md"); !strings.Contains(
		got,
		`lock_id: "lock-1"`,
	) {
		t.Fatalf("lock fields missing from remote:\n%s", got)
	}

	var ordinaryCommit string
	for _, commit := range strings.Fields(
		mustGit(t, bare, "rev-list", "--no-merges", preLockHead+".."+finalHead),
	) {
		if containsPath(commitChangedPaths(t, bare, commit), "tasks/ordinary.md") {
			ordinaryCommit = commit
		}
	}
	if ordinaryCommit == "" {
		t.Fatal("ordinary write commit not found")
	}
	if isAncestor(t, bare, ordinaryCommit, lockHead) {
		t.Fatalf(
			"ordinary write commit %s is an ancestor of lock commit %s",
			ordinaryCommit,
			lockHead,
		)
	}
	if !isAncestor(t, bare, ordinaryCommit, finalHead) {
		t.Fatalf(
			"ordinary write commit %s not reachable from final remote head %s",
			ordinaryCommit,
			finalHead,
		)
	}
}

// TestLockPriorityLockWaitsForRepositoryMutexThenRechecks covers the failure
// mode "Two lock requests in the same instance" and "Lock request while a
// pull/merge runs": a lock take blocked on the repository mutex re-fetches and
// re-checks against the new head once it acquires it, and the ordinary merge
// never combines two lock states.
//
//nolint:gocognit,funlen // linear end-to-end scenario with explicit assertions
func TestLockPriorityLockWaitsForRepositoryMutexThenRechecks(t *testing.T) {
	ctx := context.Background()
	client, _, work, bare := newLockPriorityFixture(t)
	baseHead := remoteHead(t, bare)

	_, peer := newLockPriorityPeer(t, bare)
	peerResult, err := peer.TakeLock(ctx, "tasks/locked.md", lockTestRequest("competing"))
	if err != nil {
		t.Fatalf("peer TakeLock: %v", err)
	}
	competingHead := remoteHead(t, bare)
	if competingHead != peerResult.HeadSHA {
		t.Fatalf("remote head = %s, want competing lock %s", competingHead, peerResult.HeadSHA)
	}

	type takeOutcome struct {
		result git.LockResult
		err    error
	}
	release := git.HoldRepoLockForTest(client)
	done := make(chan takeOutcome, 1)
	go func() {
		result, err := client.TakeLock(ctx, "tasks/locked.md", lockTestRequest("loser"))
		done <- takeOutcome{result: result, err: err}
	}()
	if !waitFor(t, 5*time.Second, func() bool {
		_, priority := git.RepoMutexWaitersForTest(client)
		return priority >= 1
	}) {
		release()
		t.Fatal("TakeLock did not queue on the repository mutex")
	}
	select {
	case outcome := <-done:
		release()
		t.Fatalf("TakeLock returned while the repository mutex was held: %+v", outcome)
	default:
	}
	release()

	var outcome takeOutcome
	select {
	case outcome = <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("timed out waiting for TakeLock")
	}
	var held *git.LockHeldError
	if !errors.As(outcome.err, &held) {
		t.Fatalf("expected *LockHeldError, got %v", outcome.err)
	}
	if held.LockID != "competing" {
		t.Fatalf("blocking lock_id = %q, want competing", held.LockID)
	}
	if got := remoteHead(t, bare); got != competingHead {
		t.Fatalf("remote head moved after losing take: %s, want %s", got, competingHead)
	}
	if got := mustGit(t, bare, "show", "main:tasks/locked.md"); !strings.Contains(
		got,
		`lock_id: "competing"`,
	) {
		t.Fatalf("competing lock fields missing from remote:\n%s", got)
	}
	if got := strings.TrimSpace(mustGit(t, work, "rev-parse", "main")); got != baseHead {
		t.Fatalf("local branch moved after losing take: got %s want %s", got, baseHead)
	}

	// Part 2: a slow Pull merges a competing lock commit; the blocked take
	// re-fetches after the merge and sees the merged live lock, so it returns
	// *LockHeldError. The ordinary merge never combines two lock states.
	client2, _, work2, bare2 := newLockPriorityFixture(t)
	if err := os.WriteFile(filepath.Join(work2, "local-ahead.md"), []byte("ahead\n"), 0600); err != nil {
		t.Fatalf("write local ahead file: %v", err)
	}
	mustGit(t, work2, "add", "local-ahead.md")
	mustGit(t, work2, "commit", "-m", "local ordinary commit")

	_, peer2 := newLockPriorityPeer(t, bare2)
	if _, err := peer2.TakeLock(
		ctx,
		"tasks/locked.md",
		lockTestRequest("competing-pull"),
	); err != nil {
		t.Fatalf("peer2 TakeLock: %v", err)
	}

	marker := installClaimPreReceiveHook(t, bare2, 2)
	pullDone := make(chan error, 1)
	go func() {
		pullDone <- client2.Pull(ctx)
	}()
	waitForFile(t, marker, 10*time.Second)

	takeDone2 := make(chan takeOutcome, 1)
	go func() {
		result, err := client2.TakeLock(ctx, "tasks/locked.md", lockTestRequest("loser-pull"))
		takeDone2 <- takeOutcome{result: result, err: err}
	}()
	if !waitFor(t, 5*time.Second, func() bool {
		_, priority := git.RepoMutexWaitersForTest(client2)
		return priority >= 1
	}) {
		t.Fatal("TakeLock did not queue behind the running pull")
	}
	select {
	case err := <-pullDone:
		if err != nil {
			t.Fatalf("Pull: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("timed out waiting for Pull")
	}

	var outcome2 takeOutcome
	select {
	case outcome2 = <-takeDone2:
	case <-time.After(30 * time.Second):
		t.Fatal("timed out waiting for TakeLock after pull")
	}
	var held2 *git.LockHeldError
	if !errors.As(outcome2.err, &held2) {
		t.Fatalf("expected *LockHeldError after merge, got %v", outcome2.err)
	}
	if held2.LockID != "competing-pull" {
		t.Fatalf("blocking lock_id = %q, want competing-pull", held2.LockID)
	}

	finalHead := remoteHead(t, bare2)
	parents := strings.Fields(mustGit(t, bare2, "rev-list", "--parents", "-n", "1", finalHead))
	if len(parents) != 3 {
		t.Fatalf("expected merge commit with 2 parents, got %v", parents)
	}
	if got := strings.TrimSpace(
		mustGit(t, work2, "rev-parse", "refs/remotes/origin/main"),
	); got != finalHead {
		t.Fatalf(
			"lock take did not re-fetch the merged head: origin/main = %s, want %s",
			got,
			finalHead,
		)
	}
	lockedContent := mustGit(t, bare2, "show", "main:tasks/locked.md")
	if strings.Count(lockedContent, "lock_id:") != 1 ||
		!strings.Contains(lockedContent, `lock_id: "competing-pull"`) ||
		strings.Contains(lockedContent, "loser-pull") {
		t.Fatalf("merged task file carries combined or losing lock state:\n%s", lockedContent)
	}
	if got := countCommitsWithSubject(
		t, bare2, "main", "git-rest: lock tasks/locked.md",
	); got != 1 {
		t.Fatalf("remote carries %d lock commits, want 1 (no losing commit)", got)
	}
}

// TestLockPriorityTwoTakesInOneInstanceSerialize covers the same-instance race:
// two concurrent takes serialize on the repository mutex, exactly one wins,
// and the loser leaves no commit.
func TestLockPriorityTwoTakesInOneInstanceSerialize(t *testing.T) {
	ctx := context.Background()
	client, _, work, bare := newLockPriorityFixture(t)
	baseHead := remoteHead(t, bare)

	type takeOutcome struct {
		id     string
		result git.LockResult
		err    error
	}
	outcomes := make(chan takeOutcome, 2)
	for _, id := range []string{"lock-a", "lock-b"} {
		go func(id string) {
			result, err := client.TakeLock(ctx, "tasks/locked.md", lockTestRequest(id))
			outcomes <- takeOutcome{id: id, result: result, err: err}
		}(id)
	}

	var winner takeOutcome
	var heldErr *git.LockHeldError
	successes := 0
	for i := 0; i < 2; i++ {
		select {
		case outcome := <-outcomes:
			if outcome.err == nil {
				successes++
				winner = outcome
				continue
			}
			var held *git.LockHeldError
			if !errors.As(outcome.err, &held) {
				t.Fatalf("take %s: expected *LockHeldError, got %v", outcome.id, outcome.err)
			}
			heldErr = held
		case <-time.After(30 * time.Second):
			t.Fatal("timed out waiting for concurrent takes")
		}
	}
	if successes != 1 || heldErr == nil {
		t.Fatalf(
			"want exactly one success and one LockHeldError, got successes=%d held=%v",
			successes,
			heldErr,
		)
	}
	loserID := "lock-a"
	if winner.id == "lock-a" {
		loserID = "lock-b"
	}
	if heldErr.LockID != winner.id {
		t.Fatalf("held error names lock %q, want winner %q", heldErr.LockID, winner.id)
	}

	finalHead := remoteHead(t, bare)
	if finalHead != winner.result.HeadSHA {
		t.Fatalf("remote head = %s, want winner commit %s", finalHead, winner.result.HeadSHA)
	}
	if parent := strings.TrimSpace(mustGit(t, bare, "rev-parse", finalHead+"^")); parent != baseHead {
		t.Fatalf("winning lock commit parent = %s, want base %s", parent, baseHead)
	}
	content := mustGit(t, bare, "show", "main:tasks/locked.md")
	if !strings.Contains(content, `lock_id: "`+winner.id+`"`) {
		t.Fatalf("winner lock fields missing:\n%s", content)
	}
	if strings.Contains(content, loserID) {
		t.Fatalf("loser lock id %q reached the remote:\n%s", loserID, content)
	}
	if got := countCommitsWithSubject(
		t, bare, "main", "git-rest: lock tasks/locked.md",
	); got != 1 {
		t.Fatalf("remote carries %d lock commits, want 1", got)
	}
	if got := strings.TrimSpace(mustGit(t, work, "rev-parse", "main")); got != baseHead {
		t.Fatalf("local branch moved: got %s want %s", got, baseHead)
	}
}
