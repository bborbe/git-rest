// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package gc_test

import (
	"context"
	"errors"
	"time"

	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	gitmocks "github.com/bborbe/git-rest/mocks"
	"github.com/bborbe/git-rest/pkg/gc"
)

var _ = Describe("Runner", func() {
	var (
		fakeGit *gitmocks.FakeGit
		clock   libtime.CurrentDateTimeGetter
		now     time.Time
	)

	BeforeEach(func() {
		fakeGit = &gitmocks.FakeGit{}
		clock = libtime.NewCurrentDateTime()
		now = time.Time(clock.Now())
		// Default: the last gc just happened, so the first run is one interval away.
		fakeGit.LastGarbageCollectReturns(now, nil)
	})

	run := func(interval, lifetime time.Duration) error {
		r := gc.New(fakeGit, libtime.Duration(interval), clock)
		ctx, cancel := context.WithTimeout(context.Background(), lifetime)
		defer cancel()
		return r.Run(ctx)
	}

	It("runs a gc once per interval and stops when the context ends", func() {
		Expect(run(10*time.Millisecond, 65*time.Millisecond)).To(Equal(context.DeadlineExceeded))
		Expect(fakeGit.GarbageCollectCallCount()).To(BeNumerically(">=", 2))
	})

	It("waits a full interval when the last gc just happened", func() {
		Expect(run(time.Hour, 30*time.Millisecond)).To(Equal(context.DeadlineExceeded))
		Expect(fakeGit.GarbageCollectCallCount()).To(Equal(0))
	})

	It("runs at once when the last gc is older than the interval", func() {
		// A process restarted more often than the interval must still collect:
		// the schedule is anchored on the last gc, not on process start.
		fakeGit.LastGarbageCollectReturns(now.Add(-2*time.Hour), nil)

		Expect(run(time.Hour, 30*time.Millisecond)).To(Equal(context.DeadlineExceeded))
		Expect(fakeGit.GarbageCollectCallCount()).To(Equal(1))
	})

	It("waits only the remainder of the interval after a restart", func() {
		fakeGit.LastGarbageCollectReturns(now.Add(-time.Hour+20*time.Millisecond), nil)

		Expect(run(time.Hour, 80*time.Millisecond)).To(Equal(context.DeadlineExceeded))
		Expect(fakeGit.GarbageCollectCallCount()).To(Equal(1))
	})

	It("waits a full interval when the last gc time cannot be read", func() {
		fakeGit.LastGarbageCollectReturns(time.Time{}, errors.New("stat failed"))

		Expect(run(time.Hour, 30*time.Millisecond)).To(Equal(context.DeadlineExceeded))
		Expect(fakeGit.GarbageCollectCallCount()).To(Equal(0))
	})

	It("keeps running after a gc fails", func() {
		fakeGit.GarbageCollectReturnsOnCall(0, errors.New("gc failed"))

		Expect(run(10*time.Millisecond, 65*time.Millisecond)).To(Equal(context.DeadlineExceeded))
		Expect(fakeGit.GarbageCollectCallCount()).To(BeNumerically(">=", 2))
	})

	It("never runs a gc when the interval is zero", func() {
		fakeGit.LastGarbageCollectReturns(now.Add(-2*time.Hour), nil)

		Expect(run(0, 30*time.Millisecond)).To(Equal(context.DeadlineExceeded))
		Expect(fakeGit.GarbageCollectCallCount()).To(Equal(0))
	})

	It("returns the context error when already cancelled", func() {
		r := gc.New(fakeGit, libtime.Duration(10*time.Millisecond), clock)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		Expect(r.Run(ctx)).To(Equal(context.Canceled))
	})
})
