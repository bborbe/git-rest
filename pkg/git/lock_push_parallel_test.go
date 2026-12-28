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
)

// TestLockTakeWithParallelFlushPushRecovers covers a flush push that lands
// while a gated lock push is in flight. The lock gate serializes lock takes and
// releases against each other but not against the flush push, so the flush
// commit moves the remote head under the parked lock push and that push is
// rejected once; the retry inside the gate rebuilds the lock commit on the
// flush head and the take succeeds.
func TestLockTakeWithParallelFlushPushRecovers(t *testing.T) {
	ctx := context.Background()
	client, _, _, bare := newLockPriorityFixture(t, lockPriorityLongCoalesce())
	if err := client.WriteFile(
		ctx,
		"tasks/ordinary.md",
		[]byte(priorityOrdinaryUpdated),
	); err != nil {
		t.Fatalf("write ordinary task: %v", err)
	}
	baseHead := remoteHead(t, bare)

	marker, release := installBlockingLockPushHook(t, bare)
	buf, restore := captureSlogLogs()
	defer restore()

	takeDone := make(chan error, 1)
	go func() {
		_, err := client.TakeLock(ctx, "tasks/locked.md", lockTestRequest("lock-1", "task/a"))
		takeDone <- err
	}()
	waitForFile(t, marker, 10*time.Second)

	flushCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := client.FlushPending(flushCtx); err != nil {
		t.Fatalf("FlushPending while lock push parked: %v", err)
	}
	flushHead := remoteHead(t, bare)
	if flushHead == baseHead {
		t.Fatalf("flush did not advance the remote head from %s", baseHead)
	}

	if err := os.WriteFile(release, []byte("go\n"), 0o600); err != nil {
		t.Fatalf("release blocking hook: %v", err)
	}
	select {
	case err := <-takeDone:
		if err != nil {
			t.Fatalf("TakeLock: %v, logs:\n%s", err, buf.String())
		}
	case <-time.After(30 * time.Second):
		t.Fatal("timed out waiting for TakeLock after releasing the hook")
	}

	rejections := strings.Count(buf.String(), "lock push rejected")
	t.Logf("lock push rejections with a parallel flush push: %d", rejections)
	if rejections > 1 {
		t.Fatalf(
			"lock push rejected %d times with one parallel flush push, want at most 1:\n%s",
			rejections,
			buf.String(),
		)
	}
	if got := mustGit(t, bare, "show", "main:tasks/locked.md"); !strings.Contains(
		got,
		`lock_id: "lock-1"`,
	) {
		t.Fatalf("lock fields missing from remote:\n%s", got)
	}
	if got := mustGit(t, bare, "show", "main:tasks/ordinary.md"); !strings.Contains(
		got,
		"updated",
	) {
		t.Fatalf("flushed ordinary write missing from remote:\n%s", got)
	}
}

// TestLockTakeWithParallelRemotePushRecovers covers a push from another writer
// (a pull-path merge or another cluster) landing while a gated lock push is in
// flight: the parked lock push is rejected once, the retry rebuilds the lock
// commit on the new head and the take succeeds.
func TestLockTakeWithParallelRemotePushRecovers(t *testing.T) {
	ctx := context.Background()
	client, _, _, bare := newLockPriorityFixture(t)
	baseHead := remoteHead(t, bare)

	marker, release := installBlockingLockPushHook(t, bare)
	buf, restore := captureSlogLogs()
	defer restore()

	takeDone := make(chan error, 1)
	go func() {
		_, err := client.TakeLock(ctx, "tasks/locked.md", lockTestRequest("lock-1", "task/a"))
		takeDone <- err
	}()
	waitForFile(t, marker, 10*time.Second)

	// Another writer advances the served branch while the lock push is parked.
	otherRoot := t.TempDir()
	other := filepath.Join(otherRoot, "other")
	mustGit(t, otherRoot, "clone", bare, other)
	configureClaimIdentity(t, other)
	if err := os.WriteFile(
		filepath.Join(other, "tasks", "ordinary.md"),
		[]byte(priorityOrdinaryUpdated),
		0o600,
	); err != nil {
		t.Fatalf("write other clone file: %v", err)
	}
	mustGit(t, other, "add", "-A")
	mustGit(t, other, "commit", "-m", "other writer")
	mustGit(t, other, "push", "origin", "main")
	otherHead := remoteHead(t, bare)
	if otherHead == baseHead {
		t.Fatalf("other writer did not advance the remote head from %s", baseHead)
	}

	if err := os.WriteFile(release, []byte("go\n"), 0o600); err != nil {
		t.Fatalf("release blocking hook: %v", err)
	}
	select {
	case err := <-takeDone:
		if err != nil {
			t.Fatalf("TakeLock: %v, logs:\n%s", err, buf.String())
		}
	case <-time.After(30 * time.Second):
		t.Fatal("timed out waiting for TakeLock after releasing the hook")
	}

	rejections := strings.Count(buf.String(), "lock push rejected")
	t.Logf("lock push rejections with a parallel remote push: %d", rejections)
	if rejections > 1 {
		t.Fatalf(
			"lock push rejected %d times with one parallel remote push, want at most 1:\n%s",
			rejections,
			buf.String(),
		)
	}
	if got := mustGit(t, bare, "show", "main:tasks/locked.md"); !strings.Contains(
		got,
		`lock_id: "lock-1"`,
	) {
		t.Fatalf("lock fields missing from remote:\n%s", got)
	}
}
