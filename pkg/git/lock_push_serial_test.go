// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package git_test

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/bborbe/git-rest/pkg/git"
)

// TestLockTakeSerializesLockPushes covers the lock-path push gate: two
// concurrent lock takes on different files must not build their lock commits on
// the same fetched head. While the first take's push is parked in the origin
// pre-receive hook, the second take waits for the gate instead of fetching the
// same head and pushing in parallel; after the hook releases, both takes
// succeed and no "lock push rejected" line is logged.
func TestLockTakeSerializesLockPushes(t *testing.T) {
	ctx := context.Background()
	client, _, _, bare := newLockPriorityFixture(t)

	marker, release := installBlockingLockPushHook(t, bare)
	buf, restore := captureSlogLogs()
	defer restore()

	type takeOutcome struct {
		result git.LockResult
		err    error
	}
	first := make(chan takeOutcome, 1)
	second := make(chan takeOutcome, 1)
	go func() {
		result, err := client.TakeLock(
			ctx,
			"tasks/locked.md",
			lockTestRequest("lock-1", "task/a"),
		)
		first <- takeOutcome{result: result, err: err}
	}()
	waitForFile(t, marker, 10*time.Second)

	go func() {
		result, err := client.TakeLock(
			ctx,
			"tasks/ordinary.md",
			lockTestRequest("lock-2", "task/b"),
		)
		second <- takeOutcome{result: result, err: err}
	}()
	select {
	case o := <-second:
		t.Fatalf(
			"second lock take completed while the first push was parked: %+v, logs:\n%s",
			o,
			buf.String(),
		)
	case <-time.After(500 * time.Millisecond):
	}

	if err := os.WriteFile(release, []byte("go\n"), 0o600); err != nil {
		t.Fatalf("release blocking hook: %v", err)
	}
	for name, ch := range map[string]chan takeOutcome{"first": first, "second": second} {
		select {
		case o := <-ch:
			if o.err != nil {
				t.Fatalf("%s TakeLock: %v, logs:\n%s", name, o.err, buf.String())
			}
		case <-time.After(30 * time.Second):
			t.Fatalf("timed out waiting for the %s TakeLock", name)
		}
	}
	if strings.Contains(buf.String(), "lock push rejected") {
		t.Fatalf("lock push rejected during concurrent takes:\n%s", buf.String())
	}
	for path, want := range map[string]string{
		"tasks/locked.md":   `lock_id: "lock-1"`,
		"tasks/ordinary.md": `lock_id: "lock-2"`,
	} {
		if got := mustGit(t, bare, "show", "main:"+path); !strings.Contains(got, want) {
			t.Fatalf("lock fields missing from remote %s:\n%s", path, got)
		}
	}
}

// TestLockReleaseSerializesWithLockTake covers the same gate on the release
// path: a release push parked in the origin hook makes a concurrent lock take
// wait for the gate instead of pushing on the same fetched head. After the
// hook releases, both succeed and no "release push rejected" or "lock push
// rejected" line is logged.
func TestLockReleaseSerializesWithLockTake(t *testing.T) {
	ctx := context.Background()
	client, _, _, bare := newLockPriorityFixture(t)

	if _, err := client.TakeLock(
		ctx,
		"tasks/locked.md",
		lockTestRequest("lock-1", "task/a"),
	); err != nil {
		t.Fatalf("initial TakeLock: %v", err)
	}

	marker, release := installBlockingLockPushHook(t, bare)
	buf, restore := captureSlogLogs()
	defer restore()

	type outcome struct {
		err error
	}
	relDone := make(chan outcome, 1)
	takeDone := make(chan outcome, 1)
	go func() {
		_, err := client.ReleaseLock(ctx, "tasks/locked.md", "lock-1")
		relDone <- outcome{err: err}
	}()
	waitForFile(t, marker, 10*time.Second)

	go func() {
		_, err := client.TakeLock(
			ctx,
			"tasks/ordinary.md",
			lockTestRequest("lock-2", "task/b"),
		)
		takeDone <- outcome{err: err}
	}()
	select {
	case o := <-takeDone:
		t.Fatalf(
			"lock take completed while the release push was parked: %+v, logs:\n%s",
			o,
			buf.String(),
		)
	case <-time.After(500 * time.Millisecond):
	}

	if err := os.WriteFile(release, []byte("go\n"), 0o600); err != nil {
		t.Fatalf("release blocking hook: %v", err)
	}
	for name, ch := range map[string]chan outcome{"release": relDone, "take": takeDone} {
		select {
		case o := <-ch:
			if o.err != nil {
				t.Fatalf("%s: %v, logs:\n%s", name, o.err, buf.String())
			}
		case <-time.After(30 * time.Second):
			t.Fatalf("timed out waiting for the %s", name)
		}
	}
	if strings.Contains(buf.String(), "push rejected") {
		t.Fatalf("push rejected during concurrent release and take:\n%s", buf.String())
	}
	if got := mustGit(t, bare, "show", "main:tasks/locked.md"); strings.Contains(got, "lock_id:") {
		t.Fatalf("lock fields still present after release:\n%s", got)
	}
	if got := mustGit(t, bare, "show", "main:tasks/ordinary.md"); !strings.Contains(
		got,
		`lock_id: "lock-2"`,
	) {
		t.Fatalf("lock fields missing from remote after take:\n%s", got)
	}
}

// TestLockTakeGateHonoursCancelledContext covers the gate's cancellation: while
// a lock push is parked in the origin hook, a second take with an already
// expiring context returns promptly with a context error instead of waiting
// for the parked push to finish.
func TestLockTakeGateHonoursCancelledContext(t *testing.T) {
	ctx := context.Background()
	client, _, _, bare := newLockPriorityFixture(t)

	marker, release := installBlockingLockPushHook(t, bare)
	buf, restore := captureSlogLogs()
	defer restore()

	firstDone := make(chan error, 1)
	go func() {
		_, err := client.TakeLock(ctx, "tasks/locked.md", lockTestRequest("lock-1", "task/a"))
		firstDone <- err
	}()
	waitForFile(t, marker, 10*time.Second)

	shortCtx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := client.TakeLock(
		shortCtx,
		"tasks/ordinary.md",
		lockTestRequest("lock-2", "task/b"),
	)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatalf("second TakeLock succeeded while the gate was held, logs:\n%s", buf.String())
	}
	if elapsed > 5*time.Second {
		t.Fatalf("second TakeLock took %s to honour the cancelled context", elapsed)
	}

	if err := os.WriteFile(release, []byte("go\n"), 0o600); err != nil {
		t.Fatalf("release blocking hook: %v", err)
	}
	select {
	case err := <-firstDone:
		if err != nil {
			t.Fatalf("first TakeLock: %v, logs:\n%s", err, buf.String())
		}
	case <-time.After(30 * time.Second):
		t.Fatal("timed out waiting for the first TakeLock")
	}
}
