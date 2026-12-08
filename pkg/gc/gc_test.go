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
	var fakeGit *gitmocks.FakeGit

	BeforeEach(func() {
		fakeGit = &gitmocks.FakeGit{}
	})

	It("runs a gc on each tick and stops when the context ends", func() {
		r := gc.New(fakeGit, libtime.Duration(10*time.Millisecond))
		ctx, cancel := context.WithTimeout(context.Background(), 55*time.Millisecond)
		defer cancel()

		Expect(r.Run(ctx)).To(Equal(context.DeadlineExceeded))
		Expect(fakeGit.GarbageCollectCallCount()).To(BeNumerically(">=", 2))
	})

	It("does not run a gc at startup, only after a full interval", func() {
		r := gc.New(fakeGit, libtime.Duration(time.Hour))
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
		defer cancel()

		Expect(r.Run(ctx)).To(Equal(context.DeadlineExceeded))
		Expect(fakeGit.GarbageCollectCallCount()).To(Equal(0))
	})

	It("keeps running after a gc fails", func() {
		fakeGit.GarbageCollectReturnsOnCall(0, errors.New("gc failed"))
		r := gc.New(fakeGit, libtime.Duration(10*time.Millisecond))
		ctx, cancel := context.WithTimeout(context.Background(), 55*time.Millisecond)
		defer cancel()

		Expect(r.Run(ctx)).To(Equal(context.DeadlineExceeded))
		Expect(fakeGit.GarbageCollectCallCount()).To(BeNumerically(">=", 2))
	})

	It("never runs a gc when the interval is zero", func() {
		r := gc.New(fakeGit, libtime.Duration(0))
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
		defer cancel()

		Expect(r.Run(ctx)).To(Equal(context.DeadlineExceeded))
		Expect(fakeGit.GarbageCollectCallCount()).To(Equal(0))
	})

	It("returns the context error when already cancelled", func() {
		r := gc.New(fakeGit, libtime.Duration(10*time.Millisecond))
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		Expect(r.Run(ctx)).To(Equal(context.Canceled))
	})
})
