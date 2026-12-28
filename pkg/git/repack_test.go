// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package git_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/bborbe/git-rest/pkg/git"
	"github.com/bborbe/git-rest/pkg/metrics"
)

// repackDurationSampleCount returns the histogram sample count for the
// git_rest_git_operation_duration_seconds series with operation="repack".
func repackDurationSampleCount() float64 {
	mfs, err := prometheus.DefaultGatherer.Gather()
	Expect(err).NotTo(HaveOccurred())
	for _, mf := range mfs {
		if mf.GetName() != "git_rest_git_operation_duration_seconds" {
			continue
		}
		for _, m := range mf.GetMetric() {
			for _, l := range m.GetLabel() {
				if l.GetName() == "operation" && l.GetValue() == "repack" {
					return float64(m.GetHistogram().GetSampleCount())
				}
			}
		}
	}
	return 0
}

// repackErrorCounter returns the value of
// git_rest_git_operation_errors_total{operation="repack",conflict=""}.
func repackErrorCounter() float64 {
	mfs, err := prometheus.DefaultGatherer.Gather()
	Expect(err).NotTo(HaveOccurred())
	for _, mf := range mfs {
		if mf.GetName() != "git_rest_git_operation_errors_total" {
			continue
		}
		for _, m := range mf.GetMetric() {
			var operation, conflict string
			var operationSeen, conflictSeen bool
			for _, l := range m.GetLabel() {
				switch l.GetName() {
				case "operation":
					operation, operationSeen = l.GetValue(), true
				case "conflict":
					conflict, conflictSeen = l.GetValue(), true
				}
			}
			if operationSeen && conflictSeen && operation == "repack" && conflict == "" {
				return m.GetCounter().GetValue()
			}
		}
	}
	return 0
}

// pruneDurationSampleCount returns the histogram sample count for
// git_rest_git_operation_duration_seconds with operation="prune".
func pruneDurationSampleCount() float64 {
	mfs, err := prometheus.DefaultGatherer.Gather()
	Expect(err).NotTo(HaveOccurred())
	for _, mf := range mfs {
		if mf.GetName() != "git_rest_git_operation_duration_seconds" {
			continue
		}
		for _, m := range mf.GetMetric() {
			for _, l := range m.GetLabel() {
				if l.GetName() == "operation" && l.GetValue() == "prune" {
					return float64(m.GetHistogram().GetSampleCount())
				}
			}
		}
	}
	return 0
}

// pruneErrorCounter returns the value of
// git_rest_git_operation_errors_total{operation="prune",conflict=""}.
func pruneErrorCounter() float64 {
	mfs, err := prometheus.DefaultGatherer.Gather()
	Expect(err).NotTo(HaveOccurred())
	for _, mf := range mfs {
		if mf.GetName() != "git_rest_git_operation_errors_total" {
			continue
		}
		for _, m := range mf.GetMetric() {
			var operation, conflict string
			var operationSeen, conflictSeen bool
			for _, l := range m.GetLabel() {
				switch l.GetName() {
				case "operation":
					operation, operationSeen = l.GetValue(), true
				case "conflict":
					conflict, conflictSeen = l.GetValue(), true
				}
			}
			if operationSeen && conflictSeen && operation == "prune" && conflict == "" {
				return m.GetCounter().GetValue()
			}
		}
	}
	return 0
}

var _ = Describe("Repack", func() {
	var ctx context.Context
	var repoDir string
	var g git.Git

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		repoDir, err = os.MkdirTemp("", "git-repack-*")
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = os.RemoveAll(repoDir) })

		runGit(repoDir, "init")
		g = git.New(
			repoDir,
			metrics.NewMetrics(),
			libtime.NewCurrentDateTime(),
			"",
			git.NewMarkerResolver(repoDir),
		)
	})

	gitOutput := func(args ...string) string {
		cmd := exec.Command("git", args...)
		cmd.Dir = repoDir
		out, err := cmd.CombinedOutput()
		Expect(err).NotTo(HaveOccurred(), string(out))
		return strings.TrimSpace(string(out))
	}

	looseObjects := func() string {
		for _, line := range strings.Split(gitOutput("count-objects", "-v"), "\n") {
			if strings.HasPrefix(line, "count: ") {
				return strings.TrimPrefix(line, "count: ")
			}
		}
		return ""
	}

	packCount := func() string {
		for _, line := range strings.Split(gitOutput("count-objects", "-v"), "\n") {
			if strings.HasPrefix(line, "packs: ") {
				return strings.TrimPrefix(line, "packs: ")
			}
		}
		return ""
	}

	packFiles := func() []string {
		files, err := filepath.Glob(filepath.Join(repoDir, ".git", "objects", "pack", "*.pack"))
		Expect(err).NotTo(HaveOccurred())
		return files
	}

	commitFile := func(name string) {
		Expect(os.WriteFile(filepath.Join(repoDir, name), []byte(name), 0o600)).To(Succeed())
		gitOutput("add", name)
		gitOutput("-c", "user.name=test", "-c", "user.email=test@example.com",
			"commit", "-m", "add "+name)
	}

	markerPath := func() string {
		return filepath.Join(repoDir, ".git", "git-rest-repack-last-run")
	}

	inPackObjects := func() int {
		for _, line := range strings.Split(gitOutput("count-objects", "-v"), "\n") {
			if strings.HasPrefix(line, "in-pack: ") {
				n, err := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(line, "in-pack: ")))
				Expect(err).NotTo(HaveOccurred())
				return n
			}
		}
		return 0
	}

	hashObjectAt := func(content string, mtime time.Time) string {
		cmd := exec.Command("git", "hash-object", "-w", "--stdin")
		cmd.Dir = repoDir
		cmd.Stdin = strings.NewReader(content)
		out, err := cmd.CombinedOutput()
		Expect(err).NotTo(HaveOccurred(), string(out))
		sha := strings.TrimSpace(string(out))
		path := filepath.Join(repoDir, ".git", "objects", sha[:2], sha[2:])
		Expect(os.Chtimes(path, mtime, mtime)).To(Succeed())
		return sha
	}

	catFileExists := func(sha string) bool {
		cmd := exec.Command("git", "cat-file", "-e", sha)
		cmd.Dir = repoDir
		return cmd.Run() == nil
	}

	It("packs loose objects, deletes them, and leaves existing packs untouched", func() {
		commitFile("a.txt")
		commitFile("b.txt")
		Expect(looseObjects()).NotTo(Equal("0"))
		initialPacks := packCount()
		initialPackFiles := packFiles()

		Expect(g.Repack(ctx)).To(Succeed())

		Expect(looseObjects()).To(Equal("0"))
		for _, f := range initialPackFiles {
			Expect(f).To(BeAnExistingFile())
		}
		Expect(packCount()).To(Equal(incrementPackCount(initialPacks)))
		Expect(packFiles()).NotTo(BeEmpty())

		commitFile("c.txt")
		commitFile("d.txt")
		Expect(looseObjects()).NotTo(Equal("0"))
		beforeSecond := packCount()
		beforeSecondFiles := packFiles()

		Expect(g.Repack(ctx)).To(Succeed())

		Expect(looseObjects()).To(Equal("0"))
		for _, f := range initialPackFiles {
			Expect(f).To(BeAnExistingFile())
		}
		Expect(packCount()).To(Equal(incrementPackCount(beforeSecond)))
		afterSecondFiles := packFiles()
		added := false
		for _, f := range afterSecondFiles {
			found := false
			for _, existing := range beforeSecondFiles {
				if f == existing {
					found = true
					break
				}
			}
			if !found {
				added = true
			}
		}
		Expect(added).To(BeTrue(), "a new pack file must be added")
	})

	It("succeeds with no loose objects and still advances the marker", func() {
		before := time.Now().Add(-time.Second)

		Expect(g.Repack(ctx)).To(Succeed())

		info, err := os.Stat(markerPath())
		Expect(err).NotTo(HaveOccurred())
		Expect(info.ModTime()).To(BeTemporally(">=", before))
	})

	It("records duration without incrementing the error counter", func() {
		commitFile("a.txt")
		commitFile("b.txt")
		beforeDuration := repackDurationSampleCount()
		beforeErrors := repackErrorCounter()

		Expect(g.Repack(ctx)).To(Succeed())

		Expect(repackDurationSampleCount() - beforeDuration).To(BeNumerically(">=", 1))
		Expect(repackErrorCounter()).To(Equal(beforeErrors))
	})

	It("increments the error counter when git repack fails", func() {
		Expect(os.WriteFile(filepath.Join(repoDir, ".git", "HEAD"), []byte("garbage"), 0o600)).
			To(Succeed())
		beforeErrors := repackErrorCounter()

		Expect(g.Repack(ctx)).NotTo(Succeed())

		Expect(repackErrorCounter() - beforeErrors).To(Equal(1.0))
	})

	It("returns an error when the directory is not a git repository", func() {
		Expect(os.RemoveAll(filepath.Join(repoDir, ".git"))).To(Succeed())

		Expect(g.Repack(ctx)).NotTo(Succeed())
	})

	It("renders the prune expiry as a whole-seconds approxidate argument", func() {
		Expect(git.PruneExpireArgForTest(libtime.Duration(15 * time.Minute))).
			To(Equal("--expire=900.seconds.ago"))
		Expect(git.PruneExpireArgForTest(libtime.Duration(30 * time.Minute))).
			To(Equal("--expire=1800.seconds.ago"))
		arg := git.PruneExpireArgForTest(libtime.Duration(15 * time.Minute))
		Expect(arg).NotTo(ContainSubstring("15m"))
		Expect(arg).NotTo(ContainSubstring("15m0s"))
	})

	It("clamps a positive sub-second prune expiry to one second", func() {
		Expect(git.PruneExpireArgForTest(libtime.Duration(500 * time.Millisecond))).
			To(Equal("--expire=1.seconds.ago"))
		Expect(git.PruneExpireArgForTest(libtime.Duration(0))).
			To(Equal("--expire=1.seconds.ago"))
	})

	It("prunes unreachable loose objects older than the expiry and keeps younger ones", func() {
		commitFile("reachable.txt")
		old := hashObjectAt("old", time.Now().Add(-20*time.Minute))
		young := hashObjectAt("young", time.Now().Add(-5*time.Minute))

		gPrune := git.New(
			repoDir,
			metrics.NewMetrics(),
			libtime.NewCurrentDateTime(),
			"",
			git.NewMarkerResolver(repoDir),
			git.WithPruneExpire(libtime.Duration(15*time.Minute)),
		)
		Expect(gPrune.Repack(ctx)).To(Succeed())

		Expect(looseObjects()).To(Equal("1"))
		Expect(catFileExists(young)).To(BeTrue())
		Expect(catFileExists(old)).To(BeFalse())
		Expect(inPackObjects()).To(BeNumerically(">=", 1))

		old2 := hashObjectAt("old2", time.Now().Add(-20*time.Minute))
		gPrune30 := git.New(
			repoDir,
			metrics.NewMetrics(),
			libtime.NewCurrentDateTime(),
			"",
			git.NewMarkerResolver(repoDir),
			git.WithPruneExpire(libtime.Duration(30*time.Minute)),
		)
		Expect(gPrune30.Repack(ctx)).To(Succeed())
		Expect(catFileExists(old2)).To(BeTrue())
	})

	It("uses the 15m default prune expiry when no option is set", func() {
		commitFile("reachable.txt")
		old := hashObjectAt("old", time.Now().Add(-20*time.Minute))

		Expect(g.Repack(ctx)).To(Succeed())

		Expect(catFileExists(old)).To(BeFalse())
	})

	It("logs prune start and finish and records the duration without an error", func() {
		logs, restore := captureSlogLogs()
		defer restore()
		commitFile("reachable.txt")
		beforeDuration := pruneDurationSampleCount()
		beforeErrors := pruneErrorCounter()

		Expect(g.Repack(ctx)).To(Succeed())

		Expect(pruneDurationSampleCount() - beforeDuration).To(BeNumerically(">=", 1))
		Expect(pruneErrorCounter()).To(Equal(beforeErrors))
		output := logs.String()
		Expect(output).To(ContainSubstring("git-rest: scheduled repack prune started"))
		Expect(output).To(ContainSubstring("git-rest: scheduled repack prune finished"))
		Expect(strings.Index(output, "git-rest: scheduled repack prune started")).
			To(BeNumerically("<", strings.Index(output, "git-rest: scheduled repack prune finished")))
		Expect(output).To(ContainSubstring("900.seconds.ago"))
	})

	It("logs and counts a prune failure without failing the repack", func() {
		commitFile("reachable.txt")

		// A corrupt loose object makes git prune exit non-zero while git repack
		// -d still succeeds.
		cmd := exec.Command("git", "hash-object", "-w", "--stdin")
		cmd.Dir = repoDir
		cmd.Stdin = strings.NewReader("corrupt-me")
		out, err := cmd.CombinedOutput()
		Expect(err).NotTo(HaveOccurred(), string(out))
		corruptSHA := strings.TrimSpace(string(out))
		corruptPath := filepath.Join(repoDir, ".git", "objects", corruptSHA[:2], corruptSHA[2:])
		Expect(os.Chmod(corruptPath, 0o644)).To(Succeed())
		Expect(os.WriteFile(corruptPath, []byte("garbage"), 0o644)).To(Succeed())

		logs, restore := captureSlogLogs()
		defer restore()
		beforeErrors := pruneErrorCounter()
		beforeDuration := pruneDurationSampleCount()

		Expect(g.Repack(ctx)).To(Succeed())

		Expect(pruneErrorCounter() - beforeErrors).To(Equal(1.0))
		Expect(pruneDurationSampleCount() - beforeDuration).To(BeNumerically(">=", 1))
		output := logs.String()
		Expect(output).To(ContainSubstring("git-rest: scheduled repack prune started"))
		Expect(output).To(ContainSubstring("git-rest: scheduled repack prune failed"))
		Expect(output).NotTo(ContainSubstring("git-rest: scheduled repack prune finished"))
		Expect(markerPath()).To(BeAnExistingFile())
	})
})

// incrementPackCount parses a pack count and returns it plus one as a string.
func incrementPackCount(packs string) string {
	n, err := strconv.Atoi(strings.TrimSpace(packs))
	if err != nil {
		panic("invalid pack count: " + packs)
	}
	return strconv.Itoa(n + 1)
}

var _ = Describe("LastRepack", func() {
	var ctx context.Context
	var repoDir string
	var g git.Git

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		repoDir, err = os.MkdirTemp("", "git-repack-marker-*")
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = os.RemoveAll(repoDir) })

		runGit(repoDir, "init")
		g = git.New(
			repoDir,
			metrics.NewMetrics(),
			libtime.NewCurrentDateTime(),
			"",
			git.NewMarkerResolver(repoDir),
		)
	})

	markerPath := func() string {
		return filepath.Join(repoDir, ".git", "git-rest-repack-last-run")
	}

	It("stamps a repository with no marker with the current time", func() {
		before := time.Now().Add(-time.Second)

		last, err := g.LastRepack(ctx)

		Expect(err).NotTo(HaveOccurred())
		Expect(last).To(BeTemporally(">=", before))
		Expect(markerPath()).To(BeAnExistingFile())
	})

	It("returns the recorded time across simulated restarts without moving it", func() {
		recorded := time.Now().Add(-36 * time.Hour).Truncate(time.Second)
		Expect(os.WriteFile(markerPath(), nil, 0o600)).To(Succeed())
		Expect(os.Chtimes(markerPath(), recorded, recorded)).To(Succeed())

		first, err := g.LastRepack(ctx)
		Expect(err).NotTo(HaveOccurred())
		second, err := g.LastRepack(ctx)
		Expect(err).NotTo(HaveOccurred())

		Expect(first).To(BeTemporally("==", recorded))
		Expect(second).To(BeTemporally("==", recorded))
	})

	It("moves forward when a repack runs", func() {
		recorded := time.Now().Add(-36 * time.Hour).Truncate(time.Second)
		Expect(os.WriteFile(markerPath(), nil, 0o600)).To(Succeed())
		Expect(os.Chtimes(markerPath(), recorded, recorded)).To(Succeed())

		Expect(g.Repack(ctx)).To(Succeed())

		last, err := g.LastRepack(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(last).To(BeTemporally(">", recorded.Add(35*time.Hour)))
	})

	It("moves forward even when the repack fails", func() {
		recorded := time.Now().Add(-36 * time.Hour).Truncate(time.Second)
		Expect(os.WriteFile(markerPath(), nil, 0o600)).To(Succeed())
		Expect(os.Chtimes(markerPath(), recorded, recorded)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(repoDir, ".git", "HEAD"), []byte("garbage"), 0o600)).
			To(Succeed())

		Expect(g.Repack(ctx)).NotTo(Succeed())

		info, err := os.Stat(markerPath())
		Expect(err).NotTo(HaveOccurred())
		Expect(info.ModTime()).To(BeTemporally(">", recorded.Add(35*time.Hour)))
	})
})
