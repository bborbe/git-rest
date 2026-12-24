// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package git

import (
	"context"
	"sync"
)

// repoMutex is the repository mutex with a priority lane. Ordinary repository
// operations (writes, reads, pulls, flushes, claim-mirror updates) acquire it
// as ordinary waiters; the lock path's commit/push acquires it as a priority
// waiter so a lock request is served ahead of a queued ordinary-write flush and
// never waits behind it. Waiters are served in priority order first and FIFO
// within the same priority. The zero value is ready to use.
type repoMutex struct {
	mu      sync.Mutex
	held    bool
	waiters []*repoWaiter
}

// repoWaiter is one queued acquirer. granted is set under repoMutex.mu when
// Unlock hands the mutex directly to this waiter and closes ready.
type repoWaiter struct {
	priority bool
	ready    chan struct{}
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
func (m *repoMutex) LockPriorityWithContended(ctx context.Context) (bool, error) {
	return m.lock(ctx, true)
}

// lock acquires the mutex as a waiter of the given priority. It returns whether
// the mutex was contended (the caller had to wait).
func (m *repoMutex) lock(ctx context.Context, priority bool) (bool, error) {
	m.mu.Lock()
	if !m.held {
		m.held = true
		m.mu.Unlock()
		return false, nil
	}
	w := &repoWaiter{priority: priority, ready: make(chan struct{})}
	m.waiters = append(m.waiters, w)
	m.mu.Unlock()

	select {
	case <-w.ready:
		// Unlock handed the mutex directly to us. If our context ended at the
		// same instant, pass the grant on so the mutex is never wedged.
		if err := ctx.Err(); err != nil {
			m.Unlock()
			return true, err
		}
		return true, nil
	case <-ctx.Done():
		m.mu.Lock()
		if w.granted {
			// Unlock already handed us the mutex; release it to the next waiter.
			m.mu.Unlock()
			m.Unlock()
			return true, ctx.Err()
		}
		m.removeWaiterLocked(w)
		m.mu.Unlock()
		return true, ctx.Err()
	}
}

// removeWaiterLocked removes w from the waiter list. The caller holds m.mu.
func (m *repoMutex) removeWaiterLocked(w *repoWaiter) {
	for i, candidate := range m.waiters {
		if candidate == w {
			m.waiters = append(m.waiters[:i], m.waiters[i+1:]...)
			return
		}
	}
}

// Unlock releases the repository mutex and hands it to the first priority
// waiter if any, otherwise the first ordinary waiter in FIFO order. The mutex
// stays held across the direct handoff so no other goroutine can steal it.
func (m *repoMutex) Unlock() {
	m.mu.Lock()
	if !m.held {
		m.mu.Unlock()
		panic("repoMutex: unlock of unlocked mutex")
	}
	next := m.nextWaiterLocked()
	if next == nil {
		m.held = false
		m.mu.Unlock()
		return
	}
	next.granted = true
	close(next.ready)
	m.mu.Unlock()
}

// nextWaiterLocked removes and returns the next waiter to serve: the first
// priority waiter, otherwise the first ordinary waiter. The caller holds m.mu.
func (m *repoMutex) nextWaiterLocked() *repoWaiter {
	for i, w := range m.waiters {
		if !w.priority {
			continue
		}
		m.waiters = append(m.waiters[:i], m.waiters[i+1:]...)
		return w
	}
	if len(m.waiters) == 0 {
		return nil
	}
	w := m.waiters[0]
	m.waiters = m.waiters[1:]
	return w
}

// waiterCounts returns how many ordinary and priority waiters are currently
// queued. Test builds only.
func (m *repoMutex) waiterCounts() (ordinary, priority int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, w := range m.waiters {
		if w.priority {
			priority++
			continue
		}
		ordinary++
	}
	return ordinary, priority
}
