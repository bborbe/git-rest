// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package git_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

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
	t ginkgoTestT,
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
func newLockPriorityPeer(t ginkgoTestT, bare string) (string, git.Git) {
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

func isAncestor(t ginkgoTestT, repo, ancestor, descendant string) bool {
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

func commitChangedPaths(t ginkgoTestT, repo, commit string) []string {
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

func countCommitsWithSubject(t ginkgoTestT, repo, rev, subject string) int {
	t.Helper()
	count := 0
	for _, line := range strings.Split(mustGit(t, repo, "log", "--format=%s", rev), "\n") {
		if strings.TrimSpace(line) == subject {
			count++
		}
	}
	return count
}

// lockPriorityPendingCount returns the most recent pending-write count the
// metrics fake recorded, or 0 when none was recorded.
func lockPriorityPendingCount(fake *mocks.FakeMetrics) int {
	n := fake.SetWritePendingCallCount()
	if n == 0 {
		return 0
	}
	return fake.SetWritePendingArgsForCall(n - 1)
}

// lockPriorityBlockingPreReceiveHook installs a pre-receive hook that touches
// marker and blocks until the test creates release (or 30 s), so a Pull stays
// inside its push while the test queues a TakeLock deterministically.
func lockPriorityBlockingPreReceiveHook(t ginkgoTestT, bare string) (marker, release string) {
	t.Helper()
	marker = filepath.Join(bare, "blocking-claim-hook.marker")
	release = filepath.Join(bare, "blocking-claim-hook.release")
	hooksDir := filepath.Join(bare, "hooks")
	if err := os.MkdirAll(hooksDir, 0o750); err != nil {
		t.Fatalf("mkdir hooks: %v", err)
	}
	hook := "#!/bin/sh\n" +
		"touch " + shellQuote(marker) + "\n" +
		"i=0\n" +
		"while [ ! -f " + shellQuote(release) + " ] && [ \"$i\" -lt 300 ]; do\n" +
		"  sleep 0.1\n" +
		"  i=$((i+1))\n" +
		"done\n" +
		"exit 0\n"
	if err := os.WriteFile(filepath.Join(hooksDir, "pre-receive"), []byte(hook), 0o755); err != nil {
		t.Fatalf("write pre-receive: %v", err)
	}
	mustGit(t, bare, "config", "core.hooksPath", "hooks")
	return marker, release
}

var _ = Describe("Lock priority", func() {
	// covers AC9 (a lock commit is never batched into the coalesced
	// pending-write flush) and the AC15 overlap (an ordinary write still lands
	// later, merging with the lock commit while keeping the remote's lock fields
	// verbatim).
	It("is not batched with an ordinary write", func() {
		ctx := context.Background()
		t := GinkgoT()
		client, fake, _, bare := newLockPriorityFixture(t, lockPriorityLongCoalesce())
		baseHead := remoteHead(t, bare)

		Expect(client.WriteFile(
			ctx, "tasks/ordinary.md", []byte(priorityOrdinaryUpdated),
		)).To(Succeed(), "write ordinary task")
		Expect(lockPriorityPendingCount(fake)).To(
			Equal(1), "pending count after write = %d, want 1", lockPriorityPendingCount(fake),
		)

		result, err := client.TakeLock(ctx, "tasks/locked.md", lockTestRequest("lock-1"))
		Expect(err).NotTo(HaveOccurred(), "TakeLock")
		Expect(result.HeadSHA).NotTo(
			Equal(baseHead), "TakeLock did not advance the remote head from %s", baseHead,
		)

		lockHead := remoteHead(t, bare)
		Expect(lockHead).To(
			Equal(
				result.HeadSHA,
			), "remote head = %s, want lock commit %s", lockHead, result.HeadSHA,
		)
		parent := strings.TrimSpace(mustGit(t, bare, "rev-parse", lockHead+"^"))
		Expect(parent).To(
			Equal(baseHead), "lock commit parent = %s, want pre-lock head %s", parent, baseHead,
		)
		Expect(mustGit(t, bare, "show", "main:tasks/ordinary.md")).To(
			Equal(priorityOrdinarySeed),
			"ordinary write reached the remote with the lock commit",
		)
		Expect(lockPriorityPendingCount(fake)).To(
			Equal(1),
			"pending count after TakeLock = %d, want 1 (lock must not flush or absorb it)",
			lockPriorityPendingCount(fake),
		)
		lockFiles := commitChangedPaths(t, bare, lockHead)
		Expect(len(lockFiles) == 1 && lockFiles[0] == "tasks/locked.md").To(
			BeTrue(), "lock commit changed %v, want only tasks/locked.md", lockFiles,
		)

		Expect(client.FlushPending(ctx)).To(Succeed(), "FlushPending")
		finalHead := remoteHead(t, bare)
		Expect(isAncestor(t, bare, lockHead, finalHead)).To(
			BeTrue(), "lock commit %s is not an ancestor of final remote head %s", lockHead, finalHead,
		)
		Expect(mustGit(t, bare, "show", "main:tasks/ordinary.md")).To(
			Equal(priorityOrdinaryUpdated), "ordinary write missing from remote after flush",
		)
		Expect(mustGit(t, bare, "show", "main:tasks/locked.md")).To(
			ContainSubstring(`lock_id: "lock-1"`), "lock fields lost after flush merge",
		)

		// No non-merge commit carries both a lock_ change and the ordinary change:
		// the lock commit touches only the locked task, the flush commit only the
		// ordinary task.
		commits := strings.Fields(
			mustGit(t, bare, "rev-list", "--no-merges", baseHead+".."+finalHead),
		)
		Expect(commits).To(
			HaveLen(2), "want 2 non-merge commits between base and final, got %v", commits,
		)
		var flushCommit string
		for _, commit := range commits {
			files := commitChangedPaths(t, bare, commit)
			touchesOrdinary := containsPath(files, "tasks/ordinary.md")
			touchesLocked := containsPath(files, "tasks/locked.md")
			if commit == lockHead {
				Expect(touchesOrdinary || !touchesLocked).To(
					BeFalse(), "lock commit %s changed %v", commit, files,
				)
				continue
			}
			flushCommit = commit
			Expect(touchesLocked || !touchesOrdinary).To(
				BeFalse(), "ordinary flush commit %s changed %v", commit, files,
			)
		}
		Expect(flushCommit).NotTo(BeEmpty(), "no ordinary flush commit found")
		Expect(isAncestor(t, bare, flushCommit, lockHead)).To(
			BeFalse(), "ordinary flush commit %s is an ancestor of lock commit %s", flushCommit, lockHead,
		)
	})

	// covers AC9's second half: a lock request arriving while an ordinary-write
	// flush waits for the repository mutex is served first, and the lock take
	// does not wait for the coalesce window.
	//
	// Discrimination proof (2026-12-24):
	//   - Temporarily routing TakeLock through the plain FIFO lane (the priority
	//     helper returned false, g.mu.Lock(ctx)) made this spec fail with
	//     "TakeLock did not register as a priority waiter" (the priority-waiter
	//     assertion below).
	//   - Restoring the priority lane made it pass.
	//     "ok github.com/bborbe/git-rest/pkg/git 0.678s"
	It("is served before a queued ordinary flush", func() {
		ctx := context.Background()
		t := GinkgoT()
		client, _, _, bare := newLockPriorityFixture(t, lockPriorityLongCoalesce())
		Expect(client.WriteFile(
			ctx, "tasks/ordinary.md", []byte(priorityOrdinaryUpdated),
		)).To(Succeed(), "write ordinary task")
		preLockHead := remoteHead(t, bare)

		release := git.HoldRepoLockForTest(client)
		released := false
		releaseOnce := func() {
			if !released {
				released = true
				release()
			}
		}
		DeferCleanup(releaseOnce)
		flushDone := make(chan error, 1)
		go func() {
			flushDone <- client.FlushPending(ctx)
		}()
		Eventually(func() int {
			ordinary, _ := git.RepoMutexWaitersForTest(client)
			return ordinary
		}, 5*time.Second, 10*time.Millisecond).Should(
			BeNumerically(">=", 1),
			"FlushPending did not register as an ordinary waiter",
		)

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
		Eventually(func() int {
			_, priority := git.RepoMutexWaitersForTest(client)
			return priority
		}, 5*time.Second, 10*time.Millisecond).Should(
			BeNumerically(">=", 1),
			"TakeLock did not register as a priority waiter",
		)
		releaseOnce()

		var take takeOutcome
		select {
		case take = <-takeDone:
		case <-time.After(30 * time.Second):
			Fail("timed out waiting for TakeLock")
		}
		elapsed := time.Since(takeStart)
		Expect(take.err).NotTo(HaveOccurred(), "TakeLock")
		Expect(elapsed).To(
			BeNumerically("<", 10*time.Minute),
			"TakeLock took %s; it waited for the coalesce window", elapsed,
		)
		Expect(elapsed).To(
			BeNumerically("<", 2*time.Minute),
			"TakeLock took %s; unexpectedly slow", elapsed,
		)
		select {
		case err := <-flushDone:
			Expect(err).NotTo(HaveOccurred(), "FlushPending")
		case <-time.After(30 * time.Second):
			Fail("timed out waiting for FlushPending")
		}

		lockHead := take.result.HeadSHA
		parent := strings.TrimSpace(mustGit(t, bare, "rev-parse", lockHead+"^"))
		Expect(parent).To(
			Equal(preLockHead),
			"lock commit parent = %s, want pre-lock head %s (lock waited behind the ordinary flush)",
			parent,
			preLockHead,
		)
		finalHead := remoteHead(t, bare)
		Expect(isAncestor(t, bare, lockHead, finalHead)).To(
			BeTrue(), "lock commit %s not reachable from final remote head %s", lockHead, finalHead,
		)
		Expect(mustGit(t, bare, "show", "main:tasks/ordinary.md")).To(
			Equal(priorityOrdinaryUpdated), "ordinary write missing from remote",
		)
		Expect(mustGit(t, bare, "show", "main:tasks/locked.md")).To(
			ContainSubstring(`lock_id: "lock-1"`), "lock fields missing from remote",
		)

		var ordinaryCommit string
		for _, commit := range strings.Fields(
			mustGit(t, bare, "rev-list", "--no-merges", preLockHead+".."+finalHead),
		) {
			if containsPath(commitChangedPaths(t, bare, commit), "tasks/ordinary.md") {
				ordinaryCommit = commit
			}
		}
		Expect(ordinaryCommit).NotTo(BeEmpty(), "ordinary write commit not found")
		Expect(isAncestor(t, bare, ordinaryCommit, lockHead)).To(
			BeFalse(),
			"ordinary write commit %s is an ancestor of lock commit %s",
			ordinaryCommit,
			lockHead,
		)
		Expect(isAncestor(t, bare, ordinaryCommit, finalHead)).To(
			BeTrue(),
			"ordinary write commit %s not reachable from final remote head %s",
			ordinaryCommit,
			finalHead,
		)
	})

	// covers the failure mode "Two lock requests in the same instance" and "Lock
	// request while a pull/merge runs": a lock take blocked on the repository
	// mutex re-fetches and re-checks against the new head once it acquires it,
	// and the ordinary merge never combines two lock states.
	It("waits for the repository mutex then rechecks", func() {
		ctx := context.Background()
		t := GinkgoT()
		client, _, work, bare := newLockPriorityFixture(t)
		baseHead := remoteHead(t, bare)

		_, peer := newLockPriorityPeer(t, bare)
		peerResult, err := peer.TakeLock(ctx, "tasks/locked.md", lockTestRequest("competing"))
		Expect(err).NotTo(HaveOccurred(), "peer TakeLock")
		competingHead := remoteHead(t, bare)
		Expect(competingHead).To(
			Equal(peerResult.HeadSHA),
			"remote head = %s, want competing lock %s", competingHead, peerResult.HeadSHA,
		)

		type takeOutcome struct {
			result git.LockResult
			err    error
		}
		release := git.HoldRepoLockForTest(client)
		released := false
		releaseOnce := func() {
			if !released {
				released = true
				release()
			}
		}
		DeferCleanup(releaseOnce)
		done := make(chan takeOutcome, 1)
		go func() {
			result, err := client.TakeLock(ctx, "tasks/locked.md", lockTestRequest("loser"))
			done <- takeOutcome{result: result, err: err}
		}()
		Eventually(func() int {
			_, priority := git.RepoMutexWaitersForTest(client)
			return priority
		}, 5*time.Second, 10*time.Millisecond).Should(
			BeNumerically(">=", 1),
			"TakeLock did not queue on the repository mutex",
		)
		select {
		case outcome := <-done:
			releaseOnce()
			Fail(fmt.Sprintf(
				"TakeLock returned while the repository mutex was held: %+v", outcome,
			))
		default:
		}
		releaseOnce()

		var outcome takeOutcome
		select {
		case outcome = <-done:
		case <-time.After(30 * time.Second):
			Fail("timed out waiting for TakeLock")
		}
		var held *git.LockHeldError
		Expect(errors.As(outcome.err, &held)).To(
			BeTrue(), "expected *LockHeldError, got %v", outcome.err,
		)
		Expect(held.LockID).To(
			Equal("competing"), "blocking lock_id = %q, want competing", held.LockID,
		)
		gotHead := remoteHead(t, bare)
		Expect(gotHead).To(
			Equal(competingHead),
			"remote head moved after losing take: %s, want %s", gotHead, competingHead,
		)
		Expect(mustGit(t, bare, "show", "main:tasks/locked.md")).To(
			ContainSubstring(`lock_id: "competing"`), "competing lock fields missing from remote",
		)
		localHead := strings.TrimSpace(mustGit(t, work, "rev-parse", "main"))
		Expect(localHead).To(
			Equal(
				baseHead,
			), "local branch moved after losing take: got %s want %s", localHead, baseHead,
		)

		// Part 2: a slow Pull merges a competing lock commit; while its
		// merge-and-push is parked the repository mutex is free, so a take
		// arriving then does not queue behind the pull: it acquires the mutex,
		// fetches the served branch and resolves against the remote head, still
		// returning *LockHeldError because the remote carries the live competing
		// lock. The ordinary merge never combines two lock states.
		client2, _, work2, bare2 := newLockPriorityFixture(t)
		Expect(os.WriteFile(
			filepath.Join(work2, "local-ahead.md"), []byte("ahead\n"), 0600,
		)).To(Succeed(), "write local ahead file")
		mustGit(t, work2, "add", "local-ahead.md")
		mustGit(t, work2, "commit", "-m", "local ordinary commit")

		_, peer2 := newLockPriorityPeer(t, bare2)
		_, err = peer2.TakeLock(
			ctx,
			"tasks/locked.md",
			lockTestRequest("competing-pull"),
		)
		Expect(err).NotTo(HaveOccurred(), "peer2 TakeLock")

		hookMarker, hookRelease := lockPriorityBlockingPreReceiveHook(t, bare2)
		pullDone := make(chan error, 1)
		go func() {
			pullDone <- client2.Pull(ctx)
		}()
		Eventually(func() bool {
			_, err := os.Stat(hookMarker)
			return err == nil
		}, 10*time.Second, 10*time.Millisecond).Should(
			BeTrue(), "blocking hook marker did not appear",
		)

		// The pull releases the repository mutex before its merge-and-push, so
		// a take arriving while the push is parked does not queue behind the
		// pull: it acquires the mutex, fetches the served branch and resolves
		// against the remote head, still returning *LockHeldError because the
		// remote carries the live competing lock.
		takeDone2 := make(chan takeOutcome, 1)
		go func() {
			result, err := client2.TakeLock(ctx, "tasks/locked.md", lockTestRequest("loser-pull"))
			takeDone2 <- takeOutcome{result: result, err: err}
		}()
		var outcome2 takeOutcome
		select {
		case outcome2 = <-takeDone2:
		case <-time.After(10 * time.Second):
			Fail("TakeLock did not complete while the pull push was parked")
		}
		_, priorityWaiters := git.RepoMutexWaitersForTest(client2)
		Expect(priorityWaiters).To(
			Equal(0), "TakeLock queued as a priority waiter behind the parked pull",
		)
		var held2 *git.LockHeldError
		Expect(errors.As(outcome2.err, &held2)).To(
			BeTrue(), "expected *LockHeldError after merge, got %v", outcome2.err,
		)
		Expect(held2.LockID).To(
			Equal("competing-pull"), "blocking lock_id = %q, want competing-pull", held2.LockID,
		)
		Expect(
			os.WriteFile(hookRelease, []byte("go\n"), 0o600),
		).To(Succeed(), "release blocking hook")
		select {
		case err := <-pullDone:
			Expect(err).NotTo(HaveOccurred(), "Pull")
		case <-time.After(30 * time.Second):
			Fail("timed out waiting for Pull")
		}

		finalHead := remoteHead(t, bare2)
		parents := strings.Fields(mustGit(t, bare2, "rev-list", "--parents", "-n", "1", finalHead))
		Expect(parents).To(
			HaveLen(3), "expected merge commit with 2 parents, got %v", parents,
		)
		originMain := strings.TrimSpace(
			mustGit(t, work2, "rev-parse", "refs/remotes/origin/main"),
		)
		Expect(originMain).To(
			Equal(finalHead),
			"lock take did not re-fetch the merged head: origin/main = %s, want %s",
			originMain,
			finalHead,
		)
		lockedContent := mustGit(t, bare2, "show", "main:tasks/locked.md")
		Expect(
			strings.Count(lockedContent, "lock_id:") == 1 &&
				strings.Contains(lockedContent, `lock_id: "competing-pull"`) &&
				!strings.Contains(lockedContent, "loser-pull"),
		).To(BeTrue(), "merged task file carries combined or losing lock state:\n%s", lockedContent)
		lockCommits := countCommitsWithSubject(t, bare2, "main", "git-rest: lock tasks/locked.md")
		Expect(lockCommits).To(
			Equal(1), "remote carries %d lock commits, want 1 (no losing commit)", lockCommits,
		)
	})

	// covers the same-instance race: two concurrent takes serialize on the
	// repository mutex, exactly one wins, and the loser leaves no commit.
	It("serializes two takes in one instance", func() {
		ctx := context.Background()
		t := GinkgoT()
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
				Expect(errors.As(outcome.err, &held)).To(
					BeTrue(), "take %s: expected *LockHeldError, got %v", outcome.id, outcome.err,
				)
				heldErr = held
			case <-time.After(30 * time.Second):
				Fail("timed out waiting for concurrent takes")
			}
		}
		Expect(successes == 1 && heldErr != nil).To(
			BeTrue(),
			"want exactly one success and one LockHeldError, got successes=%d held=%v",
			successes,
			heldErr,
		)
		loserID := "lock-a"
		if winner.id == "lock-a" {
			loserID = "lock-b"
		}
		Expect(heldErr.LockID).To(
			Equal(winner.id), "held error names lock %q, want winner %q", heldErr.LockID, winner.id,
		)

		finalHead := remoteHead(t, bare)
		Expect(finalHead).To(
			Equal(winner.result.HeadSHA),
			"remote head = %s, want winner commit %s", finalHead, winner.result.HeadSHA,
		)
		parent := strings.TrimSpace(mustGit(t, bare, "rev-parse", finalHead+"^"))
		Expect(parent).To(
			Equal(baseHead), "winning lock commit parent = %s, want base %s", parent, baseHead,
		)
		content := mustGit(t, bare, "show", "main:tasks/locked.md")
		Expect(content).To(
			ContainSubstring(`lock_id: "`+winner.id+`"`), "winner lock fields missing",
		)
		Expect(content).NotTo(
			ContainSubstring(loserID), "loser lock id %q reached the remote", loserID,
		)
		lockCommits := countCommitsWithSubject(t, bare, "main", "git-rest: lock tasks/locked.md")
		Expect(lockCommits).To(
			Equal(1), "remote carries %d lock commits, want 1", lockCommits,
		)
		localHead := strings.TrimSpace(mustGit(t, work, "rev-parse", "main"))
		Expect(localHead).To(
			Equal(baseHead), "local branch moved: got %s want %s", localHead, baseHead,
		)
	})
})
