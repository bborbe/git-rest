// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package git_test

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/git-rest/pkg/git"
)

var _ = Describe("GarbageCollect and Repack on a shallow repository", func() {
	var ctx context.Context
	var work string

	BeforeEach(func() {
		ctx = context.Background()
		tmp, err := os.MkdirTemp("", "git-shallow-maintenance-*")
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = os.RemoveAll(tmp) })

		origin := filepath.Join(tmp, "origin")
		work = filepath.Join(tmp, "work")
		Expect(os.MkdirAll(origin, 0o750)).To(Succeed())

		runGit(origin, "init")
		Expect(os.WriteFile(filepath.Join(origin, "one.txt"), []byte("one\n"), 0o600)).
			To(Succeed())
		runGit(origin, "add", "one.txt")
		runGit(
			origin,
			"-c", "user.name=test",
			"-c", "user.email=test@example.com",
			"commit", "-m", "first",
		)
		Expect(os.WriteFile(filepath.Join(origin, "two.txt"), []byte("two\n"), 0o600)).
			To(Succeed())
		runGit(origin, "add", "two.txt")
		runGit(
			origin,
			"-c", "user.name=test",
			"-c", "user.email=test@example.com",
			"commit", "-m", "second",
		)

		cloneCmd := exec.Command(
			"git", "-c", "protocol.file.allow=always",
			"clone", "--depth", "1", "file://"+origin, work,
		)
		cloneOut, cloneErr := cloneCmd.CombinedOutput()
		Expect(cloneErr).NotTo(HaveOccurred(),
			"shallow clone failed: %v\n%s", cloneErr, string(cloneOut))

		_, statErr := os.Stat(filepath.Join(work, ".git", "shallow"))
		Expect(statErr).NotTo(HaveOccurred(),
			"the clone must be shallow: .git/shallow must exist")

		// Add an unreachable loose object dated 20 days ago, like the openclaw
		// vault's stale loose objects.
		objectFile := filepath.Join(tmp, "unreachable.txt")
		Expect(os.WriteFile(objectFile, []byte("unreachable\n"), 0o600)).To(Succeed())
		hashCmd := exec.Command("git", "-C", work, "hash-object", "-w", objectFile)
		hashOut, hashErr := hashCmd.CombinedOutput()
		Expect(hashErr).NotTo(HaveOccurred(),
			"git hash-object failed: %v\n%s", hashErr, string(hashOut))
		sha := strings.TrimSpace(string(hashOut))
		loosePath := filepath.Join(work, ".git", "objects", sha[:2], sha[2:])
		old := time.Now().Add(-20 * 24 * time.Hour)
		Expect(os.Chtimes(loosePath, old, old)).To(Succeed())
	})

	It(
		"completes the gc while the repack loop keeps running, with no error and no overlap",
		func() {
			log := &eventLog{}
			base := git.New(
				work,
				&recordingMetrics{log: log},
				&recordingClock{log: log},
				"",
				git.NewMarkerResolver(work),
				git.WithRepackInterval(libtime.Duration(30*time.Minute)),
			)
			g := &recordingGit{Git: base}

			workCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
			defer cancel()

			const repackCalls = 3
			start := make(chan struct{})
			gcDone := make(chan struct{})
			var gcErr error
			repackErrs := make([]error, repackCalls)
			var wg sync.WaitGroup

			wg.Add(repackCalls + 1)
			go func() {
				defer wg.Done()
				defer close(gcDone)
				<-start
				gcErr = g.GarbageCollect(workCtx)
			}()
			for i := 0; i < repackCalls; i++ {
				i := i
				go func() {
					defer wg.Done()
					<-start
					repackErrs[i] = g.Repack(workCtx)
				}()
			}
			close(start)
			wg.Wait()
			<-gcDone

			calls := g.snapshotCalls()
			sections := workSections(log.snapshot())
			diag := describeIntervals(calls, sections)

			Expect(gcErr).NotTo(HaveOccurred(),
				"GarbageCollect returned an error: %v\n%s", gcErr, diag)
			for i, repackErr := range repackErrs {
				Expect(repackErr).NotTo(HaveOccurred(),
					"Repack call %d returned an error: %v\n%s", i, repackErr, diag)
			}
			for _, call := range calls {
				Expect(call.err).NotTo(HaveOccurred(),
					"recorded %s call failed: %v\n%s", call.op, call.err, diag)
			}

			var gcSections, repackSections []workSection
			for _, s := range sections {
				switch s.op {
				case "gc":
					gcSections = append(gcSections, s)
				case "repack":
					repackSections = append(repackSections, s)
				}
			}
			Expect(gcSections).NotTo(BeEmpty(), diag)
			Expect(repackSections).NotTo(BeEmpty(), diag)

			for _, gc := range gcSections {
				for _, rp := range repackSections {
					overlap := intervalsOverlap(gc.start, gc.end, rp.start, rp.end)
					Expect(overlap).To(BeFalse(), diag)
				}
			}

			countCmd := exec.Command("git", "-C", work, "count-objects", "-v")
			countOut, countErr := countCmd.CombinedOutput()
			Expect(countErr).NotTo(HaveOccurred(),
				"git count-objects -v failed: %v\n%s", countErr, string(countOut))
		},
	)

	It("runs git gc --no-prune when the repack loop is enabled", func() {
		base := git.New(
			work,
			&noopMetrics{},
			libtime.NewCurrentDateTime(),
			"",
			git.NewMarkerResolver(work),
			git.WithRepackInterval(libtime.Duration(30*time.Minute)),
		)

		args := git.GCArgsForTest(base)

		Expect(args).To(Equal([]string{"gc", "--no-prune"}))
		fmt.Printf("rendered gc args (shallow repo, repack interval 30m): %s\n",
			strings.Join(args, " "))
	})
})
