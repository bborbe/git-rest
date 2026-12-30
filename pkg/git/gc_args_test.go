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
	"strconv"
	"strings"
	"time"

	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/git-rest/pkg/git"
)

var _ = Describe("GarbageCollect gc arguments", func() {
	var ctx context.Context
	var repoDir string

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		repoDir, err = os.MkdirTemp("", "git-gc-args-*")
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = os.RemoveAll(repoDir) })

		runGit(repoDir, "init")
	})

	newClient := func(options ...git.GitOption) git.Git {
		return git.New(
			repoDir,
			&noopMetrics{},
			libtime.NewCurrentDateTime(),
			"",
			git.NewMarkerResolver(repoDir),
			options...,
		)
	}

	gitOutput := func(args ...string) string {
		cmd := exec.Command("git", args...)
		cmd.Dir = repoDir
		out, err := cmd.CombinedOutput()
		Expect(err).NotTo(HaveOccurred(), string(out))
		return strings.TrimSpace(string(out))
	}

	commitFile := func(name string) {
		Expect(os.WriteFile(filepath.Join(repoDir, name), []byte(name), 0o600)).To(Succeed())
		gitOutput("add", name)
		gitOutput("-c", "user.name=test", "-c", "user.email=test@example.com",
			"commit", "-m", "add "+name)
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
		cmd := exec.Command("git", "-C", repoDir, "cat-file", "-e", sha)
		return cmd.Run() == nil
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

	It("renders git gc --no-prune when the repack interval is positive", func() {
		g := newClient(git.WithRepackInterval(libtime.Duration(30 * time.Minute)))

		args := git.GCArgsForTest(g)

		Expect(args).To(Equal([]string{"gc", "--no-prune"}))
		fmt.Printf("rendered gc args (repack interval 30m): %s\n", strings.Join(args, " "))
	})

	It("renders plain git gc when the repack interval is zero or unset", func() {
		unset := newClient()
		args := git.GCArgsForTest(unset)
		Expect(args).To(Equal([]string{"gc"}))
		fmt.Printf("rendered gc args (repack interval 0): %s\n", strings.Join(args, " "))

		zero := newClient(git.WithRepackInterval(0))
		Expect(git.GCArgsForTest(zero)).To(Equal([]string{"gc"}))

		negative := newClient(git.WithRepackInterval(libtime.Duration(-time.Minute)))
		Expect(git.GCArgsForTest(negative)).To(Equal([]string{"gc"}))
	})

	It("keeps an unreachable 20-day-old object when the repack loop is enabled", func() {
		commitFile("reachable.txt")
		sha := hashObjectAt("unreachable\n", time.Now().Add(-20*24*time.Hour))
		g := newClient(git.WithRepackInterval(libtime.Duration(30 * time.Minute)))

		Expect(g.GarbageCollect(ctx)).To(Succeed())

		Expect(catFileExists(sha)).To(BeTrue(),
			"the 20-day-old unreachable object must survive git gc --no-prune")
		Expect(inPackObjects()).To(BeNumerically(">=", 1))
	})

	It("removes an unreachable 20-day-old object when the repack loop is disabled", func() {
		commitFile("reachable.txt")
		sha := hashObjectAt("unreachable\n", time.Now().Add(-20*24*time.Hour))
		g := newClient()

		Expect(g.GarbageCollect(ctx)).To(Succeed())

		Expect(catFileExists(sha)).To(BeFalse(),
			"the 20-day-old unreachable object must be removed by the gc's two-week prune")
	})

	It("logs the rendered gc arguments", func() {
		commitFile("reachable.txt")

		logs, restore := captureSlogLogs()
		enabled := newClient(git.WithRepackInterval(libtime.Duration(30 * time.Minute)))
		Expect(enabled.GarbageCollect(ctx)).To(Succeed())
		restore()
		Expect(logs.String()).To(ContainSubstring("git-rest: git gc starting"))
		Expect(logs.String()).To(ContainSubstring("--no-prune"))

		logs, restore = captureSlogLogs()
		disabled := newClient(git.WithRepackInterval(0))
		Expect(disabled.GarbageCollect(ctx)).To(Succeed())
		restore()
		Expect(logs.String()).To(ContainSubstring("git-rest: git gc starting"))
		Expect(logs.String()).NotTo(ContainSubstring("--no-prune"))
	})
})
