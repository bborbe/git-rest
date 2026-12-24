// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package git

import (
	"context"
	"sync"
)

// repoMutex is the repository mutex with two waiter lanes: ordinary waiters
// (file operations, pulls, flushes, claim-mirror updates) and priority waiters
// (the lock path). The lock path's commit and push must not wait behind a
// queued ordinary-write flush, so on release a priority waiter is served before
// any ordinary waiter, even one that queued earlier. Waiters within one lane
// are served in FIFO order. The handoff is direct: the mutex stays held across
// the transfer, so no third goroutine can steal it between Unlock and the
// woken waiter. The zero value is ready to use.
type repoMutex struct {
	mu      sync.Mutex
	held    bool
	waiters []*repoMutexWaiter
}

// repoMutexWaiter is one queued acquire request. ch is buffered so the grant
// never blocks Unlock; granted is set under repoMutex.mu when the grant is
// handed to this waiter.
type repoMutexWaiter struct {
	priority bool
	ch       chan struct{}
	granted  bool
}

// Lock acquires the repository mutex as an ordinary waiter, honouring ctx.
func (m *repoMutex) Lock(ctx context.Context) error {
	_, err := m.lock(ctx, false)
	return err
}

// LockPriority acquires the repository mutex as a priority waiter. When the
// mutex is released, a priority waiter is served before any ordinary waiter,
// even one that queued earlier.
func (m *repoMutex) LockPriority(ctx context.Context) error {
	_, err := m.lock(ctx, true)
	return err
}

// LockPriorityWithContended acquires the repository mutex as a priority waiter
// and reports whether it had to wait.
func (m *repoMutex) LockPriorityWithContended(ctx context.Context) (contended bool, err error) {
	return m.lock(ctx, true)
}

// Unlock releases the repository mutex and hands it to the first priority
// waiter if any, otherwise the first ordinary waiter in FIFO order.
func (m *repoMutex) Unlock() {
	m.mu.Lock()
	if !m.held {
		m.mu.Unlock()
		panic("repoMutex: unlock of unlocked mutex")
	}
	if !m.grantNextLocked() {
		m.held = false
	}
	m.mu.Unlock()
}

// lock is the shared acquire path. It returns contended=true when the caller
// had to queue. A waiter whose ctx ends while waiting removes itself; if the
// mutex was already handed to it (the cancel-vs-handoff race), it passes the
// grant on to the next waiter (or releases it) before returning ctx.Err(), so
// it never returns while still holding the grant.
func (m *repoMutex) lock(ctx context.Context, priority bool) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	m.mu.Lock()
	if !m.held {
		m.held = true
		m.mu.Unlock()
		return false, nil
	}
	if err := ctx.Err(); err != nil {
		m.mu.Unlock()
		return false, err
	}
	waiter := &repoMutexWaiter{priority: priority, ch: make(chan struct{}, 1)}
	m.waiters = append(m.waiters, waiter)
	m.mu.Unlock()

	select {
	case <-waiter.ch:
		if err := ctx.Err(); err != nil {
			m.releaseGrantedLocked()
			return true, err
		}
		return true, nil
	case <-ctx.Done():
		m.mu.Lock()
		if !waiter.granted {
			m.removeWaiterLocked(waiter)
			m.mu.Unlock()
			return true, ctx.Err()
		}
		if !m.grantNextLocked() {
			m.held = false
		}
		m.mu.Unlock()
		return true, ctx.Err()
	}
}

// releaseGrantedLocked releases a grant this goroutine received but will not
// use, handing it to the next waiter when one exists. The mutex stays held
// across a handoff.
func (m *repoMutex) releaseGrantedLocked() {
	m.mu.Lock()
	if !m.grantNextLocked() {
		m.held = false
	}
	m.mu.Unlock()
}

// grantNextLocked hands the still-held mutex to the first priority waiter if
// any, otherwise the first ordinary waiter in FIFO order. It removes the
// granted waiter from the list and signals it. The caller holds m.mu.
func (m *repoMutex) grantNextLocked() bool {
	idx := -1
	for i, waiter := range m.waiters {
		if waiter.priority {
			idx = i
			break
		}
	}
	if idx < 0 && len(m.waiters) > 0 {
		idx = 0
	}
	if idx < 0 {
		return false
	}
	waiter := m.waiters[idx]
	m.waiters = append(m.waiters[:idx], m.waiters[idx+1:]...)
	waiter.granted = true
	waiter.ch <- struct{}{}
	return true
}

// removeWaiterLocked removes waiter from the queue when it has not been
// granted. The caller holds m.mu.
func (m *repoMutex) removeWaiterLocked(waiter *repoMutexWaiter) {
	for i, candidate := range m.waiters {
		if candidate == waiter {
			m.waiters = append(m.waiters[:i], m.waiters[i+1:]...)
			return
		}
	}
}
