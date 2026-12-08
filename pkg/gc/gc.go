// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package gc

import (
	"context"
	"log/slog"
	"time"

	libtime "github.com/bborbe/time"

	"github.com/bborbe/git-rest/pkg/git"
)

//counterfeiter:generate -o ../../mocks/gc_runner.go --fake-name FakeGCRunner . Runner

// Runner runs git garbage collection on a fixed schedule.
//
// It is the only thing that starts a gc: git's own auto-maintenance is turned
// off by git.ConfigureMaintenance, so the cadence is this interval and not a
// threshold git evaluates inside every command.
type Runner interface {
	Run(ctx context.Context) error
}

// New returns a Runner that calls g.GarbageCollect once per interval.
// An interval of zero or less disables it: Run then only waits for ctx.
func New(
	g git.Git,
	interval libtime.Duration,
	currentDateTimeGetter libtime.CurrentDateTimeGetter,
) Runner {
	return &runner{
		git:                   g,
		interval:              interval,
		currentDateTimeGetter: currentDateTimeGetter,
	}
}

type runner struct {
	git                   git.Git
	interval              libtime.Duration
	currentDateTimeGetter libtime.CurrentDateTimeGetter
}

// Run starts the periodic gc loop. It returns when ctx is cancelled.
//
// The schedule is anchored on the last successful gc, which the repository
// records, and not on process start: a process restarted more often than the
// interval would otherwise never reach its first tick and never collect.
func (r *runner) Run(ctx context.Context) error {
	if r.interval <= 0 {
		slog.InfoContext(ctx, "git-rest: scheduled gc disabled")
		<-ctx.Done()
		return ctx.Err()
	}
	delay := r.firstDelay(ctx)
	slog.InfoContext(ctx, "git-rest: scheduled gc enabled",
		"interval", r.interval.String(),
		"first_run_in", delay.String(),
	)
	timer := time.NewTimer(delay)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
			r.runOnce(ctx)
			timer.Reset(time.Duration(r.interval))
		}
	}
}

// firstDelay returns how long to wait before the first gc: the part of the
// interval not yet elapsed since the last successful one, and zero when it is
// overdue. A last-run time that cannot be read costs one full interval, never
// an immediate gc.
func (r *runner) firstDelay(ctx context.Context) time.Duration {
	interval := time.Duration(r.interval)
	last, err := r.git.LastGarbageCollect(ctx)
	if err != nil {
		slog.WarnContext(
			ctx,
			"git-rest: last gc time unreadable, waiting one interval",
			"error",
			err,
		)
		return interval
	}
	elapsed := time.Time(r.currentDateTimeGetter.Now()).Sub(last)
	if elapsed >= interval {
		return 0
	}
	if elapsed < 0 {
		return interval
	}
	return interval - elapsed
}

// runOnce executes one gc. A failure is logged and never ends the loop.
func (r *runner) runOnce(ctx context.Context) {
	slog.InfoContext(ctx, "git-rest: scheduled gc started")
	if err := r.git.GarbageCollect(ctx); err != nil {
		slog.WarnContext(ctx, "git-rest: scheduled gc failed", "error", err)
		return
	}
	slog.InfoContext(ctx, "git-rest: scheduled gc finished")
}
