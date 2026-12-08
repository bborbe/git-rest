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
) Runner {
	return &runner{
		git:      g,
		interval: interval,
	}
}

type runner struct {
	git      git.Git
	interval libtime.Duration
}

// Run starts the periodic gc loop. It returns when ctx is cancelled.
// The first gc runs one full interval after start, never at startup.
func (r *runner) Run(ctx context.Context) error {
	if r.interval <= 0 {
		slog.InfoContext(ctx, "git-rest: scheduled gc disabled")
		<-ctx.Done()
		return ctx.Err()
	}
	slog.InfoContext(ctx, "git-rest: scheduled gc enabled", "interval", r.interval.String())
	ticker := time.NewTicker(time.Duration(r.interval))
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			r.runOnce(ctx)
		}
	}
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
