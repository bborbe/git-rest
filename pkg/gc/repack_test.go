// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package gc_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"

	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	gitmocks "github.com/bborbe/git-rest/mocks"
	"github.com/bborbe/git-rest/pkg/gc"
)

func captureSlogLogs() (*bytes.Buffer, func()) {
	buf := &bytes.Buffer{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelInfo})))
	return buf, func() { slog.SetDefault(prev) }
}

var _ = Describe("RepackRunner", func() {
	var (
		fakeGit *gitmocks.FakeGit
		clock   libtime.CurrentDateTime
		now     time.Time
	)

	BeforeEach(func() {
		fakeGit = &gitmocks.FakeGit{}
		clock = libtime.NewCurrentDateTime()
		now = time.Now().Truncate(time.Second)
		clock.SetNow(libtime.DateTime(now))
		// Default: the last repack just happened, so the first run is one interval away.
		fakeGit.LastRepackReturns(now, nil)
	})

	run := func(interval, lifetime time.Duration) error {
		r := gc.NewRepack(fakeGit, libtime.Duration(interval), clock)
		ctx, cancel := context.WithTimeout(context.Background(), lifetime)
		defer cancel()
		return r.Run(ctx)
	}

	Context("schedule", func() {
		It("runs one repack per interval and stops when the context ends", func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			fakeGit.RepackStub = func(ctx context.Context) error {
				if fakeGit.RepackCallCount() == 3 {
					cancel()
				}
				return nil
			}

			r := gc.NewRepack(fakeGit, libtime.Duration(10*time.Millisecond), clock)
			Expect(r.Run(ctx)).To(Equal(context.Canceled))
			Expect(fakeGit.RepackCallCount()).To(Equal(3))
		})

		It("waits a full interval when the last repack just happened", func() {
			Expect(run(time.Hour, 300*time.Millisecond)).To(Equal(context.DeadlineExceeded))
			Expect(fakeGit.RepackCallCount()).To(Equal(0))
		})

		It("runs at once when the last repack is older than the interval", func() {
			fakeGit.LastRepackReturns(now.Add(-2*time.Hour), nil)

			Expect(run(time.Hour, 300*time.Millisecond)).To(Equal(context.DeadlineExceeded))
			Expect(fakeGit.RepackCallCount()).To(Equal(1))
		})

		It("waits only the remainder of the interval after a restart", func() {
			fakeGit.LastRepackReturns(now.Add(-time.Hour+50*time.Millisecond), nil)

			Expect(run(time.Hour, time.Second)).To(Equal(context.DeadlineExceeded))
			Expect(fakeGit.RepackCallCount()).To(Equal(1))
		})

		It("waits a full interval when the last repack time cannot be read", func() {
			fakeGit.LastRepackReturns(time.Time{}, errors.New("stat failed"))

			Expect(run(time.Hour, 300*time.Millisecond)).To(Equal(context.DeadlineExceeded))
			Expect(fakeGit.RepackCallCount()).To(Equal(0))
		})

		It("waits a full interval when the marker time is in the future", func() {
			fakeGit.LastRepackReturns(now.Add(time.Hour), nil)

			Expect(run(time.Hour, 300*time.Millisecond)).To(Equal(context.DeadlineExceeded))
			Expect(fakeGit.RepackCallCount()).To(Equal(0))
		})

		It("keeps running after a repack fails", func() {
			fakeGit.RepackReturnsOnCall(0, errors.New("repack failed"))

			Expect(run(10*time.Millisecond, time.Second)).To(Equal(context.DeadlineExceeded))
			Expect(fakeGit.RepackCallCount()).To(BeNumerically(">=", 2))
		})

		It("never runs a repack when the interval is zero", func() {
			fakeGit.LastRepackReturns(now.Add(-2*time.Hour), nil)

			Expect(run(0, 300*time.Millisecond)).To(Equal(context.DeadlineExceeded))
			Expect(fakeGit.RepackCallCount()).To(Equal(0))
		})

		It("never runs a repack when the interval is negative", func() {
			Expect(run(-time.Second, 300*time.Millisecond)).To(Equal(context.DeadlineExceeded))
			Expect(fakeGit.RepackCallCount()).To(Equal(0))
		})

		It("returns the context error when already cancelled", func() {
			r := gc.NewRepack(fakeGit, libtime.Duration(10*time.Millisecond), clock)
			ctx, cancel := context.WithCancel(context.Background())
			cancel()

			Expect(r.Run(ctx)).To(Equal(context.Canceled))
			Expect(fakeGit.RepackCallCount()).To(Equal(0))
		})
	})

	Context("logs", func() {
		It("logs that the scheduled repack is disabled", func() {
			logs, restore := captureSlogLogs()
			defer restore()

			Expect(run(0, 300*time.Millisecond)).To(Equal(context.DeadlineExceeded))
			Expect(logs.String()).To(ContainSubstring("git-rest: scheduled repack disabled"))
			Expect(fakeGit.RepackCallCount()).To(Equal(0))
		})

		It("logs that the scheduled repack is enabled with interval and first run delay", func() {
			logs, restore := captureSlogLogs()
			defer restore()

			Expect(run(10*time.Millisecond, 300*time.Millisecond)).
				To(Equal(context.DeadlineExceeded))
			Expect(logs.String()).To(ContainSubstring("git-rest: scheduled repack enabled"))
			Expect(logs.String()).To(ContainSubstring("interval=10ms"))
			Expect(logs.String()).To(ContainSubstring("first_run_in=10ms"))
		})

		It("logs started then finished", func() {
			logs, restore := captureSlogLogs()
			defer restore()

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			fakeGit.RepackStub = func(ctx context.Context) error {
				cancel()
				return nil
			}

			r := gc.NewRepack(fakeGit, libtime.Duration(10*time.Millisecond), clock)
			Expect(r.Run(ctx)).To(Equal(context.Canceled))
			out := logs.String()
			Expect(out).To(ContainSubstring("git-rest: scheduled repack started"))
			Expect(out).To(ContainSubstring("git-rest: scheduled repack finished"))
			Expect(strings.Index(out, "git-rest: scheduled repack started")).
				To(BeNumerically("<", strings.Index(out, "git-rest: scheduled repack finished")))
		})

		It("logs that a repack failed", func() {
			logs, restore := captureSlogLogs()
			defer restore()

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			fakeGit.RepackStub = func(ctx context.Context) error {
				cancel()
				return errors.New("repack failed")
			}

			r := gc.NewRepack(fakeGit, libtime.Duration(10*time.Millisecond), clock)
			Expect(r.Run(ctx)).To(Equal(context.Canceled))
			Expect(logs.String()).To(ContainSubstring("git-rest: scheduled repack failed"))
		})

		It("logs that the last repack marker is unreadable", func() {
			logs, restore := captureSlogLogs()
			defer restore()

			fakeGit.LastRepackReturns(time.Time{}, errors.New("stat failed"))

			Expect(run(time.Hour, 300*time.Millisecond)).To(Equal(context.DeadlineExceeded))
			Expect(logs.String()).
				To(ContainSubstring("last repack time unreadable, waiting one interval"))
		})
	})
})
