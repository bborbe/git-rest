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

	libtime "github.com/bborbe/time"

	"github.com/bborbe/git-rest/pkg/git"
)

// installBlockingLockPushHook installs a pre-receive hook on the bare origin
// that touches marker and blocks until release exists (or 30 s) for lock and
// release commits only; every other commit passes through immediately.
func installBlockingLockPushHook(t *testing.T, bare string) (marker, release string) {
	t.Helper()
	dir := t.TempDir()
	marker = filepath.Join(dir, "blocking-lock-push.marker")
	release = filepath.Join(dir, "blocking-lock-push.release")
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
		"    'git-rest: lock '*|'git-rest: release '*) block=1 ;;\n" +
		"  esac\n" +
		"done\n" +
		"if [ \"$block\" = \"1\" ]; then\n" +
		"  touch " + shellQuote(marker) + "\n" +
		"  i=0\n" +
		"  while [ ! -f " + shellQuote(release) + " ] && [ \"$i\" -lt 300 ]; do\n" +
		"    sleep 0.1\n" +
		"    i=$((i+1))\n" +
		"  done\n" +
		"fi\n" +
		"exit 0\n"
	if err := os.WriteFile(filepath.Join(hooksDir, "pre-receive"), []byte(hook), 0o750); err != nil {
		t.Fatalf("write pre-receive hook: %v", err)
	}
	mustGit(t, bare, "config", "core.hooksPath", "hooks")
	return marker, release
}

// TestLockAttemptPushDoesNotBlockFlushOrPull covers AC1: a lock take parked in
// its push must not hold the repository mutex, so a pending coalesced write
// flushes and Pull completes within its own deadline. On v0.51.2 the same test
// logs "pull skipped: flush still running at pull deadline" (and the flush
// logs "flush lock wait cancelled") and fails; it passes after the mutex is
// released before the push.
func TestLockAttemptPushDoesNotBlockFlushOrPull(t *testing.T) {
	ctx := context.Background()
	client, fake, _, bare := newLockPriorityFixture(
		t,
		lockPriorityLongCoalesce(),
		git.WithFlushTimeout(libtime.Duration(10*time.Second)),
	)
	if err := client.WriteFile(ctx, "tasks/ordinary.md", []byte(priorityOrdinaryUpdated)); err != nil {
		t.Fatalf("write ordinary task: %v", err)
	}
	if got := lockPriorityPendingCount(fake); got != 1 {
		t.Fatalf("pending count after write = %d, want 1", got)
	}

	marker, release := installBlockingLockPushHook(t, bare)
	buf, restore := captureSlogLogs()
	defer restore()

	type takeOutcome struct {
		result git.LockResult
		err    error
	}
	takeDone := make(chan takeOutcome, 1)
	go func() {
		result, err := client.TakeLock(ctx, "tasks/locked.md", lockTestRequest("lock-1"))
		takeDone <- takeOutcome{result: result, err: err}
	}()
	waitForFile(t, marker, 10*time.Second)

	pullCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := client.Pull(pullCtx); err != nil {
		t.Fatalf("pull: %v, logs:\n%s", err, buf.String())
	}
	if strings.Contains(buf.String(), "pull skipped: flush still running at pull deadline") {
		t.Fatalf("Pull skipped at its deadline while the lock push was parked:\n%s", buf.String())
	}
	if strings.Contains(buf.String(), "flush lock wait cancelled") {
		t.Fatalf("flush lock wait cancelled while the lock push was parked:\n%s", buf.String())
	}
	flushed := waitFor(t, 5*time.Second, func() bool {
		if strings.Contains(buf.String(), "git-rest: flushed pending writes") {
			return true
		}
		return strings.Contains(
			mustGit(t, bare, "show", "main:tasks/ordinary.md"),
			"updated",
		)
	})
	if !flushed {
		t.Fatalf("flush did not complete while the lock push was parked:\n%s", buf.String())
	}
	git.WaitBackgroundFlushForTest(client)

	if err := os.WriteFile(release, []byte("go\n"), 0o600); err != nil {
		t.Fatalf("release blocking hook: %v", err)
	}
	var take takeOutcome
	select {
	case take = <-takeDone:
	case <-time.After(30 * time.Second):
		t.Fatal("timed out waiting for TakeLock after releasing the hook")
	}
	if take.err != nil {
		t.Fatalf("TakeLock: %v, logs:\n%s", take.err, buf.String())
	}
	finalHead := remoteHead(t, bare)
	if !isAncestor(t, bare, take.result.HeadSHA, finalHead) {
		t.Fatalf(
			"lock commit %s is not an ancestor of remote head %s",
			take.result.HeadSHA,
			finalHead,
		)
	}
	if got := mustGit(t, bare, "show", "main:tasks/locked.md"); !strings.Contains(
		got,
		`lock_id: "lock-1"`,
	) {
		t.Fatalf("lock fields missing from remote:\n%s", got)
	}
}

// TestLockAttemptReleasesRepositoryMutexBeforePush covers AC2: while a take or
// release push is parked in the pre-receive hook, FlushPending acquires the
// repository mutex and returns. On v0.51.2 both FlushPending calls return
// "context deadline exceeded" because the attempt holds the mutex until its
// push returns.
func TestLockAttemptReleasesRepositoryMutexBeforePush(t *testing.T) {
	t.Run("take", testLockAttemptTakeMutexFreeDuringPush)
	t.Run("release", testLockAttemptReleaseMutexFreeDuringPush)
}

func testLockAttemptTakeMutexFreeDuringPush(t *testing.T) {
	ctx := context.Background()
	client, _, _, bare := newLockPriorityFixture(t)
	marker, release := installBlockingLockPushHook(t, bare)

	type takeOutcome struct {
		result git.LockResult
		err    error
	}
	takeDone := make(chan takeOutcome, 1)
	go func() {
		result, err := client.TakeLock(ctx, "tasks/locked.md", lockTestRequest("lock-1"))
		takeDone <- takeOutcome{result: result, err: err}
	}()
	waitForFile(t, marker, 10*time.Second)

	flushCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := client.FlushPending(flushCtx); err != nil {
		t.Fatalf("FlushPending while lock take push parked: %v", err)
	}

	if err := os.WriteFile(release, []byte("go\n"), 0o600); err != nil {
		t.Fatalf("release blocking hook: %v", err)
	}
	select {
	case outcome := <-takeDone:
		if outcome.err != nil {
			t.Fatalf("TakeLock: %v", outcome.err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("timed out waiting for TakeLock")
	}
}

func testLockAttemptReleaseMutexFreeDuringPush(t *testing.T) {
	ctx := context.Background()
	client, _, _, bare := newLockPriorityFixture(t)
	if _, err := client.TakeLock(
		ctx,
		"tasks/locked.md",
		lockTestRequest("lock-1"),
	); err != nil {
		t.Fatalf("TakeLock: %v", err)
	}

	marker, release := installBlockingLockPushHook(t, bare)
	releaseDone := make(chan error, 1)
	go func() {
		_, err := client.ReleaseLock(ctx, "tasks/locked.md", "lock-1")
		releaseDone <- err
	}()
	waitForFile(t, marker, 10*time.Second)

	flushCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := client.FlushPending(flushCtx); err != nil {
		t.Fatalf("FlushPending while lock release push parked: %v", err)
	}

	if err := os.WriteFile(release, []byte("go\n"), 0o600); err != nil {
		t.Fatalf("release blocking hook: %v", err)
	}
	select {
	case err := <-releaseDone:
		if err != nil {
			t.Fatalf("ReleaseLock: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("timed out waiting for ReleaseLock")
	}
	if got := mustGit(t, bare, "show", "main:tasks/locked.md"); strings.Contains(got, "lock_") {
		t.Fatalf("lock fields still present after release:\n%s", got)
	}
}
