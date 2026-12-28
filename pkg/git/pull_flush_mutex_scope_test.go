// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package git_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bborbe/git-rest/mocks"
	"github.com/bborbe/git-rest/pkg/git"
)

// installBlockingNonLockPushHook installs a pre-receive hook on the bare origin
// that parks every push carrying a commit whose subject is not a lock or
// release commit. On each park it appends "parked" to count, touches marker,
// waits until release exists (bounded at 30 s), removes release and exits 0.
// Lock and release commits pass through immediately. A t.Cleanup writes release
// so a failed test never leaves the hook parked.
func installBlockingNonLockPushHook(t *testing.T, bare string) (marker, release, count string) {
	t.Helper()
	dir := t.TempDir()
	marker = filepath.Join(dir, "non-lock-push.marker")
	release = filepath.Join(dir, "non-lock-push.release")
	count = filepath.Join(dir, "non-lock-push.count")
	t.Cleanup(func() { _ = os.WriteFile(release, []byte("cleanup\n"), 0o600) })
	hooksDir := filepath.Join(bare, "hooks")
	if err := os.MkdirAll(hooksDir, 0o750); err != nil {
		t.Fatalf("mkdir hooks: %v", err)
	}
	hook := "#!/bin/sh\n" +
		"block=0\n" +
		"while read old new ref; do\n" +
		"  msg=$(git log -1 --format=%s \"$new\" 2>/dev/null)\n" +
		"  case \"$msg\" in\n" +
		"    'git-rest: lock '*|'git-rest: release '*) ;;\n" +
		"    *) block=1 ;;\n" +
		"  esac\n" +
		"done\n" +
		"if [ \"$block\" = \"1\" ]; then\n" +
		"  echo parked >> " + shellQuote(count) + "\n" +
		"  touch " + shellQuote(marker) + "\n" +
		"  i=0\n" +
		"  while [ ! -f " + shellQuote(release) + " ] && [ \"$i\" -lt 300 ]; do\n" +
		"    sleep 0.1\n" +
		"    i=$((i+1))\n" +
		"  done\n" +
		"  rm -f " + shellQuote(release) + "\n" +
		"fi\n" +
		"exit 0\n"
	if err := os.WriteFile(filepath.Join(hooksDir, "pre-receive"), []byte(hook), 0o750); err != nil {
		t.Fatalf("write pre-receive hook: %v", err)
	}
	mustGit(t, bare, "config", "core.hooksPath", "hooks")
	return marker, release, count
}

// installBlockingPreMergeCommitHook installs a pre-merge-commit hook in the
// work clone that touches marker and waits until release exists (bounded at
// 30 s), then exits 0. It pins core.hooksPath to the clone's .git/hooks
// directory so a global hooksPath cannot bypass it.
func installBlockingPreMergeCommitHook(t *testing.T, work string) (marker, release string) {
	t.Helper()
	dir := t.TempDir()
	marker = filepath.Join(dir, "pre-merge.marker")
	release = filepath.Join(dir, "pre-merge.release")
	t.Cleanup(func() { _ = os.WriteFile(release, []byte("cleanup\n"), 0o600) })
	hooksDir := filepath.Join(work, ".git", "hooks")
	if err := os.MkdirAll(hooksDir, 0o750); err != nil {
		t.Fatalf("mkdir work hooks: %v", err)
	}
	hook := "#!/bin/sh\n" +
		"touch " + shellQuote(marker) + "\n" +
		"i=0\n" +
		"while [ ! -f " + shellQuote(release) + " ] && [ \"$i\" -lt 300 ]; do\n" +
		"  sleep 0.1\n" +
		"  i=$((i+1))\n" +
		"done\n" +
		"exit 0\n"
	if err := os.WriteFile(
		filepath.Join(hooksDir, "pre-merge-commit"), []byte(hook), 0o750,
	); err != nil {
		t.Fatalf("write pre-merge-commit hook: %v", err)
	}
	mustGit(t, work, "config", "core.hooksPath", hooksDir)
	return marker, release
}

// parkCount returns how many times the non-lock hook has parked a push.
func parkCount(t *testing.T, count string) int {
	t.Helper()
	data, err := os.ReadFile(count)
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatalf("read park count: %v", err)
	}
	return strings.Count(string(data), "parked")
}

// commitFile writes content to path in repo, stages it and commits it.
func commitFile(t *testing.T, repo, path, content, message string) {
	t.Helper()
	full := filepath.Join(repo, path)
	if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	mustGit(t, repo, "add", path)
	mustGit(t, repo, "commit", "-m", message)
}

// flushPendingLogLines returns the slog lines recording a completed flush.
func flushPendingLogLines(logs string) []string {
	var lines []string
	for _, line := range strings.Split(logs, "\n") {
		if strings.Contains(line, "git-rest: flushed pending writes") {
			lines = append(lines, line)
		}
	}
	return lines
}

// assertRepoMutexFree fails unless the repository mutex can be acquired within
// timeout while a push is parked. The caller must have an empty pending set
// (FlushPending acquires the mutex and returns immediately).
func assertRepoMutexFree(t *testing.T, client git.Git, timeout time.Duration) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	if err := client.FlushPending(ctx); err != nil {
		t.Fatalf("repository mutex not acquirable while the push was parked: %v", err)
	}
}

// TestPullMergeAndPushReleasesRepositoryMutexBeforePush covers AC1 (the incident
// path, "merged diverged history"): a diverged pull merges and pushes, and the
// repository mutex is free while that push is parked.
//
// On 621e7629 (v0.51.3) assertRepoMutexFree times out because the pull holds
// the mutex across its merge-and-push; it passes after this change.
func TestPullMergeAndPushReleasesRepositoryMutexBeforePush(t *testing.T) {
	ctx := context.Background()
	client, _, work, bare := newLockPriorityFixture(t)
	commitFile(t, work, "local.txt", "local\n", "local change")

	peer, _ := newLockPriorityPeer(t, bare)
	commitFile(t, peer, "peer.txt", "peer\n", "peer change")
	mustGit(t, peer, "push", "origin", "main")

	marker, release, _ := installBlockingNonLockPushHook(t, bare)
	pullDone := make(chan error, 1)
	go func() {
		pullDone <- client.Pull(ctx)
	}()
	waitForFile(t, marker, 10*time.Second)

	assertRepoMutexFree(t, client, 2*time.Second)

	if err := os.WriteFile(release, []byte("go\n"), 0o600); err != nil {
		t.Fatalf("release blocking hook: %v", err)
	}
	select {
	case err := <-pullDone:
		if err != nil {
			t.Fatalf("Pull: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("timed out waiting for Pull")
	}

	parents := strings.Fields(mustGit(t, bare, "rev-list", "--parents", "-n", "1", "main"))
	if len(parents) != 3 {
		t.Fatalf("expected merge commit with 2 parents, got %v", parents)
	}
	if got := mustGit(t, bare, "show", "main:local.txt"); !strings.Contains(got, "local") {
		t.Fatalf("local.txt missing from origin:\n%s", got)
	}
	if got := mustGit(t, bare, "show", "main:peer.txt"); !strings.Contains(got, "peer") {
		t.Fatalf("peer.txt missing from origin:\n%s", got)
	}
}

// TestPullPushReleasesRepositoryMutexBeforePush covers AC1 (local ahead, origin
// unchanged): the pull's local-ahead push runs without the repository mutex.
//
// On 621e7629 (v0.51.3) assertRepoMutexFree times out because the pull holds
// the mutex across its push; it passes after this change.
func TestPullPushReleasesRepositoryMutexBeforePush(t *testing.T) {
	ctx := context.Background()
	client, _, work, bare := newLockPriorityFixture(t)
	commitFile(t, work, "local.txt", "local\n", "local change")

	marker, release, _ := installBlockingNonLockPushHook(t, bare)
	pullDone := make(chan error, 1)
	go func() {
		pullDone <- client.Pull(ctx)
	}()
	waitForFile(t, marker, 10*time.Second)

	assertRepoMutexFree(t, client, 2*time.Second)

	if err := os.WriteFile(release, []byte("go\n"), 0o600); err != nil {
		t.Fatalf("release blocking hook: %v", err)
	}
	select {
	case err := <-pullDone:
		if err != nil {
			t.Fatalf("Pull: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("timed out waiting for Pull")
	}

	localHead := strings.TrimSpace(mustGit(t, work, "rev-parse", "HEAD"))
	if got := remoteHead(t, bare); got != localHead {
		t.Fatalf("remote head = %s, want local head %s", got, localHead)
	}
}

// TestPullResolvedConflictPushReleasesRepositoryMutexBeforePush covers AC1
// (resolved-conflict push): the push after a resolver-resolved merge runs
// without the repository mutex.
//
// On 621e7629 (v0.51.3) assertRepoMutexFree times out because the pull holds
// the mutex across its push; it passes after this change.
func TestPullResolvedConflictPushReleasesRepositoryMutexBeforePush(t *testing.T) {
	ctx := context.Background()
	client, _, work, bare := newLockPriorityFixture(t)
	commitFile(t, work, "tasks/ordinary.md", "LOCAL\n", "local edit")

	peer, _ := newLockPriorityPeer(t, bare)
	commitFile(t, peer, "tasks/ordinary.md", "REMOTE\n", "remote edit")
	mustGit(t, peer, "push", "origin", "main")

	marker, release, _ := installBlockingNonLockPushHook(t, bare)
	pullDone := make(chan error, 1)
	go func() {
		pullDone <- client.Pull(ctx)
	}()
	waitForFile(t, marker, 10*time.Second)

	assertRepoMutexFree(t, client, 2*time.Second)

	if err := os.WriteFile(release, []byte("go\n"), 0o600); err != nil {
		t.Fatalf("release blocking hook: %v", err)
	}
	select {
	case err := <-pullDone:
		if err != nil {
			t.Fatalf("Pull: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("timed out waiting for Pull")
	}

	parents := strings.Fields(mustGit(t, bare, "rev-list", "--parents", "-n", "1", "main"))
	if len(parents) != 3 {
		t.Fatalf("expected merge commit with 2 parents, got %v", parents)
	}
	content := mustGit(t, bare, "show", "main:tasks/ordinary.md")
	if !strings.Contains(content, "<<<<<<<") || !strings.Contains(content, ">>>>>>>") {
		t.Fatalf("resolved merge did not stage the conflicted content:\n%s", content)
	}
}

// TestPullRescuePushReleasesRepositoryMutexBeforePush covers AC1 (dirty-tree
// rescue push): the rescue branch push runs without the repository mutex, and
// after it lands the working tree is reset to the upstream state.
//
// TestPullRescuePushHoldsRepositoryMutexAndKeepsConcurrentWrite covers the
// rescue write-loss window: the rescue push runs with the repository mutex
// held, so a write arriving while it is parked waits for the rescue reset and
// lands afterwards instead of being staged and wiped by reset --hard/clean -fd.
func TestPullRescuePushHoldsRepositoryMutexAndKeepsConcurrentWrite(t *testing.T) {
	ctx := context.Background()
	client, _, work, bare := newLockPriorityFixture(t, lockPriorityLongCoalesce())
	if err := os.WriteFile(
		filepath.Join(work, "tasks", "ordinary.md"), []byte("DIRTY LOCAL EDIT\n"), 0o600,
	); err != nil {
		t.Fatalf("write dirty working tree: %v", err)
	}

	peer, _ := newLockPriorityPeer(t, bare)
	commitFile(t, peer, "tasks/ordinary.md", "REMOTE EDIT\n", "remote edit")
	mustGit(t, peer, "push", "origin", "main")

	marker, release, count := installBlockingNonLockPushHook(t, bare)
	pullDone := make(chan error, 1)
	go func() {
		pullDone <- client.Pull(ctx)
	}()
	waitForFile(t, marker, 10*time.Second)

	writeDone := make(chan error, 1)
	go func() {
		writeDone <- client.WriteFile(ctx, "tasks/written.md", []byte("KEEP\n"))
	}()
	select {
	case err := <-writeDone:
		t.Fatalf("WriteFile returned while the rescue push was parked: %v", err)
	case <-time.After(300 * time.Millisecond):
	}

	if err := os.WriteFile(release, []byte("go\n"), 0o600); err != nil {
		t.Fatalf("release blocking hook: %v", err)
	}
	if err := waitErr(t, pullDone, 30*time.Second, "Pull"); err != nil {
		t.Fatalf("Pull: %v", err)
	}
	if err := waitErr(t, writeDone, 30*time.Second, "WriteFile"); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	rescueRefs := strings.TrimSpace(
		mustGit(t, bare, "for-each-ref", "--format=%(refname)", "refs/heads/rescue/"),
	)
	if rescueRefs == "" {
		t.Fatal("rescue branch did not reach origin")
	}
	if status := strings.TrimSpace(mustGit(t, work, "status", "--porcelain")); status == "" {
		t.Fatal("pending write was not staged after the rescue")
	}

	flushDone := make(chan error, 1)
	go func() {
		flushDone <- client.FlushPending(ctx)
	}()
	if !waitFor(t, 10*time.Second, func() bool { return parkCount(t, count) >= 2 }) {
		t.Fatal("flush push did not park")
	}
	if err := os.WriteFile(release, []byte("go\n"), 0o600); err != nil {
		t.Fatalf("release blocking hook: %v", err)
	}
	if err := waitErr(t, flushDone, 30*time.Second, "FlushPending"); err != nil {
		t.Fatalf("FlushPending: %v", err)
	}

	if got := mustGit(t, bare, "show", "main:tasks/written.md"); !strings.Contains(got, "KEEP") {
		t.Fatalf("acknowledged write missing from origin main:\n%s", got)
	}
}

// waitErr waits for ch to deliver an error and fails the test on timeout.
func waitErr(t *testing.T, ch <-chan error, timeout time.Duration, what string) error {
	t.Helper()
	select {
	case err := <-ch:
		return err
	case <-time.After(timeout):
		t.Fatalf("timed out waiting for %s", what)
		return nil
	}
}

// TestFlushPushRetryKeepsPendingWrite covers the retry-merge write-loss gap: a
// write staged while the flush push is in flight is committed before the
// retry's fetch-and-merge, so a rejected push whose merge conflicts cannot send
// the acknowledged write to a rescue branch and reset it away.
func TestFlushPushRetryKeepsPendingWrite(t *testing.T) {
	ctx := context.Background()
	client, _, work, bare := newLockPriorityFixture(t, lockPriorityLongCoalesce())
	if err := client.WriteFile(ctx, "tasks/ordinary.md", []byte(priorityOrdinaryUpdated)); err != nil {
		t.Fatalf("first write: %v", err)
	}

	marker, release, _ := installBlockingNonLockPushHook(t, bare)
	flushDone := make(chan error, 1)
	go func() {
		flushDone <- client.FlushPending(ctx)
	}()
	waitForFile(t, marker, 10*time.Second)

	if err := client.WriteFile(
		ctx, "tasks/ordinary.md", []byte(priorityOrdinaryUpdated+"second\n"),
	); err != nil {
		t.Fatalf("second write: %v", err)
	}

	peer, _ := newLockPriorityPeer(t, bare)
	commitFile(
		t,
		peer,
		"tasks/ordinary.md",
		priorityOrdinarySeed+"peer\n",
		"git-rest: lock peer change",
	)
	mustGit(t, peer, "push", "origin", "main")

	if err := os.WriteFile(release, []byte("go\n"), 0o600); err != nil {
		t.Fatalf("release blocking hook: %v", err)
	}
	select {
	case err := <-flushDone:
		if err == nil {
			t.Fatal("expected the flush to fail on the rejected push and conflicting retry merge")
		}
	case <-time.After(60 * time.Second):
		t.Fatal("timed out waiting for FlushPending")
	}

	if got := mustGit(t, work, "show", "HEAD:tasks/ordinary.md"); !strings.Contains(got, "second") {
		t.Fatalf("acknowledged write not committed locally:\n%s", got)
	}
	if refs := strings.TrimSpace(
		mustGit(t, bare, "for-each-ref", "--format=%(refname)", "refs/heads/rescue/"),
	); refs != "" {
		t.Fatalf("rescue branch created for a pending write: %s", refs)
	}
}

// TestPullWithRepeatedPendingWriteAndUntrackedFileSucceeds covers the "nothing
// staged" decision: a pending path written A -> B -> A leaves the index equal
// to HEAD while the entry is still pending, and a stray untracked file makes
// git's commit message differ from "nothing to commit". Pull must still succeed
// and reach the upstream head.
func TestPullWithRepeatedPendingWriteAndUntrackedFileSucceeds(t *testing.T) {
	ctx := context.Background()
	client, fake, work, bare := newLockPriorityFixture(t, lockPriorityLongCoalesce())
	if err := client.WriteFile(
		ctx, "tasks/ordinary.md", []byte(priorityOrdinaryUpdated),
	); err != nil {
		t.Fatalf("write A: %v", err)
	}
	if err := client.FlushPending(ctx); err != nil {
		t.Fatalf("flush A: %v", err)
	}
	if err := client.WriteFile(
		ctx, "tasks/ordinary.md", []byte(priorityOrdinaryUpdated+"\nB\n"),
	); err != nil {
		t.Fatalf("write B: %v", err)
	}
	if err := client.WriteFile(
		ctx, "tasks/ordinary.md", []byte(priorityOrdinaryUpdated),
	); err != nil {
		t.Fatalf("write A again: %v", err)
	}
	if err := os.WriteFile(filepath.Join(work, "stray.txt"), []byte("stray\n"), 0o600); err != nil {
		t.Fatalf("write untracked file: %v", err)
	}

	peer, _ := newLockPriorityPeer(t, bare)
	commitFile(t, peer, "peer.txt", "peer\n", "peer change")
	mustGit(t, peer, "push", "origin", "main")

	if err := client.Pull(ctx); err != nil {
		t.Fatalf("Pull: %v", err)
	}
	wantHead := strings.TrimSpace(mustGit(t, bare, "rev-parse", "main"))
	gotHead := strings.TrimSpace(mustGit(t, work, "rev-parse", "HEAD"))
	if gotHead != wantHead {
		t.Fatalf("local HEAD = %s, want upstream %s", gotHead, wantHead)
	}
	if got := lockPriorityPendingCount(fake); got != 0 {
		t.Fatalf("pending count after Pull = %d, want 0", got)
	}
}

// TestPullCommitsPendingWriteBeforeMerge covers the commit before the pull's
// merge: a write arriving during the pre-pull flush push is committed locally
// before the sync's merge, so the merge sees a clean tree and no rescue branch
// is created.
func TestPullCommitsPendingWriteBeforeMerge(t *testing.T) {
	ctx := context.Background()
	client, _, work, bare := newLockPriorityFixture(t, lockPriorityLongCoalesce())
	if err := client.WriteFile(
		ctx, "tasks/ordinary.md", []byte(priorityOrdinaryUpdated),
	); err != nil {
		t.Fatalf("first write: %v", err)
	}

	marker, release, count := installBlockingNonLockPushHook(t, bare)
	pullDone := make(chan error, 1)
	go func() {
		pullDone <- client.Pull(ctx)
	}()
	waitForFile(t, marker, 10*time.Second)

	if err := client.WriteFile(
		ctx, "tasks/ordinary.md", []byte(priorityOrdinaryUpdated+"\nsecond\n"),
	); err != nil {
		t.Fatalf("second write: %v", err)
	}

	peer, _ := newLockPriorityPeer(t, bare)
	commitFile(
		t, peer, "tasks/ordinary.md", priorityOrdinarySeed+"peer\n", "git-rest: lock peer change",
	)
	mustGit(t, peer, "push", "origin", "main")

	if err := os.WriteFile(release, []byte("go\n"), 0o600); err != nil {
		t.Fatalf("release blocking hook: %v", err)
	}
	if !waitFor(t, 20*time.Second, func() bool { return parkCount(t, count) >= 2 }) {
		t.Fatal("pull's merge push did not park")
	}
	if err := os.WriteFile(release, []byte("go\n"), 0o600); err != nil {
		t.Fatalf("release blocking hook: %v", err)
	}
	if err := waitErr(t, pullDone, 30*time.Second, "Pull"); err != nil {
		t.Fatalf("Pull: %v", err)
	}

	if got := mustGit(t, work, "show", "HEAD:tasks/ordinary.md"); !strings.Contains(got, "second") {
		t.Fatalf("pending write missing from local HEAD:\n%s", got)
	}
	if refs := strings.TrimSpace(
		mustGit(t, bare, "for-each-ref", "--format=%(refname)", "refs/heads/rescue/"),
	); refs != "" {
		t.Fatalf("rescue branch created for a pending write: %s", refs)
	}
}

// TestPushRetryMergeHoldsRepositoryMutexAndPushReleasesIt covers AC3: the
// retry's fetch-and-merge runs under the repository mutex while every push
// attempt runs without it.
//
// On 621e7629 (v0.51.3) the first assertRepoMutexFree times out because the
// pull holds the mutex across the first push; it passes after this change.
func TestPushRetryMergeHoldsRepositoryMutexAndPushReleasesIt(t *testing.T) {
	ctx := context.Background()
	client, _, work, bare := newLockPriorityFixture(t)
	commitFile(t, work, "local.txt", "local\n", "local change")

	peer, _ := newLockPriorityPeer(t, bare)
	commitFile(t, peer, "peer1.txt", "peer1\n", "peer1 change")
	mustGit(t, peer, "push", "origin", "main")

	marker, release, count := installBlockingNonLockPushHook(t, bare)
	pullDone := make(chan error, 1)
	go func() {
		pullDone <- client.Pull(ctx)
	}()
	waitForFile(t, marker, 10*time.Second)

	assertRepoMutexFree(t, client, 2*time.Second)

	mergeMarker, mergeRelease := installBlockingPreMergeCommitHook(t, work)

	// The origin hook parks every non-lock push, so the peer's advance uses a
	// lock-prefixed subject to pass through without parking while the first
	// pull push is still parked.
	commitFile(t, peer, "peer2.txt", "peer2\n", "git-rest: lock peer2")
	mustGit(t, peer, "push", "origin", "main")

	if err := os.WriteFile(release, []byte("go\n"), 0o600); err != nil {
		t.Fatalf("release blocking hook: %v", err)
	}
	waitForFile(t, mergeMarker, 10*time.Second)

	mergeCtx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	err := client.FlushPending(mergeCtx)
	cancel()
	if err == nil {
		t.Fatal("repository mutex was acquirable while the retry's fetch-and-merge was parked")
	}

	if err := os.WriteFile(mergeRelease, []byte("go\n"), 0o600); err != nil {
		t.Fatalf("release merge hook: %v", err)
	}
	if !waitFor(t, 10*time.Second, func() bool { return parkCount(t, count) >= 2 }) {
		t.Fatal("retried push did not park again")
	}

	assertRepoMutexFree(t, client, 2*time.Second)

	if err := os.WriteFile(release, []byte("go\n"), 0o600); err != nil {
		t.Fatalf("release blocking hook: %v", err)
	}
	select {
	case err := <-pullDone:
		if err != nil {
			t.Fatalf("Pull: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("timed out waiting for Pull")
	}

	parents := strings.Fields(mustGit(t, bare, "rev-list", "--parents", "-n", "1", "main"))
	if len(parents) != 3 {
		t.Fatalf("expected merge commit with 2 parents, got %v", parents)
	}
	for _, file := range []struct{ path, want string }{
		{"main:local.txt", "local"},
		{"main:peer1.txt", "peer1"},
		{"main:peer2.txt", "peer2"},
	} {
		if got := mustGit(t, bare, "show", file.path); !strings.Contains(got, file.want) {
			t.Fatalf("%s missing from origin:\n%s", file.path, got)
		}
	}
}

// TestFlushPushReleasesRepositoryMutexBeforePush covers AC2: the repository
// mutex is free while a flush push is parked in the origin's pre-receive hook.
//
// On 621e7629 (v0.51.3) the probe times out because FlushPending holds the
// repository mutex across its push; it passes after this change.
func TestFlushPushReleasesRepositoryMutexBeforePush(t *testing.T) {
	ctx := context.Background()
	client, fake, _, bare := newLockPriorityFixture(t, lockPriorityLongCoalesce())
	if err := client.WriteFile(
		ctx, "tasks/ordinary.md", []byte(priorityOrdinaryUpdated),
	); err != nil {
		t.Fatalf("write: %v", err)
	}
	if got := lockPriorityPendingCount(fake); got != 1 {
		t.Fatalf("pending count after write = %d, want 1", got)
	}
	marker, release, _ := installBlockingNonLockPushHook(t, bare)
	buf, restore := captureSlogLogs()
	defer restore()

	flushDone := make(chan error, 1)
	go func() {
		flushDone <- client.FlushPending(ctx)
	}()
	waitForFile(t, marker, 10*time.Second)

	acquired := make(chan func(), 1)
	go func() { acquired <- git.HoldRepoLockForTest(client) }()
	var releaseLock func()
	select {
	case releaseLock = <-acquired:
	case <-time.After(2 * time.Second):
	}
	if releaseLock == nil {
		// Release the hook so the parked flush finishes and the probe goroutine
		// drains before failing, rather than leaking a blocked waiter.
		_ = os.WriteFile(release, []byte("go\n"), 0o600)
		select {
		case releaseLock = <-acquired:
			releaseLock()
		case <-time.After(10 * time.Second):
		}
		select {
		case <-flushDone:
		case <-time.After(30 * time.Second):
		}
		t.Fatal("repository mutex was not acquirable while the flush push was parked")
	}
	releaseLock()

	if err := os.WriteFile(release, []byte("go\n"), 0o600); err != nil {
		t.Fatalf("release blocking hook: %v", err)
	}
	select {
	case err := <-flushDone:
		if err != nil {
			t.Fatalf("FlushPending: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("timed out waiting for FlushPending")
	}

	lines := flushPendingLogLines(buf.String())
	if len(lines) != 1 || !strings.Contains(lines[0], "push=ok") {
		t.Fatalf("want one flushed-pending-writes log with push=ok, logs:\n%s", buf.String())
	}
	if got := mustGit(t, bare, "show", "main:tasks/ordinary.md"); !strings.Contains(
		got,
		"updated",
	) {
		t.Fatalf("tasks/ordinary.md missing updated content on origin:\n%s", got)
	}
}

// TestFlushPushKeepsConcurrentWritePending covers AC4: a write arriving while a
// flush push is parked stages and stays pending for the next flush.
//
// On 621e7629 (v0.51.3) the write during the parked flush push blocks on the
// repository mutex and fails its deadline; after the fix it stages and stays
// pending for the next flush.
func TestFlushPushKeepsConcurrentWritePending(t *testing.T) {
	ctx := context.Background()
	client, fake, _, bare := newLockPriorityFixture(t, lockPriorityLongCoalesce())
	if err := client.WriteFile(
		ctx, "tasks/ordinary.md", []byte(priorityOrdinaryUpdated),
	); err != nil {
		t.Fatalf("write: %v", err)
	}
	marker, release, _ := installBlockingNonLockPushHook(t, bare)
	buf, restore := captureSlogLogs()
	defer restore()

	flushDone := make(chan error, 1)
	go func() {
		flushDone <- client.FlushPending(ctx)
	}()
	waitForFile(t, marker, 10*time.Second)

	writeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := client.WriteFile(
		writeCtx,
		"tasks/second.md",
		[]byte("---\ntitle: Second\nstatus: todo\nphase: execution\n---\n# Second\n\nsecond\n"),
	); err != nil {
		t.Fatalf("write during parked flush push: %v", err)
	}
	if got := lockPriorityPendingCount(fake); got != 2 {
		t.Fatalf("pending count after concurrent write = %d, want 2", got)
	}

	if err := os.WriteFile(release, []byte("go\n"), 0o600); err != nil {
		t.Fatalf("release blocking hook: %v", err)
	}
	select {
	case err := <-flushDone:
		if err != nil {
			t.Fatalf("first FlushPending: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("timed out waiting for first FlushPending")
	}

	assertFirstFlushExcludesConcurrentWrite(t, fake, bare, flushPendingLogLines(buf.String()))

	if err := os.Remove(filepath.Join(bare, "hooks", "pre-receive")); err != nil {
		t.Fatalf("remove blocking hook: %v", err)
	}
	if err := client.FlushPending(ctx); err != nil {
		t.Fatalf("second FlushPending: %v", err)
	}
	assertSecondFlushCarriesConcurrentWrite(t, fake, bare, flushPendingLogLines(buf.String()))
}

// assertFirstFlushExcludesConcurrentWrite checks the first flush committed and
// pushed only tasks/ordinary.md, leaving tasks/second.md pending.
func assertFirstFlushExcludesConcurrentWrite(
	t *testing.T,
	fake *mocks.FakeMetrics,
	bare string,
	lines []string,
) {
	t.Helper()
	if len(lines) != 1 {
		t.Fatalf("want exactly 1 flushed-pending-writes log, got %d", len(lines))
	}
	if !strings.Contains(lines[0], "paths=1") || !strings.Contains(lines[0], "push=ok") {
		t.Fatalf("first flush log = %q, want paths=1 and push=ok", lines[0])
	}
	if got := lockPriorityPendingCount(fake); got != 1 {
		t.Fatalf("pending count after first flush = %d, want 1 (tasks/second.md)", got)
	}
	firstHead := remoteHead(t, bare)
	changed := strings.Fields(mustGit(t, bare, "show", "--name-only", "--format=", firstHead))
	if len(changed) != 1 || changed[0] != "tasks/ordinary.md" {
		t.Fatalf("first flush commit changed %v, want [tasks/ordinary.md]", changed)
	}
}

// assertSecondFlushCarriesConcurrentWrite checks the second flush committed and
// pushed tasks/second.md and cleared the pending set.
func assertSecondFlushCarriesConcurrentWrite(
	t *testing.T,
	fake *mocks.FakeMetrics,
	bare string,
	lines []string,
) {
	t.Helper()
	if len(lines) != 2 {
		t.Fatalf("want 2 flushed-pending-writes logs, got %d", len(lines))
	}
	if !strings.Contains(lines[1], "paths=1") || !strings.Contains(lines[1], "push=ok") {
		t.Fatalf("second flush log = %q, want paths=1 and push=ok", lines[1])
	}
	if got := lockPriorityPendingCount(fake); got != 0 {
		t.Fatalf("pending count after second flush = %d, want 0", got)
	}
	if got := mustGit(t, bare, "show", "main:tasks/second.md"); !strings.Contains(got, "second") {
		t.Fatalf("tasks/second.md missing content on origin:\n%s", got)
	}
	if got := strings.TrimSpace(
		mustGit(t, bare, "log", "-1", "--format=%s", "main"),
	); got != "git-rest: create tasks/second.md" {
		t.Fatalf("last commit subject = %q, want %q", got, "git-rest: create tasks/second.md")
	}
}

// TestOrdinaryWritePushKeepsRepositoryMutex covers AC6: an ordinary write keeps
// holding the repository mutex across its push and its retries, so a concurrent
// flush with a deadline times out while the write's push is parked.
//
// The test passes both on 621e7629 and on the fix, and fails against a build
// that releases the repository mutex before an ordinary write's push (mutation
// check).
func TestOrdinaryWritePushKeepsRepositoryMutex(t *testing.T) {
	ctx := context.Background()
	client, _, _, bare := newLockPriorityFixture(t)
	marker, release, _ := installBlockingNonLockPushHook(t, bare)

	writeDone := make(chan error, 1)
	go func() {
		writeDone <- client.WriteFile(
			ctx, "tasks/ordinary.md", []byte(priorityOrdinaryUpdated),
		)
	}()
	// The marker assertion runs before the probe so a run that never parked the
	// push cannot pass.
	waitForFile(t, marker, 10*time.Second)

	flushCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	err := client.FlushPending(flushCtx)
	if err == nil {
		t.Fatal(
			"FlushPending acquired the repository mutex while the ordinary write's push was parked",
		)
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("FlushPending error = %v, want context.DeadlineExceeded", err)
	}

	if err := os.WriteFile(release, []byte("go\n"), 0o600); err != nil {
		t.Fatalf("release blocking hook: %v", err)
	}
	select {
	case err := <-writeDone:
		if err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("timed out waiting for WriteFile")
	}
	if got := mustGit(t, bare, "show", "main:tasks/ordinary.md"); !strings.Contains(
		got,
		"updated",
	) {
		t.Fatalf("tasks/ordinary.md missing updated content on origin:\n%s", got)
	}
}
