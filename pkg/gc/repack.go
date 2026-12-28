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

// NewRepack returns a Runner that calls g.Repack once per interval.
// An interval of zero or less disables it: Run then only waits for ctx.
func NewRepack(
	g git.Git,
	interval libtime.Duration,
	currentDateTimeGetter libtime.CurrentDateTimeGetter,
) Runner {
	return &repackRunner{
		git:                   g,
		interval:              interval,
		currentDateTimeGetter: currentDateTimeGetter,
	}
}

type repackRunner struct {
	git                   git.Git
	interval              libtime.Duration
	currentDateTimeGetter libtime.CurrentDateTimeGetter
}

// Run starts the periodic incremental repack loop. It returns when ctx is cancelled.
//
// The schedule is anchored on the last repack attempt, which the repository
// records, and not on process start: a process restarted more often than the
// interval would otherwise never reach its first tick and never repack.
func (r *repackRunner) Run(ctx context.Context) error {
	if r.interval <= 0 {
		slog.InfoContext(ctx, "git-rest: scheduled repack disabled")
		<-ctx.Done()
		return ctx.Err()
	}
	delay := r.firstDelay(ctx)
	slog.InfoContext(ctx, "git-rest: scheduled repack enabled",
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

// firstDelay returns how long to wait before the first repack: the part of the
// interval not yet elapsed since the last attempt, and zero when it is overdue.
// A last-run time that cannot be read costs one full interval, never an
// immediate repack.
func (r *repackRunner) firstDelay(ctx context.Context) time.Duration {
	interval := time.Duration(r.interval)
	last, err := r.git.LastRepack(ctx)
	if err != nil {
		slog.WarnContext(
			ctx,
			"git-rest: last repack time unreadable, waiting one interval",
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

// runOnce executes one repack. A failure is logged and never ends the loop.
func (r *repackRunner) runOnce(ctx context.Context) {
	slog.InfoContext(ctx, "git-rest: scheduled repack started")
	if err := r.git.Repack(ctx); err != nil {
		slog.WarnContext(ctx, "git-rest: scheduled repack failed", "error", err)
		return
	}
	slog.InfoContext(ctx, "git-rest: scheduled repack finished")
}
