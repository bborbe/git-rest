// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package git_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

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
// On 621e7629 (v0.51.3) assertRepoMutexFree times out because the pull holds
// the mutex across its rescue push; it passes after this change.
func TestPullRescuePushReleasesRepositoryMutexBeforePush(t *testing.T) {
	ctx := context.Background()
	client, _, work, bare := newLockPriorityFixture(t)
	if err := os.WriteFile(
		filepath.Join(work, "tasks", "ordinary.md"), []byte("DIRTY LOCAL EDIT\n"), 0o600,
	); err != nil {
		t.Fatalf("write dirty working tree: %v", err)
	}

	peer, _ := newLockPriorityPeer(t, bare)
	commitFile(t, peer, "tasks/ordinary.md", "REMOTE EDIT\n", "remote edit")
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

	rescueRefs := strings.TrimSpace(
		mustGit(t, bare, "for-each-ref", "--format=%(refname)", "refs/heads/rescue/"),
	)
	if rescueRefs == "" {
		t.Fatal("rescue branch did not reach origin")
	}
	if status := strings.TrimSpace(mustGit(t, work, "status", "--porcelain")); status != "" {
		t.Fatalf("work tree not clean after rescue:\n%s", status)
	}
	got, err := os.ReadFile(filepath.Join(work, "tasks", "ordinary.md"))
	if err != nil {
		t.Fatalf("read tasks/ordinary.md: %v", err)
	}
	if string(got) != "REMOTE EDIT\n" {
		t.Fatalf("tasks/ordinary.md = %q, want %q", string(got), "REMOTE EDIT\n")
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
