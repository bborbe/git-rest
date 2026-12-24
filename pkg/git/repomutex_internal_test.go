// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package git

import (
	"context"
	"errors"
	"runtime"
	"testing"
	"time"
)

// waitRepoMutexWaiters polls the waiter counts until they match want, or fails
// the test after a bounded deadline.
func waitRepoMutexWaiters(t *testing.T, g *git, wantOrdinary, wantPriority int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		ordinary, priority := RepoMutexWaitersForTest(g)
		if ordinary == wantOrdinary && priority == wantPriority {
			return
		}
		time.Sleep(time.Millisecond)
	}
	ordinary, priority := RepoMutexWaitersForTest(g)
	t.Fatalf(
		"waiters = (%d ordinary, %d priority), want (%d, %d)",
		ordinary, priority, wantOrdinary, wantPriority,
	)
}

func waitLockResult(t *testing.T, done <-chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for lock result")
		return nil
	}
}

func TestLockPriorityCancelledWaiterIsNeverGranted(t *testing.T) {
	t.Run("ordinary", func(t *testing.T) { assertCancelledWaiterNotGranted(t, false) })
	t.Run("priority", func(t *testing.T) { assertCancelledWaiterNotGranted(t, true) })
}

func assertCancelledWaiterNotGranted(t *testing.T, priority bool) {
	t.Helper()
	g := newTestGit()
	if err := g.mu.Lock(context.Background()); err != nil {
		t.Fatalf("hold mutex: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		if priority {
			done <- g.mu.LockPriority(ctx)
			return
		}
		done <- g.mu.Lock(ctx)
	}()
	if priority {
		waitRepoMutexWaiters(t, g, 0, 1)
	} else {
		waitRepoMutexWaiters(t, g, 1, 0)
	}
	cancel()
	if err := waitLockResult(t, done); !errors.Is(err, context.Canceled) {
		t.Fatalf("waiter error = %v, want context.Canceled", err)
	}
	if ordinary, priority := RepoMutexWaitersForTest(g); ordinary != 0 || priority != 0 {
		t.Fatalf("cancelled waiter left queued: ordinary=%d priority=%d", ordinary, priority)
	}
	g.mu.Unlock()

	ctx2, cancel2 := context.WithTimeout(context.Background(), time.Second)
	defer cancel2()
	if err := g.mu.Lock(ctx2); err != nil {
		t.Fatalf("mutex wedged after cancelled waiter: %v", err)
	}
	g.mu.Unlock()
}

func TestLockPriorityCancelAtHandoffPassesGrantToNextWaiter(t *testing.T) {
	prev := runtime.GOMAXPROCS(1)
	defer runtime.GOMAXPROCS(prev)

	g := newTestGit()
	if err := g.mu.Lock(context.Background()); err != nil {
		t.Fatalf("hold mutex: %v", err)
	}
	firstCtx, cancelFirst := context.WithCancel(context.Background())
	defer cancelFirst()
	firstDone := make(chan error, 1)
	go func() { firstDone <- g.mu.LockPriority(firstCtx) }()
	waitRepoMutexWaiters(t, g, 0, 1)

	secondAcquired := make(chan struct{})
	secondRelease := make(chan struct{})
	secondDone := make(chan error, 1)
	go func() {
		if err := g.mu.Lock(context.Background()); err != nil {
			secondDone <- err
			return
		}
		close(secondAcquired)
		<-secondRelease
		g.mu.Unlock()
		secondDone <- nil
	}()
	waitRepoMutexWaiters(t, g, 1, 1)

	// Unlock hands the mutex directly to the priority waiter, then cancel its
	// context before it is scheduled so it observes the grant and the
	// cancelled context together.
	g.mu.Unlock()
	if ordinary, priority := RepoMutexWaitersForTest(g); ordinary != 1 || priority != 0 {
		t.Fatalf(
			"after handoff waiters = (%d ordinary, %d priority), want (1, 0)",
			ordinary,
			priority,
		)
	}
	cancelFirst()

	if err := waitLockResult(t, firstDone); !errors.Is(err, context.Canceled) {
		t.Fatalf("first waiter error = %v, want context.Canceled", err)
	}
	select {
	case <-secondAcquired:
	case <-time.After(5 * time.Second):
		t.Fatal("second waiter was not served after the cancelled grant was passed on")
	}
	close(secondRelease)
	if err := waitLockResult(t, secondDone); err != nil {
		t.Fatalf("second waiter error = %v", err)
	}
}

func TestLockPriorityServedBeforeEarlierOrdinaryWaiter(t *testing.T) {
	g := newTestGit()
	if err := g.mu.Lock(context.Background()); err != nil {
		t.Fatalf("hold mutex: %v", err)
	}

	ordinaryAcquired := make(chan struct{})
	ordinaryDone := make(chan error, 1)
	go func() {
		if err := g.mu.Lock(context.Background()); err != nil {
			ordinaryDone <- err
			return
		}
		close(ordinaryAcquired)
		g.mu.Unlock()
		ordinaryDone <- nil
	}()
	waitRepoMutexWaiters(t, g, 1, 0)

	priorityAcquired := make(chan struct{})
	priorityRelease := make(chan struct{})
	priorityDone := make(chan error, 1)
	go func() {
		if err := g.mu.LockPriority(context.Background()); err != nil {
			priorityDone <- err
			return
		}
		close(priorityAcquired)
		<-priorityRelease
		g.mu.Unlock()
		priorityDone <- nil
	}()
	waitRepoMutexWaiters(t, g, 1, 1)

	g.mu.Unlock()
	select {
	case <-priorityAcquired:
	case <-time.After(5 * time.Second):
		t.Fatal("priority waiter was not served first")
	}
	select {
	case <-ordinaryAcquired:
		t.Fatal("ordinary waiter was served before the priority waiter")
	default:
	}
	close(priorityRelease)
	select {
	case <-ordinaryAcquired:
	case <-time.After(5 * time.Second):
		t.Fatal("ordinary waiter was not served after the priority waiter released")
	}
	if err := waitLockResult(t, priorityDone); err != nil {
		t.Fatalf("priority waiter error = %v", err)
	}
	if err := waitLockResult(t, ordinaryDone); err != nil {
		t.Fatalf("ordinary waiter error = %v", err)
	}
}

func TestLockPriorityTwoPriorityWaitersServeFIFO(t *testing.T) {
	g := newTestGit()
	if err := g.mu.Lock(context.Background()); err != nil {
		t.Fatalf("hold mutex: %v", err)
	}

	firstAcquired := make(chan struct{})
	firstRelease := make(chan struct{})
	firstDone := make(chan error, 1)
	go func() {
		if err := g.mu.LockPriority(context.Background()); err != nil {
			firstDone <- err
			return
		}
		close(firstAcquired)
		<-firstRelease
		g.mu.Unlock()
		firstDone <- nil
	}()
	waitRepoMutexWaiters(t, g, 0, 1)

	secondAcquired := make(chan struct{})
	secondDone := make(chan error, 1)
	go func() {
		if err := g.mu.LockPriority(context.Background()); err != nil {
			secondDone <- err
			return
		}
		close(secondAcquired)
		g.mu.Unlock()
		secondDone <- nil
	}()
	waitRepoMutexWaiters(t, g, 0, 2)

	g.mu.Unlock()
	select {
	case <-firstAcquired:
	case <-time.After(5 * time.Second):
		t.Fatal("first priority waiter was not served")
	}
	select {
	case <-secondAcquired:
		t.Fatal("second priority waiter was served before the first")
	default:
	}
	close(firstRelease)
	select {
	case <-secondAcquired:
	case <-time.After(5 * time.Second):
		t.Fatal("second priority waiter was not served after the first released")
	}
	if err := waitLockResult(t, firstDone); err != nil {
		t.Fatalf("first waiter error = %v", err)
	}
	if err := waitLockResult(t, secondDone); err != nil {
		t.Fatalf("second waiter error = %v", err)
	}
}

func TestLockPriorityUnlockUnheldPanics(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("expected Unlock on an unheld mutex to panic")
		}
	}()
	var m repoMutex
	m.Unlock()
}

func TestLockPriorityZeroValueIsUsable(t *testing.T) {
	var m repoMutex
	if err := m.Lock(context.Background()); err != nil {
		t.Fatalf("Lock: %v", err)
	}
	m.Unlock()

	contended, err := m.LockPriorityWithContended(context.Background())
	if err != nil {
		t.Fatalf("LockPriorityWithContended: %v", err)
	}
	if contended {
		t.Fatal("LockPriorityWithContended reported contention on a free mutex")
	}
	m.Unlock()

	if err := m.LockPriority(context.Background()); err != nil {
		t.Fatalf("LockPriority: %v", err)
	}
	m.Unlock()
}

func TestLockPriorityWithContendedReportsWait(t *testing.T) {
	g := newTestGit()
	release := HoldRepoLockForTest(g)

	type outcome struct {
		contended bool
		err       error
	}
	done := make(chan outcome, 1)
	go func() {
		contended, err := g.mu.LockPriorityWithContended(context.Background())
		done <- outcome{contended: contended, err: err}
	}()
	waitRepoMutexWaiters(t, g, 0, 1)
	release()

	select {
	case got := <-done:
		if got.err != nil {
			t.Fatalf("LockPriorityWithContended: %v", got.err)
		}
		if !got.contended {
			t.Fatal("LockPriorityWithContended reported no contention while it waited")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for LockPriorityWithContended")
	}
	g.mu.Unlock()
}
