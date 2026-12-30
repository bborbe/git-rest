// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package git_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/git-rest/pkg/git"
)

type maintenanceEvent struct {
	at   time.Time
	kind string // "clock" or "observe"
	op   string // set for "observe": "gc", "repack", "prune"
}

type eventLog struct {
	mu     sync.Mutex
	events []maintenanceEvent
}

func (l *eventLog) record(kind, op string) {
	l.mu.Lock()
	l.events = append(l.events, maintenanceEvent{at: time.Now(), kind: kind, op: op})
	l.mu.Unlock()
}

func (l *eventLog) snapshot() []maintenanceEvent {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]maintenanceEvent, len(l.events))
	copy(out, l.events)
	return out
}

// recordingClock satisfies libtime.CurrentDateTimeGetter and records every Now
// call into the shared event log.
type recordingClock struct {
	log *eventLog
}

func (c *recordingClock) Now() libtime.DateTime {
	now := time.Now()
	c.log.record("clock", "")
	return libtime.DateTime(now)
}

// recordingMetrics embeds noopMetrics and records every ObserveGitOperation
// call into the shared event log.
type recordingMetrics struct {
	noopMetrics
	log *eventLog
}

func (m *recordingMetrics) ObserveGitOperation(op string, _ float64) {
	m.log.record("observe", op)
}

type recordedCall struct {
	op         string
	invokedAt  time.Time
	returnedAt time.Time
	err        error
}

// recordingGit wraps a git.Git and records the start and end timestamp of every
// GarbageCollect and Repack call, plus its error.
type recordingGit struct {
	git.Git
	mu    sync.Mutex
	calls []recordedCall
}

func (r *recordingGit) GarbageCollect(ctx context.Context) error {
	invokedAt := time.Now()
	err := r.Git.GarbageCollect(ctx)
	r.mu.Lock()
	r.calls = append(r.calls, recordedCall{
		op: "gc", invokedAt: invokedAt, returnedAt: time.Now(), err: err,
	})
	r.mu.Unlock()
	return err
}

func (r *recordingGit) Repack(ctx context.Context) error {
	invokedAt := time.Now()
	err := r.Git.Repack(ctx)
	r.mu.Lock()
	r.calls = append(r.calls, recordedCall{
		op: "repack", invokedAt: invokedAt, returnedAt: time.Now(), err: err,
	})
	r.mu.Unlock()
	return err
}

func (r *recordingGit) snapshotCalls() []recordedCall {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]recordedCall, len(r.calls))
	copy(out, r.calls)
	return out
}

type workSection struct {
	op    string // "gc" or "repack"
	start time.Time
	end   time.Time
}

// workSections parses the ordered event log into locked work units and fails
// on any interleaving. GarbageCollect stamps its marker (one clock event), then
// reads its start stamp (a second clock event), then observes "gc": a gc unit
// is exactly [clock, clock, observe(gc)]. Repack stamps its marker (clock),
// reads its start stamp (clock), observes "repack", then prune reads its start
// stamp (clock) and observes "prune": a repack unit is exactly [clock, clock,
// observe(repack), clock, observe(prune)]. The clock events are all read after
// taking the maintenance lock, so a serialized run yields a clean concatenation
// of these units; with the lock missing the two operations' events interleave
// and the parse fails.
func workSections(events []maintenanceEvent) ([]workSection, error) {
	var sections []workSection
	i := 0
	for i < len(events) {
		if i+2 < len(events) &&
			events[i].kind == "clock" && events[i+1].kind == "clock" &&
			events[i+2].kind == "observe" && events[i+2].op == "gc" {
			sections = append(
				sections,
				workSection{op: "gc", start: events[i].at, end: events[i+2].at},
			)
			i += 3
			continue
		}
		if i+4 < len(events) &&
			events[i].kind == "clock" && events[i+1].kind == "clock" &&
			events[i+2].kind == "observe" && events[i+2].op == "repack" &&
			events[i+3].kind == "clock" &&
			events[i+4].kind == "observe" && events[i+4].op == "prune" {
			sections = append(
				sections,
				workSection{op: "repack", start: events[i].at, end: events[i+4].at},
			)
			i += 5
			continue
		}
		return nil, fmt.Errorf(
			"event %d: interleaved work unit: next events %v",
			i, events[i:min(i+5, len(events))],
		)
	}
	return sections, nil
}

func intervalsOverlap(aStart, aEnd, bStart, bEnd time.Time) bool {
	return aStart.Before(bEnd) && bStart.Before(aEnd)
}

var _ = Describe("GarbageCollect maintenance lock", func() {
	var ctx context.Context
	var repoDir string

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		repoDir, err = os.MkdirTemp("", "git-maintenance-lock-*")
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = os.RemoveAll(repoDir) })

		runGit(repoDir, "init")
		Expect(
			os.WriteFile(filepath.Join(repoDir, "seed.txt"), []byte("seed\n"), 0o600),
		).To(Succeed())
		runGit(repoDir, "add", "seed.txt")
		runGit(
			repoDir,
			"-c", "user.name=test",
			"-c", "user.email=test@example.com",
			"commit", "-m", "init",
		)
	})

	It("serializes GarbageCollect and Repack with no overlapping work intervals", func() {
		log := &eventLog{}
		base := git.New(
			repoDir,
			&recordingMetrics{log: log},
			&recordingClock{log: log},
			"",
			git.NewMarkerResolver(repoDir),
		)
		g := &recordingGit{Git: base}

		workCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		defer cancel()

		start := make(chan struct{})
		var wg sync.WaitGroup
		var gcErr, repackErr error
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			gcErr = g.GarbageCollect(workCtx)
		}()
		go func() {
			defer wg.Done()
			<-start
			repackErr = g.Repack(workCtx)
		}()
		close(start)
		wg.Wait()

		Expect(gcErr).NotTo(HaveOccurred())
		Expect(repackErr).NotTo(HaveOccurred())

		calls := g.snapshotCalls()
		for _, call := range calls {
			Expect(call.err).NotTo(HaveOccurred())
		}

		sections, parseErr := workSections(log.snapshot())
		msg := describeIntervals(calls, sections)
		Expect(parseErr).NotTo(HaveOccurred(),
			"the gc and repack work units interleaved\n%s", msg)

		var gcCount, repackCount int
		for _, s := range sections {
			switch s.op {
			case "gc":
				gcCount++
			case "repack":
				repackCount++
			}
		}
		Expect(gcCount).To(Equal(1), msg)
		Expect(repackCount).To(Equal(1), msg)
	})

	It(
		"returns the ctx error without running git when ctx ends while waiting for the maintenance lock",
		func() {
			g := git.New(
				repoDir,
				&noopMetrics{},
				libtime.NewCurrentDateTime(),
				"",
				git.NewMarkerResolver(repoDir),
			)
			release := git.HoldMaintenanceLockForTest(g)
			releaseOnce := sync.OnceFunc(release)
			DeferCleanup(releaseOnce)

			cancelledCtx, cancel := context.WithCancel(ctx)
			cancel()
			err := g.GarbageCollect(cancelledCtx)
			Expect(err).To(HaveOccurred())
			Expect(errors.Is(err, context.Canceled)).To(BeTrue())
			_, statErr := os.Stat(filepath.Join(repoDir, ".git", "git-rest-gc-last-run"))
			Expect(os.IsNotExist(statErr)).To(BeTrue(),
				"a cancelled waiter must not stamp the gc marker")

			timeoutCtx, cancel2 := context.WithTimeout(ctx, 50*time.Millisecond)
			defer cancel2()
			err = g.Repack(timeoutCtx)
			Expect(err).To(HaveOccurred())
			Expect(errors.Is(err, context.DeadlineExceeded)).To(BeTrue())
			_, statErr = os.Stat(filepath.Join(repoDir, ".git", "git-rest-repack-last-run"))
			Expect(os.IsNotExist(statErr)).To(BeTrue(),
				"a timed-out waiter must not stamp the repack marker")

			// A waiter blocked on the held lock waits rather than failing.
			done := make(chan error, 1)
			go func() {
				done <- g.GarbageCollect(ctx)
			}()
			select {
			case waiterErr := <-done:
				Fail(
					fmt.Sprintf(
						"GarbageCollect completed while the maintenance lock was held: %v",
						waiterErr,
					),
				)
			case <-time.After(100 * time.Millisecond):
			}

			releaseOnce()
			var waiterErr error
			select {
			case waiterErr = <-done:
			case <-time.After(30 * time.Second):
				Fail("GarbageCollect did not complete after the maintenance lock was released")
			}
			Expect(waiterErr).NotTo(HaveOccurred())

			// The lock is usable again after release.
			Expect(g.GarbageCollect(ctx)).To(Succeed())
			_, statErr = os.Stat(filepath.Join(repoDir, ".git", "git-rest-gc-last-run"))
			Expect(statErr).NotTo(HaveOccurred())
		},
	)
})

func describeIntervals(calls []recordedCall, sections []workSection) string {
	msg := "GarbageCollect and Repack work intervals overlapped\nwrapper calls:\n"
	for _, call := range calls {
		msg += fmt.Sprintf(
			"  op=%s invokedAt=%s returnedAt=%s err=%v\n",
			call.op,
			call.invokedAt.Format(time.RFC3339Nano),
			call.returnedAt.Format(time.RFC3339Nano),
			call.err,
		)
	}
	msg += "work sections:\n"
	for _, section := range sections {
		msg += fmt.Sprintf(
			"  op=%s start=%s end=%s\n",
			section.op,
			section.start.Format(time.RFC3339Nano),
			section.end.Format(time.RFC3339Nano),
		)
	}
	return msg
}
