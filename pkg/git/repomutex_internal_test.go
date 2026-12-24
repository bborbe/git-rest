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

func waitForRepoMutexWaiters(t *testing.T, m *repoMutex, ordinary, priority int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		gotOrdinary, gotPriority := m.waiterCounts()
		if gotOrdinary == ordinary && gotPriority == priority {
			return
		}
		time.Sleep(time.Millisecond)
	}
	gotOrdinary, gotPriority := m.waiterCounts()
	t.Fatalf(
		"repoMutex waiters ordinary=%d priority=%d, want ordinary=%d priority=%d",
		gotOrdinary,
		gotPriority,
		ordinary,
		priority,
	)
}

func waitForGitRepoMutexWaiters(t *testing.T, g Git, ordinary, priority int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		gotOrdinary, gotPriority := RepoMutexWaitersForTest(g)
		if gotOrdinary == ordinary && gotPriority == priority {
			return
		}
		time.Sleep(time.Millisecond)
	}
	gotOrdinary, gotPriority := RepoMutexWaitersForTest(g)
	t.Fatalf(
		"repoMutex waiters ordinary=%d priority=%d, want ordinary=%d priority=%d",
		gotOrdinary,
		gotPriority,
		ordinary,
		priority,
	)
}

func TestLockPriorityMutexCancelledWaiterNotGranted(t *testing.T) {
	var m repoMutex
	if err := m.Lock(context.Background()); err != nil {
		t.Fatalf("lock: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	waiterErr := make(chan error, 1)
	go func() { waiterErr <- m.Lock(ctx) }()
	waitForRepoMutexWaiters(t, &m, 1, 0)
	cancel()

	select {
	case err := <-waiterErr:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled waiter err = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("cancelled waiter did not return")
	}

	nextErr := make(chan error, 1)
	go func() { nextErr <- m.Lock(context.Background()) }()
	waitForRepoMutexWaiters(t, &m, 1, 0)
	m.Unlock()

	select {
	case err := <-nextErr:
		if err != nil {
			t.Fatalf("next waiter err = %v, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("next waiter was not served after the cancelled waiter was removed")
	}
	m.Unlock()
}

func TestLockPriorityMutexCancelAtHandoffReleasesGrant(t *testing.T) {
	previous := runtime.GOMAXPROCS(1)
	defer runtime.GOMAXPROCS(previous)

	g := &git{}
	if err := g.mu.Lock(context.Background()); err != nil {
		t.Fatalf("lock: %v", err)
	}

	ctx1, cancel1 := context.WithCancel(context.Background())
	waiter1 := make(chan error, 1)
	go func() { waiter1 <- g.mu.Lock(ctx1) }()
	waitForGitRepoMutexWaiters(t, g, 1, 0)

	waiter2 := make(chan error, 1)
	go func() { waiter2 <- g.mu.Lock(context.Background()) }()
	waitForGitRepoMutexWaiters(t, g, 2, 0)

	// Unlock hands the mutex to waiter1, then its context is cancelled before
	// waiter1 runs: waiter1 must pass the grant on to waiter2.
	g.mu.Unlock()
	cancel1()

	select {
	case err := <-waiter1:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("waiter1 err = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("waiter1 did not return")
	}

	select {
	case err := <-waiter2:
		if err != nil {
			t.Fatalf("waiter2 err = %v, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("waiter2 was not served after waiter1's cancelled handoff")
	}
	waitForGitRepoMutexWaiters(t, g, 0, 0)
	g.mu.Unlock()
}

func TestLockPriorityMutexPriorityBeforeEarlierOrdinary(t *testing.T) {
	var m repoMutex
	if err := m.Lock(context.Background()); err != nil {
		t.Fatalf("lock: %v", err)
	}

	ordinaryDone := make(chan error, 1)
	go func() { ordinaryDone <- m.Lock(context.Background()) }()
	waitForRepoMutexWaiters(t, &m, 1, 0)

	priorityAcquired := make(chan error, 1)
	priorityRelease := make(chan struct{})
	priorityDone := make(chan struct{})
	go func() {
		defer close(priorityDone)
		err := m.LockPriority(context.Background())
		priorityAcquired <- err
		if err == nil {
			<-priorityRelease
			m.Unlock()
		}
	}()
	waitForRepoMutexWaiters(t, &m, 1, 1)

	m.Unlock()
	select {
	case err := <-priorityAcquired:
		if err != nil {
			t.Fatalf("priority waiter err = %v, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("priority waiter was not served")
	}

	select {
	case err := <-ordinaryDone:
		t.Fatalf("ordinary waiter was served before priority waiter released: %v", err)
	case <-time.After(50 * time.Millisecond):
	}

	close(priorityRelease)
	<-priorityDone
	select {
	case err := <-ordinaryDone:
		if err != nil {
			t.Fatalf("ordinary waiter err = %v, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("ordinary waiter was not served after priority waiter released")
	}
	m.Unlock()
}

func TestLockPriorityMutexPriorityFIFO(t *testing.T) {
	var m repoMutex
	if err := m.Lock(context.Background()); err != nil {
		t.Fatalf("lock: %v", err)
	}

	acquired1 := make(chan error, 1)
	release1 := make(chan struct{})
	go func() {
		err := m.LockPriority(context.Background())
		acquired1 <- err
		if err == nil {
			<-release1
			m.Unlock()
		}
	}()
	waitForRepoMutexWaiters(t, &m, 0, 1)

	acquired2 := make(chan error, 1)
	release2 := make(chan struct{})
	go func() {
		err := m.LockPriority(context.Background())
		acquired2 <- err
		if err == nil {
			<-release2
			m.Unlock()
		}
	}()
	waitForRepoMutexWaiters(t, &m, 0, 2)

	m.Unlock()
	select {
	case err := <-acquired1:
		if err != nil {
			t.Fatalf("first priority waiter err = %v, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("first priority waiter was not served")
	}

	select {
	case err := <-acquired2:
		t.Fatalf("second priority waiter served before first released: %v", err)
	case <-time.After(50 * time.Millisecond):
	}

	close(release1)
	select {
	case err := <-acquired2:
		if err != nil {
			t.Fatalf("second priority waiter err = %v, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("second priority waiter was not served after first released")
	}
	close(release2)
}

func TestLockPriorityMutexUnlockUnheldPanics(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("expected Unlock on an unheld mutex to panic")
		}
	}()
	var m repoMutex
	m.Unlock()
}

func TestLockPriorityMutexZeroValue(t *testing.T) {
	var m repoMutex
	if err := m.Lock(context.Background()); err != nil {
		t.Fatalf("ordinary lock: %v", err)
	}
	m.Unlock()
	if err := m.LockPriority(context.Background()); err != nil {
		t.Fatalf("priority lock: %v", err)
	}
	m.Unlock()
}

func TestLockPriorityMutexContendedFlag(t *testing.T) {
	var m repoMutex
	contended, err := m.LockPriorityWithContended(context.Background())
	if err != nil {
		t.Fatalf("uncontended lock: %v", err)
	}
	if contended {
		t.Fatal("expected contended=false when the mutex was free")
	}

	type outcome struct {
		contended bool
		err       error
	}
	result := make(chan outcome, 1)
	go func() {
		c, e := m.LockPriorityWithContended(context.Background())
		result <- outcome{contended: c, err: e}
	}()
	waitForRepoMutexWaiters(t, &m, 0, 1)
	m.Unlock()

	select {
	case got := <-result:
		if got.err != nil {
			t.Fatalf("contended lock: %v", got.err)
		}
		if !got.contended {
			t.Fatal("expected contended=true when the mutex was held")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("contended waiter did not return")
	}
	m.Unlock()
}
