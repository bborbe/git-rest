// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package git_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/bborbe/git-rest/mocks"
	"github.com/bborbe/git-rest/pkg/git"
	"github.com/bborbe/git-rest/pkg/metrics"
)

// runGit executes a git command in the given directory. Panics on error.
func runGit(dir string, args ...string) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		panic(string(out))
	}
}

// noopMetrics satisfies metrics.Metrics without recording anything, for use in git tests.
type noopMetrics struct{}

func (n *noopMetrics) ObserveGitOperation(_ string, _ float64) {}

func (n *noopMetrics) IncGitOperationError(_ string) {}

func (n *noopMetrics) IncHTTPRequest(_, _, _ string) {}

func (n *noopMetrics) IncRebaseConflict() {}

func (n *noopMetrics) IncMergeOutcome(_ string) {}

func (n *noopMetrics) IncConflictPaths(_ int) {}

func (n *noopMetrics) IncResolverFailure(_ string) {}

func (n *noopMetrics) IncQuarantinedFiles() {}

func (n *noopMetrics) IncQuarantineCause(_ metrics.QuarantineCause) {}

func (n *noopMetrics) SetQuarantinedBacklog(_ int) {}

func (n *noopMetrics) IncPullRescue() {}

func (n *noopMetrics) IncAutoresolved() {}

func (n *noopMetrics) IncBodyMerged() {}

func (n *noopMetrics) IncRefRequest(_, _ string) {}

func (n *noopMetrics) IncPushRetry() {}

func (n *noopMetrics) ObservePushLockWait(_, _ string, _ float64) {}

func (n *noopMetrics) ObservePushGitRun(_, _ string, _ float64) {}

func (n *noopMetrics) ObservePushBytesSent(_, _ string, _ float64) {}

func (n *noopMetrics) ObservePushReply(_, _ string, _ float64) {}

func (n *noopMetrics) IncLockAttempt(_, _, _ string) {}

func (n *noopMetrics) IncWriteFlush(_ string) {}

func (n *noopMetrics) IncWriteCoalesced() {}

func (n *noopMetrics) SetWritePending(_ int) {}

// initRepo creates a temporary git repo with a local bare remote so that push works.
func initRepo() (workDir string, cleanup func()) {
	remoteDir, err := os.MkdirTemp("", "git-remote-*")
	if err != nil {
		panic(err)
	}

	workDir, err = os.MkdirTemp("", "git-work-*")
	if err != nil {
		panic(err)
	}

	runGit := func(dir string, args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err != nil {
			panic(string(out))
		}
	}

	// Set up bare remote
	runGit(remoteDir, "init", "--bare")

	// Set up working repo
	runGit(workDir, "init")
	runGit(workDir, "config", "user.email", "test@example.com")
	runGit(workDir, "config", "user.name", "Test User")
	runGit(workDir, "remote", "add", "origin", remoteDir)
	runGit(workDir, "commit", "--allow-empty", "-m", "init")
	runGit(workDir, "push", "-u", "origin", "HEAD")

	cleanup = func() {
		_ = os.RemoveAll(workDir)
		_ = os.RemoveAll(remoteDir)
	}
	return workDir, cleanup
}

var _ = Describe("Git", func() {
	var ctx context.Context
	var g git.Git
	var workDir string
	var cleanup func()

	BeforeEach(func() {
		ctx = context.Background()
		workDir, cleanup = initRepo()
		g = git.New(
			workDir,
			&noopMetrics{},
			libtime.NewCurrentDateTime(),
			"",
			git.NewMarkerResolver(workDir),
		)
	})

	AfterEach(func() {
		cleanup()
	})

	Context("ReadFile", func() {
		Context("path validation", func() {
			It("returns error for empty path", func() {
				_, err := g.ReadFile(ctx, "")
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("must not be empty"))
				Expect(errors.Is(err, git.ErrInvalidPath)).To(BeTrue())
			})

			It("returns error for path traversal", func() {
				_, err := g.ReadFile(ctx, "../../../etc/passwd")
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("traversal"))
				Expect(errors.Is(err, git.ErrInvalidPath)).To(BeTrue())
			})

			It("returns error for absolute path", func() {
				_, err := g.ReadFile(ctx, "/absolute/path")
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("absolute"))
				Expect(errors.Is(err, git.ErrInvalidPath)).To(BeTrue())
			})

			It("returns ErrInvalidPath for .git path", func() {
				_, err := g.ReadFile(ctx, ".git/config")
				Expect(err).To(HaveOccurred())
				Expect(errors.Is(err, git.ErrInvalidPath)).To(BeTrue())
			})

			It("returns ErrNotFound for non-existent file", func() {
				_, err := g.ReadFile(ctx, "nonexistent.txt")
				Expect(err).To(MatchError(git.ErrNotFound))
			})
		})
	})

	Context("WriteFile", func() {
		Context("path validation", func() {
			It("returns error for empty path", func() {
				err := g.WriteFile(ctx, "", []byte("content"))
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("must not be empty"))
				Expect(errors.Is(err, git.ErrInvalidPath)).To(BeTrue())
			})

			It("returns error for path traversal", func() {
				err := g.WriteFile(ctx, "../escape.txt", []byte("content"))
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("traversal"))
				Expect(errors.Is(err, git.ErrInvalidPath)).To(BeTrue())
			})

			It("returns error for absolute path", func() {
				err := g.WriteFile(ctx, "/tmp/escape.txt", []byte("content"))
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("absolute"))
				Expect(errors.Is(err, git.ErrInvalidPath)).To(BeTrue())
			})

			It("returns ErrInvalidPath for .git path", func() {
				err := g.WriteFile(ctx, ".git/config", []byte("content"))
				Expect(err).To(HaveOccurred())
				Expect(errors.Is(err, git.ErrInvalidPath)).To(BeTrue())
			})
		})

		Context("round-trip with ReadFile", func() {
			It("writes and reads back file content", func() {
				content := []byte("hello world")
				err := g.WriteFile(ctx, "hello.txt", content)
				Expect(err).NotTo(HaveOccurred())

				got, err := g.ReadFile(ctx, "hello.txt")
				Expect(err).NotTo(HaveOccurred())
				Expect(got).To(Equal(content))
			})

			It("uses create commit message for new file", func() {
				err := g.WriteFile(ctx, "newfile.txt", []byte("new"))
				Expect(err).NotTo(HaveOccurred())

				out, err := exec.Command("git", "-C", workDir, "log", "--oneline", "-1").Output()
				Expect(err).NotTo(HaveOccurred())
				Expect(string(out)).To(ContainSubstring("git-rest: create newfile.txt"))
			})

			It("uses update commit message for existing file", func() {
				err := g.WriteFile(ctx, "existing.txt", []byte("v1"))
				Expect(err).NotTo(HaveOccurred())

				err = g.WriteFile(ctx, "existing.txt", []byte("v2"))
				Expect(err).NotTo(HaveOccurred())

				out, err := exec.Command("git", "-C", workDir, "log", "--oneline", "-1").Output()
				Expect(err).NotTo(HaveOccurred())
				Expect(string(out)).To(ContainSubstring("git-rest: update existing.txt"))
			})

			It("creates intermediate directories", func() {
				err := g.WriteFile(ctx, "a/b/c.txt", []byte("nested"))
				Expect(err).NotTo(HaveOccurred())

				got, err := g.ReadFile(ctx, "a/b/c.txt")
				Expect(err).NotTo(HaveOccurred())
				Expect(got).To(Equal([]byte("nested")))
			})

			It("returns nil on second write with identical body (no-op)", func() {
				Expect(g.WriteFile(ctx, "idempotent.txt", []byte("hello"))).To(Succeed())
				Expect(g.WriteFile(ctx, "idempotent.txt", []byte("hello"))).To(Succeed())
			})

			It("does not create a second commit when content is unchanged", func() {
				Expect(g.WriteFile(ctx, "same.txt", []byte("content"))).To(Succeed())
				Expect(g.WriteFile(ctx, "same.txt", []byte("content"))).To(Succeed())

				out, err := exec.Command("git", "-C", workDir, "log", "--oneline", "--", "same.txt").
					Output()
				Expect(err).NotTo(HaveOccurred())
				lines := strings.Split(strings.TrimSpace(string(out)), "\n")
				var nonEmpty []string
				for _, l := range lines {
					if l != "" {
						nonEmpty = append(nonEmpty, l)
					}
				}
				Expect(
					nonEmpty,
				).To(HaveLen(1), "expected exactly one commit for same.txt, got: %s", string(out))
			})

			It("creates a new commit when content changes after a same-content write", func() {
				Expect(g.WriteFile(ctx, "evolving.txt", []byte("v1"))).To(Succeed())
				Expect(g.WriteFile(ctx, "evolving.txt", []byte("v1"))).To(Succeed()) // no-op
				Expect(g.WriteFile(ctx, "evolving.txt", []byte("v2"))).To(Succeed()) // real update

				out, err := exec.Command("git", "-C", workDir, "log", "--oneline", "--", "evolving.txt").
					Output()
				Expect(err).NotTo(HaveOccurred())
				lines := strings.Split(strings.TrimSpace(string(out)), "\n")
				var nonEmpty []string
				for _, l := range lines {
					if l != "" {
						nonEmpty = append(nonEmpty, l)
					}
				}
				Expect(
					nonEmpty,
				).To(HaveLen(2), "expected create + update commits, got: %s", string(out))
			})
		})

		Context("rollback when staging fails", func() {
			// holdIndexLock makes the next `git add` fail deterministically. The
			// test process holds the file open, as in the pull lock tests above.
			holdIndexLock := func() (*os.File, string) {
				lockPath := filepath.Join(workDir, ".git", "index.lock")
				holder, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
				Expect(err).NotTo(HaveOccurred())
				return holder, lockPath
			}
			releaseLock := func(holder *os.File, lockPath string) {
				Expect(holder.Close()).To(Succeed())
				Expect(os.Remove(lockPath)).To(Succeed())
			}
			expectCleanTree := func() {
				Expect(
					strings.TrimSpace(gitOutputStr(workDir, "status", "--porcelain")),
				).To(BeEmpty())
			}

			It("removes a new file when git add fails, and a retry succeeds", func() {
				holder, lockPath := holdIndexLock()

				err := g.WriteFile(ctx, "ghost.txt", []byte("ghost"))
				Expect(err).To(HaveOccurred())
				Expect(filepath.Join(workDir, "ghost.txt")).NotTo(BeAnExistingFile())

				releaseLock(holder, lockPath)
				expectCleanTree()

				Expect(g.WriteFile(ctx, "ghost.txt", []byte("ghost"))).To(Succeed())
				got, err := g.ReadFile(ctx, "ghost.txt")
				Expect(err).NotTo(HaveOccurred())
				Expect(got).To(Equal([]byte("ghost")))
			})

			It("restores the original content of an existing file when git add fails", func() {
				Expect(g.WriteFile(ctx, "original.txt", []byte("original"))).To(Succeed())
				holder, lockPath := holdIndexLock()

				err := g.WriteFile(ctx, "original.txt", []byte("changed"))
				Expect(err).To(HaveOccurred())
				got, readErr := os.ReadFile(filepath.Join(workDir, "original.txt"))
				Expect(readErr).NotTo(HaveOccurred())
				Expect(got).To(Equal([]byte("original")))

				releaseLock(holder, lockPath)
				expectCleanTree()
			})

			It("removes empty parent directories of a new nested file when git add fails", func() {
				holder, lockPath := holdIndexLock()

				err := g.WriteFile(ctx, "rollback/deep/nested.txt", []byte("nested"))
				Expect(err).To(HaveOccurred())
				Expect(filepath.Join(workDir, "rollback", "deep", "nested.txt")).
					NotTo(BeAnExistingFile())
				Expect(filepath.Join(workDir, "rollback", "deep")).NotTo(BeADirectory())
				Expect(filepath.Join(workDir, "rollback")).NotTo(BeADirectory())

				releaseLock(holder, lockPath)
				expectCleanTree()
			})
		})

		Context("rollback when commit fails", func() {
			It("leaves the tree and index clean and commits only the next write", func() {
				branch := strings.TrimSpace(
					gitOutputStr(workDir, "rev-parse", "--abbrev-ref", "HEAD"),
				)
				refLockPath := filepath.Join(
					workDir, ".git", "refs", "heads", branch+".lock",
				)
				// A live holder on the branch ref lock lets `git add` succeed and
				// makes `git commit` fail when it tries to update the ref.
				holder, err := os.OpenFile(refLockPath, os.O_CREATE|os.O_RDWR, 0o600)
				Expect(err).NotTo(HaveOccurred())

				err = g.WriteFile(ctx, "commit-ghost.txt", []byte("ghost"))
				Expect(err).To(HaveOccurred())
				Expect(filepath.Join(workDir, "commit-ghost.txt")).NotTo(BeAnExistingFile())

				Expect(holder.Close()).To(Succeed())
				Expect(os.Remove(refLockPath)).To(Succeed())

				Expect(
					strings.TrimSpace(gitOutputStr(workDir, "status", "--porcelain")),
				).To(BeEmpty())

				Expect(g.WriteFile(ctx, "commit-real.txt", []byte("real"))).To(Succeed())
				shown := strings.TrimSpace(
					gitOutputStr(workDir, "show", "--name-only", "--format=", "HEAD"),
				)
				Expect(shown).To(Equal("commit-real.txt"))
			})
		})
	})

	Context("WriteFileIfAbsent", func() {
		Context("path validation", func() {
			It("returns error for empty path", func() {
				err := g.WriteFileIfAbsent(ctx, "", []byte("content"))
				Expect(err).To(HaveOccurred())
				Expect(errors.Is(err, git.ErrInvalidPath)).To(BeTrue())
			})

			It("returns error for path traversal", func() {
				err := g.WriteFileIfAbsent(ctx, "../escape.txt", []byte("content"))
				Expect(err).To(HaveOccurred())
				Expect(errors.Is(err, git.ErrInvalidPath)).To(BeTrue())
			})
		})

		Context("create-only semantics", func() {
			It("creates a file when the path is free", func() {
				err := g.WriteFileIfAbsent(ctx, "fresh.txt", []byte("hello"))
				Expect(err).NotTo(HaveOccurred())

				got, err := g.ReadFile(ctx, "fresh.txt")
				Expect(err).NotTo(HaveOccurred())
				Expect(got).To(Equal([]byte("hello")))

				out, err := exec.Command("git", "-C", workDir, "log", "--oneline", "-1").Output()
				Expect(err).NotTo(HaveOccurred())
				Expect(string(out)).To(ContainSubstring("git-rest: create fresh.txt"))
			})

			It("returns ErrFileExists and preserves content when the path is occupied", func() {
				Expect(g.WriteFile(ctx, "taken.txt", []byte("original"))).To(Succeed())

				err := g.WriteFileIfAbsent(ctx, "taken.txt", []byte("overwrite"))
				Expect(err).To(HaveOccurred())
				Expect(errors.Is(err, git.ErrFileExists)).To(BeTrue())

				// Original content intact, no new commit on the path.
				got, err := g.ReadFile(ctx, "taken.txt")
				Expect(err).NotTo(HaveOccurred())
				Expect(got).To(Equal([]byte("original")))

				out, err := exec.Command("git", "-C", workDir, "log", "--oneline", "--", "taken.txt").
					Output()
				Expect(err).NotTo(HaveOccurred())
				lines := strings.Split(strings.TrimSpace(string(out)), "\n")
				var nonEmpty []string
				for _, l := range lines {
					if l != "" {
						nonEmpty = append(nonEmpty, l)
					}
				}
				Expect(
					nonEmpty,
				).To(HaveLen(1), "expected only the create commit, got: %s", string(out))
			})

			It("creates intermediate directories", func() {
				err := g.WriteFileIfAbsent(ctx, "x/y/z.txt", []byte("nested"))
				Expect(err).NotTo(HaveOccurred())

				got, err := g.ReadFile(ctx, "x/y/z.txt")
				Expect(err).NotTo(HaveOccurred())
				Expect(got).To(Equal([]byte("nested")))
			})
		})
	})

	Context("missing frontmatter guard", func() {
		const withFrontmatter = "---\ntitle: t\n---\nbody\n"

		readBack := func(path string) []byte {
			content, err := os.ReadFile(filepath.Join(workDir, path))
			Expect(err).NotTo(HaveOccurred())
			return content
		}

		commitCountFor := func(path string) int {
			out, err := exec.Command("git", "-C", workDir, "log", "--oneline", "--", path).Output()
			Expect(err).NotTo(HaveOccurred())
			count := 0
			for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
				if line != "" {
					count++
				}
			}
			return count
		}

		DescribeTable(
			"refuses to overwrite an existing task file without frontmatter",
			func(path string, overwrite []byte) {
				original := []byte(withFrontmatter)
				Expect(g.WriteFile(ctx, path, original)).To(Succeed())

				err := g.WriteFile(ctx, path, overwrite)
				Expect(err).To(HaveOccurred())
				Expect(errors.Is(err, git.ErrMissingFrontmatter)).To(BeTrue())
				Expect(err.Error()).To(ContainSubstring(path))
				Expect(readBack(path)).To(Equal(original))
				Expect(commitCountFor(path)).To(Equal(1))
			},
			Entry(
				"25 Tasks directory",
				"25 Tasks/task-a.md",
				[]byte("error: something went wrong"),
			),
			Entry("tasks directory", "tasks/task-b.md", []byte("error: something went wrong")),
			Entry("empty body", "tasks/task-c.md", []byte("")),
		)

		It("allows an overwrite that carries frontmatter", func() {
			path := "25 Tasks/task-d.md"
			Expect(g.WriteFile(ctx, path, []byte(withFrontmatter))).To(Succeed())

			updated := []byte("---\ntitle: updated\n---\nnew body\n")
			Expect(g.WriteFile(ctx, path, updated)).To(Succeed())
			Expect(readBack(path)).To(Equal(updated))
		})

		It("allows a frontmatter-less write to a new task path", func() {
			path := "tasks/task-new.md"
			content := []byte("error: fresh")
			Expect(g.WriteFile(ctx, path, content)).To(Succeed())
			Expect(readBack(path)).To(Equal(content))
		})

		It("allows a frontmatter-less overwrite outside a task directory", func() {
			path := "README.md"
			Expect(g.WriteFile(ctx, path, []byte("# readme\n"))).To(Succeed())

			content := []byte("error: replaced")
			Expect(g.WriteFile(ctx, path, content)).To(Succeed())
			Expect(readBack(path)).To(Equal(content))

			out, err := exec.Command("git", "-C", workDir, "log", "--oneline", "-1").Output()
			Expect(err).NotTo(HaveOccurred())
			Expect(string(out)).To(ContainSubstring("git-rest: update README.md"))
		})
	})

	Context("DeleteFile", func() {
		Context("path validation", func() {
			It("returns error for empty path", func() {
				err := g.DeleteFile(ctx, "")
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("must not be empty"))
				Expect(errors.Is(err, git.ErrInvalidPath)).To(BeTrue())
			})

			It("returns error for path traversal", func() {
				err := g.DeleteFile(ctx, "../../../etc/passwd")
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("traversal"))
				Expect(errors.Is(err, git.ErrInvalidPath)).To(BeTrue())
			})

			It("returns ErrInvalidPath for .git path", func() {
				err := g.DeleteFile(ctx, ".git/config")
				Expect(err).To(HaveOccurred())
				Expect(errors.Is(err, git.ErrInvalidPath)).To(BeTrue())
			})
		})

		It("returns nil for a non-existent file (idempotent delete)", func() {
			err := g.DeleteFile(ctx, "doesnotexist.txt")
			Expect(err).To(BeNil())
		})

		It("returns nil on second delete of the same file (idempotent delete)", func() {
			Expect(g.WriteFile(ctx, "gone.txt", []byte("bye"))).To(Succeed())
			Expect(g.DeleteFile(ctx, "gone.txt")).To(Succeed())
			Expect(g.DeleteFile(ctx, "gone.txt")).To(Succeed())
		})

		It("deletes an existing file and uses delete commit message", func() {
			err := g.WriteFile(ctx, "todelete.txt", []byte("bye"))
			Expect(err).NotTo(HaveOccurred())

			err = g.DeleteFile(ctx, "todelete.txt")
			Expect(err).NotTo(HaveOccurred())

			_, err = g.ReadFile(ctx, "todelete.txt")
			Expect(err).To(MatchError(git.ErrNotFound))

			out, err := exec.Command("git", "-C", workDir, "log", "--oneline", "-1").Output()
			Expect(err).NotTo(HaveOccurred())
			Expect(string(out)).To(ContainSubstring("git-rest: delete todelete.txt"))
		})
	})

	Context("ListFiles", func() {
		BeforeEach(func() {
			err := g.WriteFile(ctx, "README.md", []byte("readme"))
			Expect(err).NotTo(HaveOccurred())
			err = g.WriteFile(ctx, "main.go", []byte("package main"))
			Expect(err).NotTo(HaveOccurred())
			err = g.WriteFile(ctx, "docs/guide.md", []byte("guide"))
			Expect(err).NotTo(HaveOccurred())
		})

		It("returns all files when pattern is empty", func() {
			files, err := g.ListFiles(ctx, "")
			Expect(err).NotTo(HaveOccurred())
			Expect(files).To(ContainElements("README.md", "main.go", "docs/guide.md"))
		})

		It("returns only .md files when pattern is *.md", func() {
			files, err := g.ListFiles(ctx, "*.md")
			Expect(err).NotTo(HaveOccurred())
			Expect(files).To(ContainElement("README.md"))
			Expect(files).NotTo(ContainElement("main.go"))
		})

		Context("invalid glob pattern", func() {
			It("returns an error", func() {
				_, err := g.ListFiles(ctx, "[invalid")
				Expect(err).To(HaveOccurred())
			})
		})
	})

	Context("Status", func() {
		It("returns Clean=true and NoPushPending=true on a clean synced repo", func() {
			s, err := g.Status(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(s.Clean).To(BeTrue())
			Expect(s.NoPushPending).To(BeTrue())
		})

		It("returns Clean=false when there are uncommitted changes", func() {
			// Write a file directly without committing
			err := os.WriteFile(filepath.Join(workDir, "dirty.txt"), []byte("dirty"), 0600)
			Expect(err).NotTo(HaveOccurred())

			// Stage but do not commit
			cmd := exec.Command("git", "add", "dirty.txt")
			cmd.Dir = workDir
			Expect(cmd.Run()).To(Succeed())

			s, err := g.Status(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(s.Clean).To(BeFalse())
		})
	})

	Context("Pull", func() {
		It("succeeds on a repo with a configured remote", func() {
			err := g.Pull(ctx)
			Expect(err).NotTo(HaveOccurred())
		})
	})
})

var _ = Describe("Git with non-existent repo path", func() {
	var ctx context.Context
	var brokenGit git.Git

	BeforeEach(func() {
		ctx = context.Background()
		brokenGit = git.New(
			"/nonexistent/path/that/does/not/exist",
			&noopMetrics{},
			libtime.NewCurrentDateTime(),
			"",
			git.NewMarkerResolver("/nonexistent/path/that/does/not/exist"),
		)
	})

	It("ListFiles returns error", func() {
		_, err := brokenGit.ListFiles(ctx, "")
		Expect(err).To(HaveOccurred())
	})

	It("Pull returns error", func() {
		err := brokenGit.Pull(ctx)
		Expect(err).To(HaveOccurred())
	})

	It("Status returns error", func() {
		_, err := brokenGit.Status(ctx)
		Expect(err).To(HaveOccurred())
	})
})

var _ = Describe("Git SSH key", func() {
	var ctx context.Context

	BeforeEach(func() {
		ctx = context.Background()
	})

	Context("SSH key path empty", func() {
		It("does not set GIT_SSH_COMMAND environment variable", func() {
			workDir, cleanup := initRepo()
			defer cleanup()
			g := git.New(
				workDir,
				&noopMetrics{},
				libtime.NewCurrentDateTime(),
				"",
				git.NewMarkerResolver(workDir),
			)
			// Pull succeeds without GIT_SSH_COMMAND set
			err := g.Pull(ctx)
			Expect(err).NotTo(HaveOccurred())
		})
	})

	Context("SSH key path set to a valid file", func() {
		It("succeeds when key file exists", func() {
			workDir, cleanup := initRepo()
			defer cleanup()

			keyFile, err := os.CreateTemp("", "ssh-key-*")
			Expect(err).NotTo(HaveOccurred())
			defer func() { _ = os.Remove(keyFile.Name()) }()
			_ = keyFile.Close()

			g := git.New(
				workDir,
				&noopMetrics{},
				libtime.NewCurrentDateTime(),
				git.SSHKeyPath(keyFile.Name()),
				git.NewMarkerResolver(workDir),
			)
			// Pull will use GIT_SSH_COMMAND; the local file:// remote doesn't need SSH, so it still works
			err = g.Pull(ctx)
			Expect(err).NotTo(HaveOccurred())
		})
	})
})

var _ = Describe("Git Clone", func() {
	var ctx context.Context

	BeforeEach(func() {
		ctx = context.Background()
	})

	It("clones a local bare remote into an existing empty directory", func() {
		remoteDir, err := os.MkdirTemp("", "git-remote-clone-*")
		Expect(err).NotTo(HaveOccurred())
		defer func() { _ = os.RemoveAll(remoteDir) }()
		runGit(remoteDir, "init", "--bare")

		// workDir exists but is empty (no .git)
		workDir, err := os.MkdirTemp("", "git-work-clone-*")
		Expect(err).NotTo(HaveOccurred())
		defer func() { _ = os.RemoveAll(workDir) }()
		// Clone into a subdir so the repo name is deterministic
		targetDir := filepath.Join(workDir, "repo")
		g := git.New(
			targetDir,
			&noopMetrics{},
			libtime.NewCurrentDateTime(),
			"",
			git.NewMarkerResolver(targetDir),
		)

		err = g.Clone(ctx, git.RemoteURL(remoteDir))
		Expect(err).NotTo(HaveOccurred())
		_, err = os.Stat(filepath.Join(targetDir, ".git"))
		Expect(err).NotTo(HaveOccurred())
	})

	It("returns error when remote URL is invalid", func() {
		workDir, err := os.MkdirTemp("", "git-work-clone-fail-*")
		Expect(err).NotTo(HaveOccurred())
		defer func() { _ = os.RemoveAll(workDir) }()
		targetDir := filepath.Join(workDir, "repo")
		g := git.New(
			targetDir,
			&noopMetrics{},
			libtime.NewCurrentDateTime(),
			"",
			git.NewMarkerResolver(targetDir),
		)

		err = g.Clone(ctx, git.RemoteURL("/nonexistent/path/that/does/not/exist"))
		Expect(err).To(HaveOccurred())
	})
})

var _ = Describe("Git with no remote configured", func() {
	var ctx context.Context
	var noRemoteDir string
	var noRemoteGit git.Git

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		noRemoteDir, err = os.MkdirTemp("", "git-no-remote-*")
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = os.RemoveAll(noRemoteDir) })

		runGit(noRemoteDir, "init")
		runGit(noRemoteDir, "config", "user.email", "test@test.com")
		runGit(noRemoteDir, "config", "user.name", "Test")
		noRemoteGit = git.New(
			noRemoteDir,
			&noopMetrics{},
			libtime.NewCurrentDateTime(),
			"",
			git.NewMarkerResolver(noRemoteDir),
		)
	})

	It("Pull succeeds and skips when no remote configured", func() {
		err := noRemoteGit.Pull(ctx)
		Expect(err).NotTo(HaveOccurred())
	})

	It("WriteFile succeeds without pushing when no remote configured", func() {
		// Write a file — should commit locally without error
		err := noRemoteGit.WriteFile(ctx, "local.txt", []byte("local content"))
		Expect(err).NotTo(HaveOccurred())

		// File must be readable
		content, err := noRemoteGit.ReadFile(ctx, "local.txt")
		Expect(err).NotTo(HaveOccurred())
		Expect(content).To(Equal([]byte("local content")))

		// Commit must exist in git log
		out, err := exec.Command("git", "-C", noRemoteDir, "log", "--oneline", "-1").Output()
		Expect(err).NotTo(HaveOccurred())
		Expect(string(out)).To(ContainSubstring("git-rest: create local.txt"))
	})

	It("DeleteFile succeeds without pushing when no remote configured", func() {
		// Create a file first
		err := noRemoteGit.WriteFile(ctx, "todelete.txt", []byte("bye"))
		Expect(err).NotTo(HaveOccurred())

		// Delete it — should commit locally without error
		err = noRemoteGit.DeleteFile(ctx, "todelete.txt")
		Expect(err).NotTo(HaveOccurred())

		// File must be gone
		_, err = noRemoteGit.ReadFile(ctx, "todelete.txt")
		Expect(err).To(MatchError(git.ErrNotFound))
	})

	It("Status sets NoPushPending=true when no upstream", func() {
		s, err := noRemoteGit.Status(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(s.NoPushPending).To(BeTrue())
	})
})

var _ = Describe("Git Init", func() {
	var ctx context.Context

	BeforeEach(func() {
		ctx = context.Background()
	})

	It("initialises a git repository in an existing empty directory", func() {
		dir, err := os.MkdirTemp("", "git-init-*")
		Expect(err).NotTo(HaveOccurred())
		defer func() { _ = os.RemoveAll(dir) }()

		g := git.New(
			dir,
			&noopMetrics{},
			libtime.NewCurrentDateTime(),
			"",
			git.NewMarkerResolver(dir),
		)
		err = g.Init(ctx)
		Expect(err).NotTo(HaveOccurred())
		_, err = os.Stat(filepath.Join(dir, ".git"))
		Expect(err).NotTo(HaveOccurred())
	})

	It("returns error when directory does not exist", func() {
		g := git.New(
			"/nonexistent/path/that/does/not/exist/repo",
			&noopMetrics{},
			libtime.NewCurrentDateTime(),
			"",
			git.NewMarkerResolver("/nonexistent/path/that/does/not/exist/repo"),
		)
		err := g.Init(ctx)
		Expect(err).To(HaveOccurred())
	})
})

// setupPullFixture creates a working repo backed by a local bare remote.
// Returns workDir, a function to simulate external pushes, and a cleanup func.
func setupPullFixture() (workDir string, externalPush func(file, content string), cleanup func()) {
	remoteDir, err := os.MkdirTemp("", "git-remote-*")
	if err != nil {
		panic(err)
	}
	workDir, err = os.MkdirTemp("", "git-work-*")
	if err != nil {
		panic(err)
	}

	rg := func(dir string, args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err != nil {
			panic(string(out))
		}
	}

	rg(remoteDir, "init", "--bare")
	rg(workDir, "init")
	rg(workDir, "config", "user.email", "test@example.com")
	rg(workDir, "config", "user.name", "Test User")
	rg(workDir, "remote", "add", "origin", remoteDir)
	rg(workDir, "commit", "--allow-empty", "-m", "init")
	rg(workDir, "push", "-u", "origin", "HEAD")

	externalPush = func(file, content string) {
		extDir, err := os.MkdirTemp("", "git-ext-*")
		if err != nil {
			panic(err)
		}
		defer func() { _ = os.RemoveAll(extDir) }()
		rg(extDir, "clone", remoteDir, ".")
		rg(extDir, "config", "user.email", "ext@example.com")
		rg(extDir, "config", "user.name", "External")
		if err := os.WriteFile(filepath.Join(extDir, file), []byte(content), 0600); err != nil {
			panic(err)
		}
		rg(extDir, "add", file)
		rg(extDir, "commit", "-m", "external: "+file)
		rg(extDir, "push", "origin")
	}

	cleanup = func() {
		_ = os.RemoveAll(workDir)
		_ = os.RemoveAll(remoteDir)
	}
	return
}

// setupRescueFixture creates a working repo backed by a local bare remote whose
// initial commit tracks tasks/x.md, tasks/doomed.md and .gitignore. Returns
// workDir, a function that advances the remote with a commit touching
// tasks/x.md, a function that dirties the working tree in all four shapes, the
// bare remote path (for hook installation), and a cleanup func.
func setupRescueFixture() (
	workDir string,
	advanceRemote func(),
	dirtyTree func(),
	remoteDir string,
	cleanup func(),
) {
	remoteDir, err := os.MkdirTemp("", "git-remote-rescue-*")
	Expect(err).NotTo(HaveOccurred())
	workDir, err = os.MkdirTemp("", "git-work-rescue-*")
	Expect(err).NotTo(HaveOccurred())

	rg := func(dir string, args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		out, e := cmd.CombinedOutput()
		Expect(e).NotTo(HaveOccurred(), "git %v: %s", args, string(out))
	}

	rg(remoteDir, "init", "--bare")
	rg(workDir, "init")
	rg(workDir, "config", "user.email", "test@example.com")
	rg(workDir, "config", "user.name", "Test User")
	rg(workDir, "remote", "add", "origin", remoteDir)

	Expect(os.MkdirAll(filepath.Join(workDir, "tasks"), 0o750)).To(Succeed())
	Expect(os.WriteFile(
		filepath.Join(workDir, "tasks", "x.md"), []byte("line one\n"), 0o600,
	)).To(Succeed())
	Expect(os.WriteFile(
		filepath.Join(workDir, "tasks", "doomed.md"), []byte("gone\n"), 0o600,
	)).To(Succeed())
	Expect(os.WriteFile(
		filepath.Join(workDir, ".gitignore"), []byte("secrets.env\n"), 0o600,
	)).To(Succeed())
	rg(workDir, "add", "-A")
	rg(workDir, "commit", "-m", "init")
	rg(workDir, "push", "-u", "origin", "HEAD")

	advanceRemote = func() {
		extDir, e := os.MkdirTemp("", "git-ext-rescue-*")
		Expect(e).NotTo(HaveOccurred())
		defer func() { _ = os.RemoveAll(extDir) }()
		rg(extDir, "clone", remoteDir, ".")
		rg(extDir, "config", "user.email", "ext@example.com")
		rg(extDir, "config", "user.name", "External")
		Expect(os.WriteFile(
			filepath.Join(extDir, "tasks", "x.md"), []byte("line one\nline two\n"), 0o600,
		)).To(Succeed())
		rg(extDir, "add", "-A")
		rg(extDir, "commit", "-m", "external: touches x")
		rg(extDir, "push", "origin")
	}

	dirtyTree = func() {
		Expect(os.WriteFile(
			filepath.Join(workDir, "tasks", "x.md"),
			[]byte("line one\nLOCAL UNCOMMITTED EDIT\n"),
			0o600,
		)).To(Succeed())
		Expect(os.WriteFile(
			filepath.Join(workDir, "tasks", "scratch.md"), []byte("scratch\n"), 0o600,
		)).To(Succeed())
		Expect(os.WriteFile(
			filepath.Join(workDir, "secrets.env"), []byte("secret\n"), 0o600,
		)).To(Succeed())
		rg(workDir, "rm", "-q", "tasks/doomed.md")
	}

	cleanup = func() {
		_ = os.RemoveAll(workDir)
		_ = os.RemoveAll(remoteDir)
	}
	return
}

// writeLocalCommit stages and commits a new file in workDir without pushing.
func writeLocalCommit(workDir, file, content string) {
	if err := os.WriteFile(filepath.Join(workDir, file), []byte(content), 0600); err != nil {
		panic(err)
	}
	runGit(workDir, "add", file)
	runGit(workDir, "commit", "-m", "local: "+file)
}

// gitOutputStr runs a git command in dir and returns combined output as a string. Panics on error.
func gitOutputStr(dir string, args ...string) string {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		panic(string(out))
	}
	return string(out)
}

// setupQuarantineFixture creates a working repo backed by a local bare remote
// pre-seeded with fileCount markdown files. Returns workDir, two closures
// (localEdit commits a divergent version of one file locally; externalPush
// pushes a divergent version of one file from a temp clone), the seed file
// list, and a cleanup func.
//
// Use pattern in tests:
//
//	workDir, localEdit, externalPush, seedFiles, cleanup := setupQuarantineFixture(11)
//	defer cleanup()
//	for i, f := range seedFiles {
//	    externalPush(f, fmt.Sprintf("---\nshared: remote-%d\n---\nremote body %d\n", i, i)) // diverge remote
//	}
//	for i, f := range seedFiles {
//	    localEdit(f, fmt.Sprintf("---\nshared: local-%d\n---\nlocal body %d\n", i, i))       // diverge local differently
//	}
//	// Now g.Pull(ctx) produces fileCount conflicts.
func setupQuarantineFixture(fileCount int) (
	workDir string,
	localEdit func(file, content string),
	externalPush func(file, content string),
	seedFiles []string,
	cleanup func(),
) {
	remoteDir, err := os.MkdirTemp("", "git-remote-quarantine-*")
	Expect(err).NotTo(HaveOccurred())
	workDir, err = os.MkdirTemp("", "git-work-quarantine-*")
	Expect(err).NotTo(HaveOccurred())

	rg := func(dir string, args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		out, e := cmd.CombinedOutput()
		Expect(e).NotTo(HaveOccurred(), "%s %v: %s", "git", args, string(out))
	}

	rg(remoteDir, "init", "--bare", "-b", "main")
	rg(workDir, "init", "-b", "main")
	rg(workDir, "config", "user.email", "test@example.com")
	rg(workDir, "config", "user.name", "Test")
	rg(workDir, "remote", "add", "origin", remoteDir)

	// Seed fileCount markdown files on main and push to origin.
	seedFiles = make([]string, 0, fileCount)
	for i := 0; i < fileCount; i++ {
		name := fmt.Sprintf("note-%02d.md", i)
		seedFiles = append(seedFiles, name)
		abs := filepath.Join(workDir, name)
		fm := fmt.Sprintf("key%d: 1\nshared: base\n", i)
		body := fmt.Sprintf("body %d base\n", i)
		content := "---\n" + fm + "---\n" + body
		Expect(os.WriteFile(abs, []byte(content), 0o600)).To(Succeed())
		rg(workDir, "add", "--", name)
	}
	rg(workDir, "commit", "-q", "-m", "seed")
	rg(workDir, "push", "-u", "origin", "main")

	// localEdit: write a divergent version of one file locally and commit
	// (does not push). Pair with externalPush for the same file to create
	// a real merge conflict.
	localEdit = func(file, content string) {
		abs := filepath.Join(workDir, file)
		Expect(os.WriteFile(abs, []byte(content), 0o600)).To(Succeed())
		rg(workDir, "add", "--", file)
		rg(workDir, "commit", "-q", "-m", "local: "+file)
	}

	// externalPush: clone the bare remote, change one file, commit, push.
	externalPush = func(file, content string) {
		extDir, err := os.MkdirTemp("", "git-ext-quarantine-*")
		Expect(err).NotTo(HaveOccurred())
		defer func() { _ = os.RemoveAll(extDir) }()
		rg(extDir, "clone", remoteDir, ".")
		rg(extDir, "config", "user.email", "ext@example.com")
		rg(extDir, "config", "user.name", "External")
		abs := filepath.Join(extDir, file)
		Expect(os.WriteFile(abs, []byte(content), 0o600)).To(Succeed())
		rg(extDir, "add", "--", file)
		rg(extDir, "commit", "-q", "-m", "external: "+file)
		rg(extDir, "push", "origin", "main")
	}

	cleanup = func() {
		_ = os.RemoveAll(workDir)
		_ = os.RemoveAll(remoteDir)
	}
	return workDir, localEdit, externalPush, seedFiles, cleanup
}

// gatherQuarantinedFiles returns the current value of the process-global
// git_rest_quarantined_files_total counter. Returns 0 if the counter is not yet
// registered. Used by the per-file quarantine tests to capture a baseline before
// Pull and assert on the delta afterwards (so the test is order-independent with
// other tests in the suite that may also touch the counter).
func gatherQuarantinedFiles() float64 {
	mfs, err := prometheus.DefaultGatherer.Gather()
	Expect(err).NotTo(HaveOccurred())
	for _, mf := range mfs {
		if mf.GetName() != "git_rest_quarantined_files_total" {
			continue
		}
		for _, m := range mf.GetMetric() {
			return m.GetCounter().GetValue()
		}
	}
	return 0
}

// gatherQuarantinedBacklog returns the current value of the process-global
// git_rest_quarantined_backlog gauge. Returns 0 if the gauge is not registered.
func gatherQuarantinedBacklog() float64 {
	mfs, err := prometheus.DefaultGatherer.Gather()
	Expect(err).NotTo(HaveOccurred())
	for _, mf := range mfs {
		if mf.GetName() != "git_rest_quarantined_backlog" {
			continue
		}
		for _, m := range mf.GetMetric() {
			return m.GetGauge().GetValue()
		}
	}
	return 0
}

// hasResolverFailureSeries reports whether
// git_rest_resolver_failures_total{category=<category>} is present in the
// process-global registry at all. gatherResolverFailure returns 0 both for a
// series that is absent and for one that is present with value 0, so the
// pre-initialisation assertion in AC4 needs this separate presence check —
// without it, an implementation that forgets the init() slice entry passes.
func hasResolverFailureSeries(category string) bool {
	mfs, err := prometheus.DefaultGatherer.Gather()
	Expect(err).NotTo(HaveOccurred())
	for _, mf := range mfs {
		if mf.GetName() != "git_rest_resolver_failures_total" {
			continue
		}
		for _, m := range mf.GetMetric() {
			for _, l := range m.GetLabel() {
				if l.GetName() == "category" && l.GetValue() == category {
					return true
				}
			}
		}
	}
	return false
}

// gatherResolverFailure returns the current value of
// git_rest_resolver_failures_total{category=<category>} from the process-global
// registry. Returns 0 when the series is absent. Used to assert a delta around a
// single Pull, because sibling specs in the same binary also increment the counter.
func gatherResolverFailure(category string) float64 {
	mfs, err := prometheus.DefaultGatherer.Gather()
	Expect(err).NotTo(HaveOccurred())
	for _, mf := range mfs {
		if mf.GetName() != "git_rest_resolver_failures_total" {
			continue
		}
		for _, m := range mf.GetMetric() {
			for _, l := range m.GetLabel() {
				if l.GetName() == "category" && l.GetValue() == category {
					return m.GetCounter().GetValue()
				}
			}
		}
	}
	return 0
}

// gatherMergeOutcome returns the current value of
// git_rest_merge_outcome_total{result=<result>} from the process-global registry.
// Returns 0 when the series is absent. Used to assert that a pull recorded no
// aborted outcome, as a delta around a single Pull, because sibling specs in the
// same binary also increment the counter.
func gatherMergeOutcome(result string) float64 {
	mfs, err := prometheus.DefaultGatherer.Gather()
	Expect(err).NotTo(HaveOccurred())
	for _, mf := range mfs {
		if mf.GetName() != "git_rest_merge_outcome_total" {
			continue
		}
		for _, m := range mf.GetMetric() {
			for _, l := range m.GetLabel() {
				if l.GetName() == "result" && l.GetValue() == result {
					return m.GetCounter().GetValue()
				}
			}
		}
	}
	return 0
}

// setupQuarantineFixturePaths is the explicit-seed sibling of
// setupQuarantineFixture: it seeds the given repo-relative paths (creating parent
// directories) on a fresh repo backed by a local bare remote, then returns the same
// closure pair — localEdit commits a divergent version of one path locally,
// externalPush pushes a divergent version of one path from a temp clone. Use both
// closures on the same path to create a real merge conflict.
func setupQuarantineFixturePaths(seedPaths []string) (
	workDir string,
	localEdit func(file, content string),
	externalPush func(file, content string),
	cleanup func(),
) {
	remoteDir, err := os.MkdirTemp("", "git-remote-nested-*")
	Expect(err).NotTo(HaveOccurred())
	workDir, err = os.MkdirTemp("", "git-work-nested-*")
	Expect(err).NotTo(HaveOccurred())

	rg := func(dir string, args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		out, e := cmd.CombinedOutput()
		Expect(e).NotTo(HaveOccurred(), "%s %v: %s", "git", args, string(out))
	}

	rg(remoteDir, "init", "--bare", "-b", "main")
	rg(workDir, "init", "-b", "main")
	rg(workDir, "config", "user.email", "test@example.com")
	rg(workDir, "config", "user.name", "Test")
	rg(workDir, "remote", "add", "origin", remoteDir)

	for _, p := range seedPaths {
		abs := filepath.Join(workDir, p)
		Expect(os.MkdirAll(filepath.Dir(abs), 0o750)).To(Succeed())
		// 0o644, not 0o600: git rewrites a conflicted file with the index mode
		// (100644) during the merge, and `git checkout --ours` writes that index mode
		// back into the working tree — so a 0o600 seed makes the post-skip mode
		// assertion in the AC1 spec fail at the container's umask 022 (it would pass
		// at 077, where both sides land on 0600, which is exactly why the seed must
		// not depend on the umask).
		Expect(
			os.WriteFile(abs, []byte("---\nshared: base\n---\nbase body\n"), 0o644),
		).To(Succeed())
		rg(workDir, "add", "--", p)
	}
	rg(workDir, "commit", "-q", "-m", "seed")
	rg(workDir, "push", "-u", "origin", "main")

	localEdit = func(file, content string) {
		abs := filepath.Join(workDir, file)
		// Mode is ignored on an existing file; 0o644 keeps the fixture uniform so
		// no reader mistakes 0o600 for something the mode assertion depends on.
		Expect(os.WriteFile(abs, []byte(content), 0o644)).To(Succeed())
		rg(workDir, "add", "--", file)
		rg(workDir, "commit", "-q", "-m", "local: "+file)
	}

	externalPush = func(file, content string) {
		extDir, err := os.MkdirTemp("", "git-ext-nested-*")
		Expect(err).NotTo(HaveOccurred())
		defer func() { _ = os.RemoveAll(extDir) }()
		rg(extDir, "clone", remoteDir, ".")
		rg(extDir, "config", "user.email", "ext@example.com")
		rg(extDir, "config", "user.name", "External")
		abs := filepath.Join(extDir, file)
		Expect(os.WriteFile(abs, []byte(content), 0o644)).To(Succeed())
		rg(extDir, "add", "--", file)
		rg(extDir, "commit", "-q", "-m", "external: "+file)
		rg(extDir, "push", "origin", "main")
	}

	cleanup = func() {
		_ = os.RemoveAll(workDir)
		_ = os.RemoveAll(remoteDir)
	}
	return workDir, localEdit, externalPush, cleanup
}

var _ = Describe("Pull state machine", func() {
	var (
		workDir      string
		externalPush func(file, content string)
		pullCleanup  func()
		fakeMetrics  *mocks.FakeMetrics
		pg           git.Git
		ctx          context.Context
	)

	BeforeEach(func() {
		ctx = context.Background()
		workDir, externalPush, pullCleanup = setupPullFixture()
		fakeMetrics = &mocks.FakeMetrics{}
		pg = git.New(
			workDir,
			fakeMetrics,
			libtime.NewCurrentDateTime(),
			"",
			git.NewMarkerResolver(workDir),
		)
	})

	AfterEach(func() {
		pullCleanup()
	})

	Context("local clean, remote unchanged (no-op)", func() {
		It("returns nil and does not change HEAD", func() {
			headBefore := strings.TrimSpace(gitOutputStr(workDir, "rev-parse", "HEAD"))
			Expect(pg.Pull(ctx)).To(BeNil())
			Expect(
				strings.TrimSpace(gitOutputStr(workDir, "rev-parse", "HEAD")),
			).To(Equal(headBefore))
		})

		It("AC6: the localSHA == remoteSHA no-op path creates no rescue branch", func() {
			before := gatherPullRescues()
			Expect(pg.Pull(ctx)).To(BeNil())
			Expect(strings.TrimSpace(gitOutputStr(
				workDir, "for-each-ref", "--format=%(refname)", "refs/heads/rescue/",
			))).To(BeEmpty())
			Expect(gatherPullRescues() - before).To(Equal(0.0))
		})
	})

	Context("local clean, remote has new commits (fast-forward)", func() {
		BeforeEach(func() {
			externalPush("remote.txt", "from remote\n")
		})

		It("fast-forwards local to include the remote commit", func() {
			Expect(pg.Pull(ctx)).To(BeNil())
			content, err := pg.ReadFile(ctx, "remote.txt")
			Expect(err).To(BeNil())
			Expect(string(content)).To(Equal("from remote\n"))
		})

		It("leaves nothing unpushed", func() {
			Expect(pg.Pull(ctx)).To(BeNil())
			unpushed := strings.TrimSpace(gitOutputStr(workDir, "log", "@{u}..HEAD", "--oneline"))
			Expect(unpushed).To(BeEmpty())
		})

		It("AC4a: a clean fast-forward creates no rescue branch and counts no rescue", func() {
			before := gatherPullRescues()
			Expect(pg.Pull(ctx)).To(BeNil())
			Expect(strings.TrimSpace(gitOutputStr(
				workDir, "for-each-ref", "--format=%(refname)", "refs/heads/rescue/",
			))).To(BeEmpty(), "a clean tree must never be rescued")
			Expect(gatherPullRescues() - before).To(Equal(0.0))
		})
	})

	Context("local ahead, remote unchanged (push)", func() {
		BeforeEach(func() {
			writeLocalCommit(workDir, "local.txt", "local only\n")
		})

		It("pushes the local commit to remote", func() {
			Expect(pg.Pull(ctx)).To(BeNil())
			unpushed := strings.TrimSpace(gitOutputStr(workDir, "log", "@{u}..HEAD", "--oneline"))
			Expect(unpushed).To(BeEmpty())
		})

		It("AC6: the remoteSHA == baseSHA push path creates no rescue branch", func() {
			before := gatherPullRescues()
			Expect(pg.Pull(ctx)).To(BeNil())
			Expect(strings.TrimSpace(gitOutputStr(
				workDir, "for-each-ref", "--format=%(refname)", "refs/heads/rescue/",
			))).To(BeEmpty())
			Expect(gatherPullRescues() - before).To(Equal(0.0))
		})
	})

	Context("diverged, no content conflict (merge+push)", func() {
		BeforeEach(func() {
			externalPush("remote.txt", "from remote\n")
			writeLocalCommit(workDir, "local.txt", "local only\n")
		})

		It("AC1: merges and pushes, producing a merge commit with both files", func() {
			Expect(pg.Pull(ctx)).To(BeNil())
			log := gitOutputStr(workDir, "log", "--oneline")
			Expect(log).To(ContainSubstring("remote.txt"), "remote commit must be in log")
			Expect(log).To(ContainSubstring("local.txt"), "local commit must be in log")
			Expect(log).To(ContainSubstring("Merge"), "merge commit must be present")
		})

		It("AC1: increments merge outcome clean counter exactly once", func() {
			Expect(pg.Pull(ctx)).To(BeNil())
			Expect(fakeMetrics.IncMergeOutcomeCallCount()).To(Equal(1))
			Expect(fakeMetrics.IncMergeOutcomeArgsForCall(0)).To(Equal("clean"))
		})

		It("AC1: leaves nothing unpushed after merge", func() {
			Expect(pg.Pull(ctx)).To(BeNil())
			unpushed := strings.TrimSpace(gitOutputStr(workDir, "log", "@{u}..HEAD", "--oneline"))
			Expect(unpushed).To(BeEmpty())
		})

		It("AC6: spec 006's committed-divergence merge creates no rescue branch", func() {
			before := gatherPullRescues()
			Expect(pg.Pull(ctx)).To(BeNil())
			Expect(strings.TrimSpace(gitOutputStr(
				workDir, "for-each-ref", "--format=%(refname)", "refs/heads/rescue/",
			))).To(BeEmpty())
			Expect(gatherPullRescues() - before).To(Equal(0.0))
		})
	})

	Context("HEAD has no upstream tracking ref", func() {
		BeforeEach(func() {
			runGit(workDir, "branch", "--unset-upstream")
		})

		It("returns an error wrapping 'no upstream configured'", func() {
			err := pg.Pull(ctx)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("no upstream configured"))
		})

		It("does not attempt rebase/push", func() {
			_ = pg.Pull(ctx)
			Expect(fakeMetrics.IncRebaseConflictCallCount()).To(Equal(0))
			Expect(fakeMetrics.IncGitOperationErrorCallCount()).To(BeNumerically(">=", 1))
		})
	})

	Context("fast-forward fails for a reason other than a dirty tree", func() {
		BeforeEach(func() {
			externalPush("remote.txt", "from remote\n")
			// An index.lock held by a live process makes `git merge --ff-only` fail
			// while the working tree itself is clean, so this pins DB1's "every
			// other cause" clause. It must be a real fd holder: the per-cycle lock
			// cleanup removes stale locks and leaves a live holder in place.
			holder, openErr := os.OpenFile(
				filepath.Join(workDir, ".git", "index.lock"), os.O_CREATE|os.O_RDWR, 0o600,
			)
			Expect(openErr).NotTo(HaveOccurred())
			DeferCleanup(func() {
				_ = holder.Close()
				_ = os.Remove(filepath.Join(workDir, ".git", "index.lock"))
			})
		})

		It("AC4b: returns the merge's own error and rescues nothing", func() {
			before := gatherPullRescues()

			logs, restore := captureSlogLogs()
			defer restore()

			err := pg.Pull(ctx)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("fast-forward merge failed"))
			Expect(logs.String()).NotTo(ContainSubstring("rescue branch pushed"))

			Expect(strings.TrimSpace(gitOutputStr(
				workDir, "for-each-ref", "--format=%(refname)", "refs/heads/rescue/",
			))).To(BeEmpty())
			Expect(gatherPullRescues() - before).To(Equal(0.0))
		})
	})

	Context("git status itself fails", func() {
		BeforeEach(func() {
			externalPush("remote.txt", "from remote\n")
			// `git status --porcelain` must fail while `git fetch` and `git rev-parse`
			// still succeed. An unreadable .git/index does NOT qualify: git fetch
			// refreshes the index too, so the pull would abort at the fetch and never
			// reach the merge. An invalid status.showUntrackedFiles value fails ONLY
			// `git status` (verified: fetch and merge ignore it), and the index.lock
			// then fails only the merge. Together they pin AC4(c) exactly: the failing
			// status reports a clean tree, the merge is still attempted, and the
			// merge's own error — not a status error — is what surfaces.
			runGit(workDir, "config", "status.showUntrackedFiles", "bogus")
			// The lock must be held by a live fd so the per-cycle cleanup leaves it
			// in place; a stale lock would be removed and the merge would succeed.
			holder, openErr := os.OpenFile(
				filepath.Join(workDir, ".git", "index.lock"), os.O_CREATE|os.O_RDWR, 0o600,
			)
			Expect(openErr).NotTo(HaveOccurred())
			DeferCleanup(func() {
				_ = holder.Close()
				_ = os.Remove(filepath.Join(workDir, ".git", "index.lock"))
			})
		})

		It("AC4c: still attempts the merge and surfaces the merge's error", func() {
			before := gatherPullRescues()

			logs, restore := captureSlogLogs()
			defer restore()

			err := pg.Pull(ctx)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("fast-forward merge failed"))
			Expect(logs.String()).
				To(ContainSubstring("git status failed before fast-forward"))

			Expect(strings.TrimSpace(gitOutputStr(
				workDir, "for-each-ref", "--format=%(refname)", "refs/heads/rescue/",
			))).To(BeEmpty())
			Expect(gatherPullRescues() - before).To(Equal(0.0))
		})
	})

	Context("diverged, same-line conflict (merge + MarkerResolver)", func() {
		BeforeEach(func() {
			externalPush("conflict.txt", "remote content\n")
			writeLocalCommit(workDir, "conflict.txt", "local content\n")
		})

		It(
			"AC2: Pull returns nil; merge commit message uses the per-file quarantine format",
			func() {
				Expect(pg.Pull(ctx)).To(BeNil())
				commitMsg := strings.TrimSpace(gitOutputStr(workDir, "log", "-1", "--format=%s"))
				Expect(commitMsg).To(HavePrefix("merge: resolved=["))
				Expect(commitMsg).To(ContainSubstring("conflict.txt"))
				Expect(commitMsg).To(MatchRegexp(
					`^merge: resolved=\[[^\]]*\] quarantined=\[\]$`,
				))
			},
		)

		It("AC2: conflict.txt in merge commit contains both versions under markers", func() {
			Expect(pg.Pull(ctx)).To(BeNil())
			// Read file content from the latest merge commit tree (not working tree).
			content := gitOutputStr(workDir, "show", "HEAD:conflict.txt")
			Expect(content).To(ContainSubstring("<<<<<<<"), "must contain open marker")
			Expect(content).To(ContainSubstring("======="), "must contain separator")
			Expect(content).To(ContainSubstring(">>>>>>>"), "must contain close marker")
			Expect(content).To(ContainSubstring("remote content"), "remote version must be present")
			Expect(content).To(ContainSubstring("local content"), "local version must be present")
		})

		It("AC2: increments merge outcome resolved counter exactly once", func() {
			Expect(pg.Pull(ctx)).To(BeNil())
			Expect(fakeMetrics.IncMergeOutcomeCallCount()).To(Equal(1))
			Expect(fakeMetrics.IncMergeOutcomeArgsForCall(0)).To(Equal("resolved"))
		})

		It("AC2: increments conflict paths counter by 1 (one conflicted file)", func() {
			Expect(pg.Pull(ctx)).To(BeNil())
			Expect(fakeMetrics.IncConflictPathsCallCount()).To(Equal(1))
			Expect(fakeMetrics.IncConflictPathsArgsForCall(0)).To(Equal(1))
		})

		It("AC2: nothing unpushed after resolved merge", func() {
			Expect(pg.Pull(ctx)).To(BeNil())
			unpushed := strings.TrimSpace(gitOutputStr(workDir, "log", "@{u}..HEAD", "--oneline"))
			Expect(unpushed).To(BeEmpty())
		})
	})

	Context("diverged, same-line conflict, resolver returns error (AC3 — quarantine path)", func() {
		var stubResolver *mocks.FakeConflictResolver

		BeforeEach(func() {
			externalPush("conflict.txt", "remote content\n")
			writeLocalCommit(workDir, "conflict.txt", "local content\n")

			// Wire a stub resolver that always errors. Per spec, the puller
			// no longer aborts on the first resolver failure — it quarantines
			// the file via git mv (or the read+rm+write+add fallback for
			// conflicted files) and continues the merge.
			stubResolver = &mocks.FakeConflictResolver{}
			stubResolver.ResolveReturns(errors.New("stub resolver failed"))
			pg = git.New(workDir, fakeMetrics, libtime.NewCurrentDateTime(), "", stubResolver)
		})

		It("AC3: Pull returns nil; merge commits with file in quarantined[]", func() {
			Expect(pg.Pull(ctx)).To(BeNil())
			commitMsg := strings.TrimSpace(gitOutputStr(workDir, "log", "-1", "--format=%s"))
			Expect(commitMsg).To(MatchRegexp(
				`^merge: resolved=\[\] quarantined=\[[^\]]*conflict\.txt\]$`,
			))
		})

		It(
			"AC3: resolver-failed file is copied to _conflicts/ and the canonical is restored",
			func() {
				Expect(pg.Pull(ctx)).To(BeNil())
				qGlob, _ := filepath.Glob(
					filepath.Join(workDir, "_conflicts", "conflict.txt.*.quarantined"),
				)
				Expect(
					qGlob,
				).To(HaveLen(1), "exactly one _conflicts/conflict.txt.<ts>.quarantined must exist; got: %v", qGlob)
				canonical, readErr := os.ReadFile(filepath.Join(workDir, "conflict.txt"))
				Expect(readErr).NotTo(HaveOccurred(),
					"the canonical must exist after a resolver-failure quarantine")
				Expect(string(canonical)).To(Equal("local content\n"),
					"the canonical must hold the local pre-merge side after a resolver-failure quarantine")
			},
		)

		It("AC3: repo is clean after committed merge (on branch, no MERGE_HEAD)", func() {
			Expect(pg.Pull(ctx)).To(BeNil())
			_, statErr := os.Stat(filepath.Join(workDir, ".git", "MERGE_HEAD"))
			Expect(
				os.IsNotExist(statErr),
			).To(BeTrue(), ".git/MERGE_HEAD must not exist after committed merge")
			head := strings.TrimSpace(gitOutputStr(workDir, "rev-parse", "--abbrev-ref", "HEAD"))
			Expect(head).NotTo(Equal("HEAD"), "HEAD must be on a branch")
		})

		It("AC3: increments merge outcome resolved counter exactly once", func() {
			Expect(pg.Pull(ctx)).To(BeNil())
			Expect(fakeMetrics.IncMergeOutcomeCallCount()).To(Equal(1))
			Expect(fakeMetrics.IncMergeOutcomeArgsForCall(0)).To(Equal("resolved"))
		})

		It("AC5: seam is genuinely pluggable — stub resolver Resolve was called once", func() {
			Expect(pg.Pull(ctx)).To(BeNil())
			Expect(stubResolver.ResolveCallCount()).To(Equal(1),
				"resolver.Resolve must be called exactly once per conflict merge attempt")
			_, paths := stubResolver.ResolveArgsForCall(0)
			Expect(paths).To(ContainElement("conflict.txt"))
		})
	})

	Context(
		"diverged, 1 of 11 conflicted files has invalid frontmatter (per-file quarantine)",
		func() {
			var (
				corruptPath = "note-00.md"
				workDir     string
				seedFiles   []string
				pgLocal     git.Git
			)
			BeforeEach(func() {
				var localEdit, externalPush func(file, content string)
				var qCleanup func()
				workDir, localEdit, externalPush, seedFiles, qCleanup = setupQuarantineFixture(11)
				DeferCleanup(qCleanup)

				// Push a divergent valid version of every file to the remote.
				for i, f := range seedFiles {
					externalPush(
						f,
						fmt.Sprintf("---\nshared: remote-%d\n---\nremote body %d\n", i, i),
					)
				}
				// Local divergence: invalid YAML on the corrupt file, valid divergence on the 10 clean ones.
				for i, f := range seedFiles {
					if f == corruptPath {
						localEdit(f, "---\nbad: : : colon: storm\n---\nlocal corrupt body\n")
					} else {
						localEdit(
							f,
							fmt.Sprintf("---\nshared: local-%d\n---\nlocal body %d\n", i, i),
						)
					}
				}

				pgLocal = git.New(
					workDir,
					metrics.NewMetrics(),
					libtime.NewCurrentDateTime(),
					"",
					git.NewYAMLMergeResolver(workDir, metrics.NewMetrics()),
				)
			})

			It(
				"AC1-AC6 + AC12: Pull returns nil; 1 file quarantined; 10 resolved; commit message in fixed format",
				func() {
					logs, restore := captureSlogLogs()
					defer restore()

					// AC4 setup: capture the pre-Pull baseline of the process-global counter
					// so the post-Pull assertion is a delta, not an absolute value.
					beforeQuarantined := gatherQuarantinedFiles()
					Expect(pgLocal.Pull(ctx)).To(BeNil())
					afterQuarantined := gatherQuarantinedFiles()
					Expect(afterQuarantined-beforeQuarantined).To(Equal(1.0),
						"git_rest_quarantined_files_total must increment by exactly 1 in this test")

					// AC2: corrupt file is in _conflicts/ tree; the canonical path is
					// restored from HEAD. Spec evidence: filepath.Glob finds exactly one
					// matching quarantine file. The quarantine destination is
					// "_conflicts/note-00.<ts>.md" (the timestamp is inserted
					// BEFORE the final ".md" — see quarantineDestPath in pkg/git/git.go).
					stripped := strings.TrimSuffix(corruptPath, ".md")
					qGlob, _ := filepath.Glob(
						filepath.Join(workDir, "_conflicts", stripped+".*.md"),
					)
					Expect(
						qGlob,
					).To(HaveLen(1), "exactly one _conflicts/<name-without-md>.<ts>.md must exist; got: %v", qGlob)
					canonical, readErr := os.ReadFile(filepath.Join(workDir, corruptPath))
					Expect(readErr).NotTo(HaveOccurred(),
						"the canonical must exist after a resolver-failure quarantine")
					Expect(
						string(canonical),
					).To(Equal("---\nbad: : : colon: storm\n---\nlocal corrupt body\n"),
						"the canonical must be restored to the local pre-merge side after quarantine")

					// AC3: 10 clean files at original paths with merged content (local body preserved).
					for i := 1; i < 11; i++ {
						name := fmt.Sprintf("note-%02d.md", i)
						abs := filepath.Join(workDir, name)
						data, readErr := os.ReadFile(abs)
						Expect(readErr).NotTo(HaveOccurred())
						Expect(string(data)).To(ContainSubstring(fmt.Sprintf("local body %d", i)))
					}

					// AC5: exactly one merge commit on top of pre-test HEAD; clean working tree.
					// The pre-test HEAD is the seed commit (one commit at the start of the test).
					// After Pull, there should be 1 merge commit plus 10+11 = 21 incoming commits.
					// Use git log to count merge commits on the local branch since the test started.
					preTestHead := strings.TrimSpace(gitOutputStr(workDir, "rev-parse", "HEAD@{1}"))
					mergeCount := strings.TrimSpace(
						gitOutputStr(
							workDir,
							"rev-list",
							"--count",
							"--merges",
							"HEAD",
							"^"+preTestHead,
						),
					)
					Expect(mergeCount).To(Equal("1"),
						"expected exactly one merge commit on top of pre-test HEAD, got: %s", mergeCount)
					Expect(strings.TrimSpace(gitOutputStr(workDir, "status", "--porcelain"))).
						To(BeEmpty(), "working tree must be clean after commit")

					// AC6: WARN log line naming the corrupt path and the substring "quarantined".
					logStr := logs.String()
					Expect(logStr).To(ContainSubstring("quarantined conflicted file"))
					Expect(logStr).To(ContainSubstring(corruptPath))

					// AC12: commit message matches the fixed format and lists the corrupt path
					// in quarantined plus all 10 clean paths in resolved (sorted alphabetically).
					commitMsg := strings.TrimSpace(
						gitOutputStr(workDir, "log", "-1", "--format=%s"),
					)
					Expect(commitMsg).To(MatchRegexp(
						`^merge: resolved=\[[^\]]*\] quarantined=\[[^\]]*\]$`,
					))
					Expect(commitMsg).To(ContainSubstring("quarantined=[" + corruptPath + "]"))
					for i := 1; i < 11; i++ {
						name := fmt.Sprintf("note-%02d.md", i)
						Expect(commitMsg).To(ContainSubstring(name),
							"clean path %s must be in commit message", name)
					}
				},
			)

			It(
				"AC2b: a quarantined path is restored to the local pre-merge side while the quarantine copy keeps both sides",
				func() {
					logs, restore := captureSlogLogs()
					defer restore()

					Expect(pgLocal.Pull(ctx)).To(BeNil())

					canonical, readErr := os.ReadFile(filepath.Join(workDir, corruptPath))
					Expect(readErr).NotTo(HaveOccurred(),
						"the canonical must exist after a resolver-failure quarantine")
					Expect(string(canonical)).
						To(Equal("---\nbad: : : colon: storm\n---\nlocal corrupt body\n"),
							"the canonical must be restored to the local pre-merge side after quarantine")

					qGlob, _ := filepath.Glob(
						filepath.Join(workDir, "_conflicts", "note-00.*.md"),
					)
					Expect(qGlob).To(HaveLen(1),
						"exactly one _conflicts/note-00.<ts>.md must exist; got: %v", qGlob)
					qBytes, qErr := os.ReadFile(qGlob[0])
					Expect(qErr).NotTo(HaveOccurred())
					Expect(string(qBytes)).To(ContainSubstring("local corrupt body"),
						"the quarantine copy must preserve the local side")
					Expect(string(qBytes)).To(ContainSubstring("remote body 0"),
						"the quarantine copy must preserve the remote side")

					Expect(strings.TrimSpace(gitOutputStr(workDir, "status", "--porcelain"))).
						To(BeEmpty(), "working tree must be clean after the committed merge")
					_, statErr := os.Stat(filepath.Join(workDir, ".git", "MERGE_HEAD"))
					Expect(os.IsNotExist(statErr)).To(BeTrue(),
						".git/MERGE_HEAD must not exist after the committed merge")

					logStr := logs.String()
					Expect(logStr).To(ContainSubstring("restored canonical after quarantine"))
					Expect(logStr).To(ContainSubstring(corruptPath))
					Expect(
						strings.Count(logStr, "restored canonical after quarantine"),
					).To(Equal(1),
						"exactly one restore INFO line must be emitted per quarantined path")
				},
			)
		},
	)

	Context("diverged, _conflicts/ already exists as a regular file (pathological case)", func() {
		It(
			"AC8: Pull returns wrapped ErrConflictResolutionFailed; working tree is clean; ERROR log is emitted",
			func() {
				workDir, localEdit, externalPush, seedFiles, qCleanup := setupQuarantineFixture(1)
				defer qCleanup()
				pPath := seedFiles[0]

				// Capture slog output to assert the spec's failure-modes detection
				// requirement: ERROR log line is emitted on the `_conflicts/ is a
				// regular file` abort path (mirrors the WARN assertion in the
				// unsafe-path internal test for symmetry).
				logs, restoreLogs := captureSlogLogs()
				defer restoreLogs()

				// Force a single-file conflict with invalid frontmatter so the resolver fails.
				externalPush(pPath, "---\nshared: remote\n---\nremote body\n")
				localEdit(pPath, "---\nbad: : : colon: storm\n---\nlocal body\n")

				// Pre-create _conflicts/ as a regular file to trip the pre-flight stat check.
				conflictPath := filepath.Join(workDir, "_conflicts")
				Expect(os.WriteFile(conflictPath, []byte("not a directory"), 0o600)).To(Succeed())

				pgPath := git.New(
					workDir,
					fakeMetrics,
					libtime.NewCurrentDateTime(),
					"",
					git.NewYAMLMergeResolver(workDir, fakeMetrics),
				)

				err := pgPath.Pull(ctx)
				Expect(err).To(HaveOccurred())
				Expect(errors.Is(err, git.ErrConflictResolutionFailed)).To(BeTrue(),
					"expected wrapped ErrConflictResolutionFailed, got: %v", err)

				// Merge was aborted: no MERGE_HEAD, HEAD is on a branch.
				_, statErr := os.Stat(filepath.Join(workDir, ".git", "MERGE_HEAD"))
				Expect(
					os.IsNotExist(statErr),
				).To(BeTrue(), ".git/MERGE_HEAD must not exist after aborted merge")
				head := strings.TrimSpace(
					gitOutputStr(workDir, "rev-parse", "--abbrev-ref", "HEAD"),
				)
				Expect(head).NotTo(Equal("HEAD"), "HEAD must be on a branch after abort")

				// ERROR log line names the catastrophic config error (spec failure-modes row).
				Expect(logs.String()).To(ContainSubstring("_conflicts/ exists as a regular file"))
				Expect(logs.String()).To(ContainSubstring("level=ERROR"))
			},
		)
	})

	// AC11 (unsafe path) is tested in pkg/git/resolve_conflict_merge_test.go
	// (a separate internal test file in `package git`) because it requires injecting a
	// crafted conflictPaths list (containing "../escape.md") that a real git merge cannot
	// produce. The internal test file calls the unexported resolveConflictPaths helper
	// directly. See requirement 4b below for the file contents.
})

// captureSlogLogs swaps slog.Default() to a buffer-backed text handler for the
// duration of a test. Returns the buffer and a restore func (use with defer).
func captureSlogLogs() (*bytes.Buffer, func()) {
	buf := &bytes.Buffer{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelInfo})))
	return buf, func() { slog.SetDefault(prev) }
}

var _ = Describe("Entry-state recovery", func() {
	var ctx context.Context

	BeforeEach(func() {
		ctx = context.Background()
	})

	Context("AC1: abandoned rebase (.git/rebase-merge/ present)", func() {
		It("aborts the abandoned rebase and completes pull successfully", func() {
			workDir, externalPush, cleanup := setupPullFixture()
			defer cleanup()

			// Non-conflicting divergence: remote pushes remote.txt, local commits local.txt.
			externalPush("remote.txt", "from remote\n")
			writeLocalCommit(workDir, "local.txt", "local only\n")
			runGit(workDir, "fetch")

			// Derive the upstream tracking ref without hardcoding "main".
			upstream := strings.TrimSpace(
				gitOutputStr(workDir, "rev-parse", "--abbrev-ref", "--symbolic-full-name", "@{u}"),
			)

			// Force abandoned-rebase state via --exec false: git pauses the rebase after
			// the first commit (exec failure), leaving .git/rebase-merge/ populated.
			// Since the files don't conflict, after git rebase --abort the re-attempted
			// rebase in Pull will succeed cleanly.
			forceCmd := exec.Command("git", "rebase", "--exec", "false", upstream)
			forceCmd.Dir = workDir
			_ = forceCmd.Run() // error expected — we only want the side-effect

			_, statErr := os.Stat(filepath.Join(workDir, ".git", "rebase-merge"))
			Expect(
				statErr,
			).NotTo(HaveOccurred(), ".git/rebase-merge should exist after --exec false")

			logs, restore := captureSlogLogs()
			defer restore()

			pg := git.New(
				workDir,
				&noopMetrics{},
				libtime.NewCurrentDateTime(),
				"",
				git.NewMarkerResolver(workDir),
			)
			err := pg.Pull(ctx)

			Expect(err).NotTo(HaveOccurred(), "Pull should succeed after aborting abandoned rebase")
			head := strings.TrimSpace(gitOutputStr(workDir, "rev-parse", "--abbrev-ref", "HEAD"))
			Expect(head).NotTo(Equal("HEAD"), "HEAD must be on a branch after recovery")
			u := strings.TrimSpace(
				gitOutputStr(workDir, "rev-parse", "--abbrev-ref", "--symbolic-full-name", "@{u}"),
			)
			Expect(u).To(ContainSubstring("origin/"), "@{u} must resolve after recovery")

			// AC4b: exactly one structured-log line for the recovery.
			logStr := logs.String()
			Expect(strings.Count(logStr, "recovered from abandoned rebase")).To(Equal(1),
				"expected exactly one 'recovered from abandoned rebase' log line, got: %s", logStr)
			Expect(logStr).To(ContainSubstring("branch="), "log line must include branch key")
		})
	})

	Context("AC2: bare detached HEAD (no rebase in progress, origin/HEAD set)", func() {
		It("checks out the default branch, sets upstream, and completes pull", func() {
			// Use git clone so refs/remotes/origin/HEAD is set automatically.
			remoteDir, err := os.MkdirTemp("", "git-remote-*")
			Expect(err).NotTo(HaveOccurred())

			// Seed the bare remote via a temp clone.
			seedDir, seedErr := os.MkdirTemp("", "git-seed-*")
			Expect(seedErr).NotTo(HaveOccurred())
			defer func() { _ = os.RemoveAll(seedDir) }()

			rg := func(dir string, args ...string) {
				cmd := exec.Command("git", args...)
				cmd.Dir = dir
				out, e := cmd.CombinedOutput()
				if e != nil {
					panic(string(out))
				}
			}
			rg(remoteDir, "init", "--bare")
			rg(seedDir, "init")
			rg(seedDir, "config", "user.email", "test@example.com")
			rg(seedDir, "config", "user.name", "Test")
			rg(seedDir, "remote", "add", "origin", remoteDir)
			rg(seedDir, "commit", "--allow-empty", "-m", "init")
			rg(seedDir, "push", "-u", "origin", "HEAD")

			// Clone so origin/HEAD is set automatically (git init+push does NOT set it).
			workDir, wdErr := os.MkdirTemp("", "git-work-*")
			Expect(wdErr).NotTo(HaveOccurred())
			defer func() {
				_ = os.RemoveAll(workDir)
				_ = os.RemoveAll(remoteDir)
			}()
			rg(workDir, "clone", remoteDir, ".")
			rg(workDir, "config", "user.email", "test@example.com")
			rg(workDir, "config", "user.name", "Test")

			// Detach HEAD (simulates operator running `git checkout HEAD --detach`).
			runGit(workDir, "checkout", "--detach", "HEAD")
			Expect(strings.TrimSpace(gitOutputStr(workDir, "rev-parse", "--abbrev-ref", "HEAD"))).
				To(Equal("HEAD"), "fixture sanity: HEAD should be detached before Pull")

			logs, restore := captureSlogLogs()
			defer restore()

			pg := git.New(
				workDir,
				&noopMetrics{},
				libtime.NewCurrentDateTime(),
				"",
				git.NewMarkerResolver(workDir),
			)
			pullErr := pg.Pull(ctx)

			Expect(pullErr).NotTo(HaveOccurred())
			head := strings.TrimSpace(gitOutputStr(workDir, "rev-parse", "--abbrev-ref", "HEAD"))
			Expect(head).NotTo(Equal("HEAD"), "HEAD should be on a branch after recovery")
			u := strings.TrimSpace(
				gitOutputStr(workDir, "rev-parse", "--abbrev-ref", "--symbolic-full-name", "@{u}"),
			)
			Expect(
				u,
			).To(ContainSubstring("origin/"), "@{u} must resolve after detached-HEAD recovery")

			// AC4b: exactly one structured-log line for the recovery.
			logStr := logs.String()
			Expect(strings.Count(logStr, "recovered from detached HEAD")).To(Equal(1),
				"expected exactly one 'recovered from detached HEAD' log line, got: %s", logStr)
			Expect(logStr).To(ContainSubstring("branch="), "log line must include branch key")
		})
	})

	Context("AC3 + AC4d: detached HEAD, refs/remotes/origin/HEAD absent", func() {
		It("returns ErrRepoUnrecoverable and errors.Is matches", func() {
			// setupPullFixture uses git-init+push, NOT git-clone, so origin/HEAD is not set.
			workDir, _, cleanup := setupPullFixture()
			defer cleanup()

			// Detach HEAD; explicitly delete origin/HEAD to guarantee it is absent.
			runGit(workDir, "checkout", "--detach", "HEAD")
			// git remote set-head --delete is idempotent (ok if ref didn't exist).
			delCmd := exec.Command("git", "remote", "set-head", "origin", "--delete")
			delCmd.Dir = workDir
			_ = delCmd.Run()

			pg := git.New(
				workDir,
				&noopMetrics{},
				libtime.NewCurrentDateTime(),
				"",
				git.NewMarkerResolver(workDir),
			)
			pullErr := pg.Pull(ctx)

			Expect(pullErr).To(HaveOccurred())
			Expect(errors.Is(pullErr, git.ErrRepoUnrecoverable)).To(BeTrue(),
				"expected ErrRepoUnrecoverable, got: %v", pullErr)
		})
	})

	Context("unresolvable HEAD", func() {
		It("returns ErrRepoUnrecoverable instead of an untyped upstream error", func() {
			workDir, _, cleanup := setupPullFixture()
			defer cleanup()

			// A repository whose HEAD cannot be resolved has no usable HEAD ref.
			Expect(os.Remove(filepath.Join(workDir, ".git", "HEAD"))).To(Succeed())

			pg := git.New(
				workDir,
				&noopMetrics{},
				libtime.NewCurrentDateTime(),
				"",
				git.NewMarkerResolver(workDir),
			)
			pullErr := pg.Pull(ctx)

			Expect(pullErr).To(HaveOccurred())
			Expect(errors.Is(pullErr, git.ErrRepoUnrecoverable)).To(BeTrue(),
				"expected ErrRepoUnrecoverable, got: %v", pullErr)
			Expect(pullErr.Error()).NotTo(ContainSubstring("no upstream configured"))
		})
	})

	Context("AC4a: healthy repo — state check is a no-op", func() {
		It(
			"Pull succeeds twice; HEAD stays on a branch, no side effects, no recovery logs",
			func() {
				workDir, _, cleanup := setupPullFixture()
				defer cleanup()

				pg := git.New(
					workDir,
					&noopMetrics{},
					libtime.NewCurrentDateTime(),
					"",
					git.NewMarkerResolver(workDir),
				)
				headBefore := strings.TrimSpace(gitOutputStr(workDir, "rev-parse", "HEAD"))

				logs, restore := captureSlogLogs()
				defer restore()

				Expect(pg.Pull(ctx)).NotTo(HaveOccurred())
				Expect(pg.Pull(ctx)).NotTo(HaveOccurred())

				headAfter := strings.TrimSpace(gitOutputStr(workDir, "rev-parse", "HEAD"))
				Expect(headAfter).To(Equal(headBefore), "HEAD SHA must not change on no-op pulls")
				head := strings.TrimSpace(
					gitOutputStr(workDir, "rev-parse", "--abbrev-ref", "HEAD"),
				)
				Expect(head).NotTo(Equal("HEAD"), "HEAD must remain on a branch")

				// AC4a: healthy repo emits ZERO recovery log lines.
				logStr := logs.String()
				Expect(logStr).NotTo(ContainSubstring("recovered from"),
					"healthy repo must not emit recovery log lines, got: %s", logStr)
			},
		)
	})
})

var _ = Describe("Git ConfigureUser", func() {
	var ctx context.Context
	var repoDir string
	var g git.Git

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		repoDir, err = os.MkdirTemp("", "git-configure-user-*")
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = os.RemoveAll(repoDir) })

		runGit(repoDir, "init")
		g = git.New(
			repoDir,
			&noopMetrics{},
			libtime.NewCurrentDateTime(),
			"",
			git.NewMarkerResolver(repoDir),
		)
	})

	readConfig := func(key string) string {
		cmd := exec.Command("git", "config", "--local", key)
		cmd.Dir = repoDir
		out, _ := cmd.Output()
		return strings.TrimSpace(string(out))
	}

	It("sets both name and email when both are provided", func() {
		err := g.ConfigureUser(ctx, "Alice", "alice@example.com")
		Expect(err).NotTo(HaveOccurred())
		Expect(readConfig("user.name")).To(Equal("Alice"))
		Expect(readConfig("user.email")).To(Equal("alice@example.com"))
	})

	It("sets only name when email is empty", func() {
		err := g.ConfigureUser(ctx, "Bob", "")
		Expect(err).NotTo(HaveOccurred())
		Expect(readConfig("user.name")).To(Equal("Bob"))
		Expect(readConfig("user.email")).To(BeEmpty())
	})

	It("sets only email when name is empty", func() {
		err := g.ConfigureUser(ctx, "", "carol@example.com")
		Expect(err).NotTo(HaveOccurred())
		Expect(readConfig("user.name")).To(BeEmpty())
		Expect(readConfig("user.email")).To(Equal("carol@example.com"))
	})

	It("does nothing when both name and email are empty", func() {
		err := g.ConfigureUser(ctx, "", "")
		Expect(err).NotTo(HaveOccurred())
		Expect(readConfig("user.name")).To(BeEmpty())
		Expect(readConfig("user.email")).To(BeEmpty())
	})
})

var _ = Describe("Git ConfigurePackMemory", func() {
	var ctx context.Context
	var repoDir string
	var g git.Git

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		repoDir, err = os.MkdirTemp("", "git-pack-memory-*")
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = os.RemoveAll(repoDir) })

		runGit(repoDir, "init")
		g = git.New(
			repoDir,
			&noopMetrics{},
			libtime.NewCurrentDateTime(),
			"",
			git.NewMarkerResolver(repoDir),
		)
	})

	readConfig := func(key string) string {
		cmd := exec.Command("git", "config", "--local", key)
		cmd.Dir = repoDir
		out, _ := cmd.Output()
		return strings.TrimSpace(string(out))
	}

	It("leaves no pack budget at a value that can fill the container", func() {
		Expect(g.ConfigurePackMemory(ctx)).To(Succeed())

		// git's own defaults are unlimited window memory and a 256m delta cache,
		// which together let one pack-objects reach several hundred MiB.
		Expect(readConfig("pack.windowMemory")).To(Equal("64m"))
		Expect(readConfig("pack.deltaCacheSize")).To(Equal("32m"))
		Expect(readConfig("pack.threads")).To(Equal("1"))
	})

	It("writes the limits into the repository config, not the process environment", func() {
		// Auto-maintenance is triggered from inside arbitrary git commands, so a
		// limit carried only by the commands this service launches directly would
		// not bind the pack-objects that actually matters. The repository config
		// binds every invocation, including the ones git forks for itself.
		Expect(g.ConfigurePackMemory(ctx)).To(Succeed())

		raw, err := os.ReadFile(filepath.Join(repoDir, ".git", "config"))
		Expect(err).NotTo(HaveOccurred())
		// git is free to normalise key casing, so compare case-insensitively.
		config := strings.ToLower(string(raw))
		Expect(config).To(ContainSubstring("windowmemory = 64m"))
		Expect(config).To(ContainSubstring("deltacachesize = 32m"))
		Expect(config).To(ContainSubstring("threads = 1"))
	})

	It("is idempotent across restarts", func() {
		Expect(g.ConfigurePackMemory(ctx)).To(Succeed())
		Expect(g.ConfigurePackMemory(ctx)).To(Succeed())

		Expect(readConfig("pack.windowMemory")).To(Equal("64m"))
	})
})

var _ = Describe("Git maintenance control", func() {
	var ctx context.Context
	var repoDir string
	var g git.Git

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		repoDir, err = os.MkdirTemp("", "git-maintenance-*")
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = os.RemoveAll(repoDir) })

		runGit(repoDir, "init")
		g = git.New(
			repoDir,
			&noopMetrics{},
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

	commitFile := func(name string) {
		Expect(os.WriteFile(filepath.Join(repoDir, name), []byte(name), 0o600)).To(Succeed())
		gitOutput("add", name)
		gitOutput("-c", "user.name=test", "-c", "user.email=test@example.com",
			"commit", "-m", "add "+name)
	}

	Describe("ConfigureMaintenance", func() {
		It("turns off both ways git starts maintenance on its own", func() {
			Expect(g.ConfigureMaintenance(ctx)).To(Succeed())

			Expect(gitOutput("config", "--local", "gc.auto")).To(Equal("0"))
			Expect(gitOutput("config", "--local", "maintenance.auto")).To(Equal("false"))
		})

		It("is idempotent across restarts", func() {
			Expect(g.ConfigureMaintenance(ctx)).To(Succeed())
			Expect(g.ConfigureMaintenance(ctx)).To(Succeed())

			Expect(gitOutput("config", "--local", "--get-all", "gc.auto")).To(Equal("0"))
		})

		// commitTrace commits one file with GIT_TRACE on and returns git's trace,
		// which names every subprocess the commit spawned.
		commitTrace := func(name string) string {
			Expect(os.WriteFile(filepath.Join(repoDir, name), []byte(name), 0o600)).To(Succeed())
			gitOutput("add", name)
			cmd := exec.Command("git", "-c", "user.name=test", "-c", "user.email=test@example.com",
				"commit", "-m", "add "+name)
			cmd.Dir = repoDir
			cmd.Env = append(os.Environ(), "GIT_TRACE=1")
			out, err := cmd.CombinedOutput()
			Expect(err).NotTo(HaveOccurred(), string(out))
			return string(out)
		}

		It("stops a commit from starting git's auto-maintenance", func() {
			// Positive control first: an unconfigured repository does spawn it, so
			// the absence asserted below is the configuration's doing and not a
			// trace that never shows the line.
			Expect(commitTrace("before.txt")).To(ContainSubstring("maintenance run --auto"))

			Expect(g.ConfigureMaintenance(ctx)).To(Succeed())

			Expect(commitTrace("after.txt")).NotTo(ContainSubstring("maintenance run --auto"))
		})
	})

	Describe("GarbageCollect", func() {
		It("packs the loose objects when called, with auto-maintenance off", func() {
			Expect(g.ConfigureMaintenance(ctx)).To(Succeed())
			commitFile("a.txt")
			commitFile("b.txt")
			Expect(looseObjects()).NotTo(Equal("0"))

			Expect(g.GarbageCollect(ctx)).To(Succeed())

			Expect(looseObjects()).To(Equal("0"))
		})

		It("returns an error when the directory is not a repository", func() {
			Expect(os.RemoveAll(filepath.Join(repoDir, ".git"))).To(Succeed())

			Expect(g.GarbageCollect(ctx)).NotTo(Succeed())
		})
	})

	Describe("LastGarbageCollect", func() {
		markerPath := func() string {
			return filepath.Join(repoDir, ".git", "git-rest-gc-last-run")
		}

		It("stamps a repository that never ran a gc with the current time", func() {
			before := time.Now().Add(-time.Second)

			last, err := g.LastGarbageCollect(ctx)

			Expect(err).NotTo(HaveOccurred())
			Expect(last).To(BeTemporally(">=", before))
			Expect(markerPath()).To(BeAnExistingFile())
		})

		It("returns the recorded time across restarts without moving it", func() {
			recorded := time.Now().Add(-36 * time.Hour).Truncate(time.Second)
			Expect(os.WriteFile(markerPath(), nil, 0o600)).To(Succeed())
			Expect(os.Chtimes(markerPath(), recorded, recorded)).To(Succeed())

			first, err := g.LastGarbageCollect(ctx)
			Expect(err).NotTo(HaveOccurred())
			second, err := g.LastGarbageCollect(ctx)
			Expect(err).NotTo(HaveOccurred())

			Expect(first).To(BeTemporally("==", recorded))
			Expect(second).To(BeTemporally("==", recorded))
		})

		It("moves forward when a gc runs", func() {
			recorded := time.Now().Add(-36 * time.Hour).Truncate(time.Second)
			Expect(os.WriteFile(markerPath(), nil, 0o600)).To(Succeed())
			Expect(os.Chtimes(markerPath(), recorded, recorded)).To(Succeed())

			Expect(g.GarbageCollect(ctx)).To(Succeed())

			last, err := g.LastGarbageCollect(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(last).To(BeTemporally(">", recorded.Add(35*time.Hour)))
		})

		It("moves forward even when the gc fails, so a failing gc is not retried at once", func() {
			recorded := time.Now().Add(-36 * time.Hour).Truncate(time.Second)
			Expect(os.WriteFile(markerPath(), nil, 0o600)).To(Succeed())
			Expect(os.Chtimes(markerPath(), recorded, recorded)).To(Succeed())
			// A corrupt HEAD makes git gc fail while .git and the marker remain.
			Expect(os.WriteFile(filepath.Join(repoDir, ".git", "HEAD"), []byte("garbage"), 0o600)).
				To(Succeed())

			Expect(g.GarbageCollect(ctx)).NotTo(Succeed())

			info, err := os.Stat(markerPath())
			Expect(err).NotTo(HaveOccurred())
			Expect(info.ModTime()).To(BeTemporally(">", recorded.Add(35*time.Hour)))
		})
	})
})

var _ = Describe("Pull of an already-quarantined conflicted path (spec 023)", func() {
	var ctx context.Context

	BeforeEach(func() {
		ctx = context.Background()
	})

	Context("a conflicted path already under _conflicts/ is the only conflict", func() {
		const nestedPath = "_conflicts/25 Tasks/Prev A.md"

		It(
			"AC1: Pull succeeds, keeps the local version and leaves the file one level deep",
			func() {
				workDir, localEdit, externalPush, cleanup := setupQuarantineFixturePaths(
					[]string{nestedPath},
				)
				defer cleanup()

				absNested := filepath.Join(workDir, nestedPath)

				// Diverge both sides of the quarantined path: the remote side carries
				// invalid YAML frontmatter (the trigger the defect was observed with),
				// the local side a valid change.
				externalPush(nestedPath, "---\ntitle: [unclosed\n---\nREMOTE CHANGE\n")
				localEdit(nestedPath, "---\ntitle: a\n---\nLOCAL CHANGE\n")

				// Baseline immediately before the pull: localEdit has already moved the
				// source off the seed content, and the skip keeps HEAD's version in the
				// tree. A baseline read any earlier compares against the seed bytes and
				// fails on a correct implementation.
				contentBefore, readErr := os.ReadFile(absNested)
				Expect(readErr).NotTo(HaveOccurred())
				statBefore, statErr := os.Stat(absNested)
				Expect(statErr).NotTo(HaveOccurred())

				pg := git.New(
					workDir,
					metrics.NewMetrics(),
					libtime.NewCurrentDateTime(),
					"",
					git.NewYAMLMergeResolver(workDir, metrics.NewMetrics()),
				)

				logs, restore := captureSlogLogs()
				defer restore()

				// AC4, presence half: the category must be registered at init() with value
				// 0, not merely have a value of 0. An implementation that adds the const
				// and the doc text but forgets the pre-init slice entry is caught here and
				// nowhere else.
				Expect(hasResolverFailureSeries("nested_source")).To(BeTrue(),
					"nested_source must be pre-initialised in init() so the series exists before any rejection")

				beforeNested := gatherResolverFailure("nested_source")
				beforeQuarantined := gatherQuarantinedFiles()
				beforeAborted := gatherMergeOutcome("aborted")

				Expect(pg.Pull(ctx)).To(Succeed())

				Expect(gatherResolverFailure("nested_source")-beforeNested).To(Equal(1.0),
					"nested_source must increment by exactly 1 for a skipped path")
				Expect(gatherMergeOutcome("aborted")-beforeAborted).To(Equal(0.0),
					"a skipped quarantined path must not record an aborted merge")
				Expect(gatherQuarantinedFiles()-beforeQuarantined).To(Equal(0.0),
					"a skipped quarantined path must not record a quarantine event")

				// Negative evidence: no second _conflicts/ level was created.
				_, statErr = os.Stat(filepath.Join(workDir, "_conflicts", "_conflicts"))
				Expect(os.IsNotExist(statErr)).To(BeTrue(),
					"_conflicts/_conflicts must not exist after a skipped path")
				_, statErr = os.Stat(filepath.Join(workDir, ".git", "MERGE_HEAD"))
				Expect(os.IsNotExist(statErr)).To(BeTrue(),
					".git/MERGE_HEAD must not exist after the resolved merge")
				Expect(strings.TrimSpace(gitOutputStr(workDir, "status", "--porcelain"))).
					To(BeEmpty(), "the merge must commit, leaving a clean worktree")

				// The kept version is HEAD's, byte-identical and same mode.
				contentAfter, readErr := os.ReadFile(absNested)
				Expect(readErr).NotTo(HaveOccurred())
				Expect(contentAfter).To(Equal(contentBefore))
				statAfter, statErr := os.Stat(absNested)
				Expect(statErr).NotTo(HaveOccurred())
				Expect(statAfter.Mode()).To(Equal(statBefore.Mode()))

				Expect(strings.TrimSpace(gitOutputStr(workDir, "log", "-1", "--format=%s"))).
					To(HavePrefix("merge: resolved=[_conflicts/25 Tasks/Prev A.md]"),
						"the skipped path must be named in the resolved list")

				// Exactly one WARN names the skipped path, and the old abort message is gone.
				Expect(
					strings.Count(logs.String(), "already under _conflicts/ skipped"),
				).To(Equal(1))
				Expect(logs.String()).To(ContainSubstring(nestedPath))
				Expect(logs.String()).NotTo(ContainSubstring("aborting merge"))
			},
		)
	})

	Context("a merge contains a nested path and an ordinary resolvable path", func() {
		const (
			nestedPath   = "_conflicts/25 Tasks/Prev A.md"
			ordinaryPath = "notes/plain.md"
		)

		It(
			"AC2: the merge completes, the ordinary path is quarantined and the nested path is kept local",
			func() {
				workDir, localEdit, externalPush, cleanup := setupQuarantineFixturePaths(
					[]string{nestedPath, ordinaryPath},
				)
				defer cleanup()

				externalPush(nestedPath, "---\ntitle: [unclosed\n---\nREMOTE CHANGE\n")
				// Invalid YAML on the remote side drives the ordinary path into quarantine;
				// valid frontmatter would be deep-merged by the YAML resolver.
				externalPush(ordinaryPath, "---\nshared: [unclosed\n---\nremote body\n")
				localEdit(nestedPath, "---\ntitle: a\n---\nLOCAL CHANGE\n")
				localEdit(ordinaryPath, "---\nshared: local\n---\nlocal body\n")

				beforeNested := gatherResolverFailure("nested_source")
				beforeQuarantined := gatherQuarantinedFiles()

				pg := git.New(
					workDir,
					metrics.NewMetrics(),
					libtime.NewCurrentDateTime(),
					"",
					git.NewYAMLMergeResolver(workDir, metrics.NewMetrics()),
				)

				logs, restore := captureSlogLogs()
				defer restore()

				Expect(pg.Pull(ctx)).To(Succeed())

				Expect(gatherQuarantinedFiles()-beforeQuarantined).To(Equal(1.0),
					"exactly the ordinary path must be quarantined")
				Expect(gatherResolverFailure("nested_source")-beforeNested).To(Equal(1.0),
					"exactly one path must be skipped in the same merge")

				Expect(strings.TrimSpace(gitOutputStr(workDir, "status", "--porcelain"))).
					To(BeEmpty(), "the merge must commit, leaving a clean worktree")
				_, statErr := os.Stat(filepath.Join(workDir, ".git", "MERGE_HEAD"))
				Expect(os.IsNotExist(statErr)).To(BeTrue(),
					".git/MERGE_HEAD must not exist after the resolved merge")

				Expect(
					strings.Count(logs.String(), "already under _conflicts/ skipped"),
				).To(Equal(1))
				Expect(logs.String()).To(ContainSubstring(nestedPath))

				// The ordinary path is quarantined at exactly one _conflicts/ level.
				qGlob, _ := filepath.Glob(
					filepath.Join(workDir, "_conflicts", "notes", "plain.*.md"),
				)
				Expect(qGlob).To(HaveLen(1))
				Expect(strings.Count(filepath.ToSlash(qGlob[0]), "_conflicts/")).To(Equal(1))
				_, statErr = os.Stat(filepath.Join(workDir, "_conflicts", "_conflicts"))
				Expect(os.IsNotExist(statErr)).To(BeTrue(),
					"_conflicts/_conflicts must not exist")

				Expect(strings.TrimSpace(gitOutputStr(workDir, "log", "-1", "--format=%s"))).
					To(Equal("merge: resolved=[_conflicts/25 Tasks/Prev A.md] quarantined=[notes/plain.md]"))
			},
		)
	})
})

var _ = Describe("Spec 023 companion fixtures", func() {
	var ctx context.Context

	BeforeEach(func() {
		ctx = context.Background()
	})

	It("AC4: a first-time conflicting path is still quarantined at depth 1", func() {
		const plainPath = "notes/plain.md"
		workDir, localEdit, externalPush, cleanup := setupQuarantineFixturePaths(
			[]string{plainPath},
		)
		defer cleanup()

		externalPush(plainPath, "---\nshared: [unclosed\n---\nremote body\n")
		localEdit(plainPath, "---\nshared: local\n---\nlocal body\n")

		pg := git.New(
			workDir,
			metrics.NewMetrics(),
			libtime.NewCurrentDateTime(),
			"",
			git.NewYAMLMergeResolver(workDir, metrics.NewMetrics()),
		)

		before := gatherQuarantinedFiles()
		Expect(pg.Pull(ctx)).To(Succeed())
		Expect(gatherQuarantinedFiles()-before).To(Equal(1.0),
			"a first-time conflicting path must still be quarantined")

		qGlob, _ := filepath.Glob(filepath.Join(workDir, "_conflicts", "notes", "plain.*.md"))
		Expect(qGlob).To(HaveLen(1),
			"the path must be quarantined at _conflicts/notes/plain.<ts>.md; got: %v", qGlob)
		Expect(strings.Count(filepath.ToSlash(qGlob[0]), "_conflicts/")).To(Equal(1),
			"the quarantine destination must carry exactly one _conflicts/ segment")

		_, statErr := os.Stat(filepath.Join(workDir, "_conflicts", "_conflicts"))
		Expect(os.IsNotExist(statErr)).To(BeTrue(),
			"_conflicts/_conflicts must not exist after a first-time quarantine")

		Expect(strings.TrimSpace(gitOutputStr(workDir, "log", "-1", "--format=%s"))).
			To(Equal("merge: resolved=[] quarantined=[notes/plain.md]"),
				"the first-time conflict must be quarantined, not kept local")
	})

	It("AC5: an ours-deleted _conflicts/ path stages the upstream version", func() {
		const deletedPath = "_conflicts/25 Tasks/Prev A.md"
		workDir, remoteModify, localDelete, cleanup := setupQuarantineDeleteFixture(deletedPath)
		defer cleanup()

		remoteModify("---\ntitle: a\n---\nREMOTE CHANGE\n")
		localDelete()

		pg := git.New(
			workDir,
			metrics.NewMetrics(),
			libtime.NewCurrentDateTime(),
			"",
			git.NewMarkerResolver(workDir),
		)

		before := gatherResolverFailure("nested_source")
		Expect(pg.Pull(ctx)).To(Succeed())
		Expect(gatherResolverFailure("nested_source")-before).To(Equal(0.0),
			"an ours-deleted quarantined path must be dispatched to resolveModifyDelete "+
				"before the skip, so it never counts as nested_source")

		Expect(strings.TrimSpace(gitOutputStr(workDir, "status", "--porcelain"))).
			To(BeEmpty(), "the working tree must be clean after the resolved merge")
		Expect(gitOutputStr(workDir, "show", "HEAD:"+deletedPath)).
			To(ContainSubstring("REMOTE CHANGE"),
				"the upstream version must be staged and committed")
		Expect(strings.TrimSpace(gitOutputStr(workDir, "log", "-1", "--format=%s"))).
			To(Equal("merge: resolved=[_conflicts/25 Tasks/Prev A.md] quarantined=[]"))

		_, statErr := os.Stat(filepath.Join(workDir, "_conflicts", "_conflicts"))
		Expect(os.IsNotExist(statErr)).To(BeTrue(),
			"_conflicts/_conflicts must not exist after the ours-deleted arm resolves")
	})
})

var _ = Describe("Quarantine backlog gauge", func() {
	var ctx context.Context

	BeforeEach(func() {
		ctx = context.Background()
	})

	It("AC8: reports the live _conflicts/ file count and counts down after a deletion", func() {
		workDir, cleanup := initRepo()
		defer cleanup()

		Expect(os.MkdirAll(filepath.Join(workDir, "_conflicts", "dir"), 0o750)).To(Succeed())
		for _, rel := range []string{"a.md", "dir/b.md", "dir/c.md"} {
			Expect(os.WriteFile(filepath.Join(workDir, "_conflicts", rel), []byte("x"), 0o600)).
				To(Succeed())
		}

		logs, restore := captureSlogLogs()
		defer restore()

		pg := git.New(
			workDir,
			metrics.NewMetrics(),
			libtime.NewCurrentDateTime(),
			"",
			git.NewMarkerResolver(workDir),
		)

		Expect(pg.Pull(ctx)).To(Succeed())
		Expect(
			gatherQuarantinedBacklog(),
		).To(Equal(3.0), "three quarantined files must be reported")

		Expect(os.Remove(filepath.Join(workDir, "_conflicts", "dir", "c.md"))).To(Succeed())
		Expect(pg.Pull(ctx)).To(Succeed())
		Expect(gatherQuarantinedBacklog()).To(Equal(2.0),
			"a deleted quarantine file must be counted down — this is the gauge-vs-counter assertion")

		// A removed directory takes the ErrNotExist branch: report 0, and do NOT warn
		// (the directory is absent on a healthy vault, so warning would be noise).
		Expect(os.RemoveAll(filepath.Join(workDir, "_conflicts"))).To(Succeed())
		Expect(pg.Pull(ctx)).To(Succeed())
		Expect(gatherQuarantinedBacklog()).To(Equal(0.0),
			"a missing _conflicts/ directory must report 0")
		Expect(strings.Count(logs.String(), "level=WARN")).To(Equal(0),
			"an absent _conflicts/ must not emit a WARN — only the unreadable case warns")
	})

	It("AC9: counts nested files so legacy residue is not invisible", func() {
		workDir, cleanup := initRepo()
		defer cleanup()

		Expect(os.MkdirAll(filepath.Join(workDir, "_conflicts", "_conflicts"), 0o750)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(workDir, "_conflicts", "a.md"), []byte("x"), 0o600)).
			To(Succeed())
		Expect(
			os.WriteFile(
				filepath.Join(workDir, "_conflicts", "_conflicts", "b.md"),
				[]byte("x"),
				0o600,
			),
		).
			To(Succeed())

		pg := git.New(
			workDir,
			metrics.NewMetrics(),
			libtime.NewCurrentDateTime(),
			"",
			git.NewMarkerResolver(workDir),
		)

		Expect(pg.Pull(ctx)).To(Succeed())
		Expect(gatherQuarantinedBacklog()).To(Equal(2.0),
			"a nested _conflicts/ level must be counted, not hidden")
	})

	It(
		"AC11: an unreadable _conflicts/ degrades to 0 and logs a WARN without failing the pull",
		func() {
			if os.Geteuid() == 0 {
				Skip(
					"running as root: a 0000 directory stays readable, so the case would pass vacuously",
				)
			}

			workDir, cleanup := initRepo()
			defer cleanup()

			conflictsDir := filepath.Join(workDir, "_conflicts")
			Expect(os.MkdirAll(conflictsDir, 0o750)).To(Succeed())
			Expect(
				os.WriteFile(filepath.Join(conflictsDir, "a.md"), []byte("x"), 0o600),
			).To(Succeed())
			Expect(os.Chmod(conflictsDir, 0o000)).To(Succeed())
			DeferCleanup(func() { _ = os.Chmod(conflictsDir, 0o750) })

			logs, restore := captureSlogLogs()
			defer restore()

			pg := git.New(
				workDir,
				metrics.NewMetrics(),
				libtime.NewCurrentDateTime(),
				"",
				git.NewMarkerResolver(workDir),
			)

			Expect(pg.Pull(ctx)).To(Succeed(), "an unreadable _conflicts/ must never fail the pull")
			Expect(gatherQuarantinedBacklog()).To(Equal(0.0))

			logStr := logs.String()
			Expect(logStr).To(ContainSubstring("level=WARN"))
			Expect(logStr).To(ContainSubstring("_conflicts"))
		},
	)
})

// gatherPullRescues returns the current value of the process-global
// git_rest_pull_rescues_total counter. Returns 0 if the counter is not registered.
func gatherPullRescues() float64 {
	mfs, err := prometheus.DefaultGatherer.Gather()
	Expect(err).NotTo(HaveOccurred())
	for _, mf := range mfs {
		if mf.GetName() != "git_rest_pull_rescues_total" {
			continue
		}
		for _, m := range mf.GetMetric() {
			return m.GetCounter().GetValue()
		}
	}
	return 0
}

var _ = Describe("Dirty working tree rescue", func() {
	var (
		workDir       string
		advanceRemote func()
		dirtyTree     func()
		remoteDir     string
		rescueCleanup func()
		pg            git.Git
		ctx           context.Context
	)

	// rescueRefs returns the local rescue refs in workDir, one per line, or "".
	rescueRefs := func() string {
		return strings.TrimSpace(gitOutputStr(
			workDir, "for-each-ref", "--format=%(refname)", "refs/heads/rescue/",
		))
	}
	// remoteRescueRefs returns the rescue refs visible on the remote, or "".
	remoteRescueRefs := func() string {
		return strings.TrimSpace(gitOutputStr(
			workDir, "ls-remote", "--heads", "origin", "refs/heads/rescue/*",
		))
	}

	BeforeEach(func() {
		ctx = context.Background()
		workDir, advanceRemote, dirtyTree, remoteDir, rescueCleanup = setupRescueFixture()
		pg = git.New(
			workDir,
			metrics.NewMetrics(),
			libtime.NewCurrentDateTime(),
			"",
			git.NewMarkerResolver(workDir),
		)
	})

	AfterEach(func() {
		rescueCleanup()
	})

	It("AC1: completes the pull, cleans the tree and fast-forwards to the remote", func() {
		advanceRemote()
		dirtyTree()

		Expect(pg.Pull(ctx)).To(Succeed())

		upstream := strings.TrimSpace(gitOutputStr(
			workDir, "rev-parse", "--abbrev-ref", "--symbolic-full-name", "@{u}",
		))
		Expect(strings.TrimSpace(gitOutputStr(workDir, "status", "--porcelain"))).
			To(BeEmpty(), "the working tree must return to the remote state")
		Expect(gitOutputStr(workDir, "rev-parse", "HEAD")).
			To(Equal(gitOutputStr(workDir, "rev-parse", upstream)))
	})

	It("AC2: preserves every dirty shape on one rescue branch and excludes ignored files", func() {
		advanceRemote()
		dirtyTree()

		Expect(pg.Pull(ctx)).To(Succeed())

		refs := strings.Fields(rescueRefs())
		Expect(refs).To(HaveLen(1), "exactly one rescue branch per rescue event")
		Expect(refs[0]).To(MatchRegexp(`^refs/heads/rescue/[0-9]{8}T[0-9]{6}Z$`))

		// The same single ref is the one published to the remote.
		Expect(remoteRescueRefs()).To(ContainSubstring(refs[0]))

		commit := strings.TrimSpace(gitOutputStr(workDir, "rev-parse", refs[0]))
		Expect(gitOutputStr(workDir, "show", commit+":tasks/x.md")).
			To(ContainSubstring("LOCAL UNCOMMITTED EDIT"))
		Expect(gitOutputStr(workDir, "show", commit+":tasks/scratch.md")).
			To(ContainSubstring("scratch"))
		// The staged deletion is recorded as a tree-vs-parent diff; the path is
		// ABSENT from the rescue tree.
		Expect(gitOutputStr(workDir, "diff", "--name-status", commit+"^", commit)).
			To(ContainSubstring("D\ttasks/doomed.md"))
		Expect(gitOutputStr(workDir, "ls-tree", "-r", "--name-only", commit)).
			NotTo(ContainSubstring("tasks/doomed.md"))
		Expect(gitOutputStr(workDir, "ls-tree", "-r", "--name-only", commit)).
			NotTo(ContainSubstring("secrets.env"))
	})

	It("AC2: rescues an untracked-only collision (git stash create would lose it)", func() {
		// Advance the remote so the incoming commit ADDS tasks/scratch.md, then
		// leave only an untracked file at that path.
		extDir, err := os.MkdirTemp("", "git-ext-untracked-*")
		Expect(err).NotTo(HaveOccurred())
		defer func() { _ = os.RemoveAll(extDir) }()
		runGit(extDir, "clone", remoteDir, ".")
		runGit(extDir, "config", "user.email", "ext@example.com")
		runGit(extDir, "config", "user.name", "External")
		Expect(os.WriteFile(
			filepath.Join(extDir, "tasks", "scratch.md"), []byte("remote scratch\n"), 0o600,
		)).To(Succeed())
		runGit(extDir, "add", "-A")
		runGit(extDir, "commit", "-m", "external: adds scratch")
		runGit(extDir, "push", "origin")

		Expect(os.WriteFile(
			filepath.Join(workDir, "tasks", "scratch.md"), []byte("local untracked\n"), 0o600,
		)).To(Succeed())
		Expect(strings.TrimSpace(gitOutputStr(workDir, "status", "--porcelain"))).
			To(Equal("?? tasks/scratch.md"))

		Expect(pg.Pull(ctx)).To(Succeed())

		refs := strings.Fields(rescueRefs())
		Expect(refs).To(HaveLen(1))
		commit := strings.TrimSpace(gitOutputStr(workDir, "rev-parse", refs[0]))
		Expect(gitOutputStr(workDir, "show", commit+":tasks/scratch.md")).
			To(ContainSubstring("local untracked"))
		Expect(strings.TrimSpace(gitOutputStr(workDir, "status", "--porcelain"))).To(BeEmpty())
	})

	It("logs one INFO line naming the rescue branch and the captured paths", func() {
		advanceRemote()
		dirtyTree()

		logs, restore := captureSlogLogs()
		defer restore()

		Expect(pg.Pull(ctx)).To(Succeed())

		logStr := logs.String()
		Expect(strings.Count(logStr, "rescue branch pushed")).To(Equal(1))
		Expect(logStr).To(ContainSubstring("files=3"))
		Expect(logStr).To(ContainSubstring("paths=tasks/doomed.md,tasks/scratch.md,tasks/x.md"))
	})

	It("AC5: a rejected rescue push resets nothing and leaves the rescue ref for retry", func() {
		advanceRemote()
		dirtyTree()
		headBefore := strings.TrimSpace(gitOutputStr(workDir, "rev-parse", "HEAD"))

		// A pre-receive hook in the bare remote rejects rescue/* refs. The bare
		// repo must point at its own hooks directory: a global core.hooksPath (as
		// set on some machines) makes git ignore the per-repo hooks/ directory,
		// the hook silently no-ops, and this spec would false-fail.
		hooksDir := filepath.Join(remoteDir, "hooks")
		Expect(os.MkdirAll(hooksDir, 0o750)).To(Succeed())
		hook := "#!/bin/sh\n" +
			"while read old new ref; do\n" +
			"  case \"$ref\" in refs/heads/rescue/*) echo \"rejected by test hook\" >&2; exit 1;; esac\n" +
			"done\n" +
			"exit 0\n"
		Expect(os.WriteFile(filepath.Join(hooksDir, "pre-receive"), []byte(hook), 0o755)).
			To(Succeed())
		runGit(remoteDir, "config", "core.hooksPath", "hooks")

		logs, restore := captureSlogLogs()
		defer restore()

		err := pg.Pull(ctx)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("rescue push failed"))
		Expect(
			logs.String(),
		).To(ContainSubstring("rescue push failed, leaving repo for inspection"))

		// Nothing was reset and nothing was cleaned: HEAD unmoved, the edit still
		// in the working tree, and the REAL index still holds the staged deletion
		// (proving the temporary index never leaked into it).
		Expect(strings.TrimSpace(gitOutputStr(workDir, "rev-parse", "HEAD"))).To(Equal(headBefore))
		Expect(gitOutputStr(workDir, "status", "--porcelain")).To(ContainSubstring(" M tasks/x.md"))
		Expect(gitOutputStr(workDir, "diff", "--cached", "--name-only", "HEAD")).
			To(ContainSubstring("tasks/doomed.md"))

		// The local rescue ref exists so the push can be retried by hand; the
		// remote has no rescue branch.
		Expect(rescueRefs()).NotTo(BeEmpty())
		Expect(remoteRescueRefs()).To(BeEmpty())
	})

	It("AC3: increments git_rest_pull_rescues_total by exactly one per rescue", func() {
		advanceRemote()
		dirtyTree()

		before := gatherPullRescues()
		Expect(pg.Pull(ctx)).To(Succeed())
		Expect(gatherPullRescues() - before).To(Equal(1.0))
	})
})

// setupModifyDeleteFixture seeds tasks/doomed.md at the merge base on a local
// bare remote, then returns closures that advance the remote by MODIFYING that
// path and delete it locally with `git rm` plus a commit — the shape the
// quarantine flow produces.
func setupModifyDeleteFixture() (
	workDir string,
	remoteEdit func(),
	localDelete func(),
	cleanup func(),
) {
	remoteDir, err := os.MkdirTemp("", "git-remote-modifydelete-*")
	Expect(err).NotTo(HaveOccurred())
	workDir, err = os.MkdirTemp("", "git-work-modifydelete-*")
	Expect(err).NotTo(HaveOccurred())

	rg := func(dir string, args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		out, e := cmd.CombinedOutput()
		Expect(e).NotTo(HaveOccurred(), "%s %v: %s", "git", args, string(out))
	}

	rg(remoteDir, "init", "--bare", "-b", "main")
	rg(workDir, "init", "-b", "main")
	rg(workDir, "config", "user.email", "test@example.com")
	rg(workDir, "config", "user.name", "Test")
	rg(workDir, "remote", "add", "origin", remoteDir)

	Expect(os.MkdirAll(filepath.Join(workDir, "tasks"), 0o750)).To(Succeed())
	Expect(
		os.WriteFile(filepath.Join(workDir, "tasks", "doomed.md"), []byte("line one\n"), 0o644),
	).To(Succeed())
	rg(workDir, "add", "--", "tasks/doomed.md")
	rg(workDir, "commit", "-q", "-m", "seed")
	rg(workDir, "push", "-u", "origin", "main")

	// remoteEdit: clone the bare remote, modify tasks/doomed.md, commit, push.
	remoteEdit = func() {
		extDir, err := os.MkdirTemp("", "git-ext-modifydelete-*")
		Expect(err).NotTo(HaveOccurred())
		defer func() { _ = os.RemoveAll(extDir) }()
		rg(extDir, "clone", remoteDir, ".")
		rg(extDir, "config", "user.email", "ext@example.com")
		rg(extDir, "config", "user.name", "External")
		Expect(
			os.WriteFile(
				filepath.Join(extDir, "tasks", "doomed.md"),
				[]byte("line one\nUPSTREAM EDIT\n"),
				0o644,
			),
		).To(Succeed())
		rg(extDir, "add", "--", "tasks/doomed.md")
		rg(extDir, "commit", "-q", "-m", "external modifies doomed")
		rg(extDir, "push", "origin", "main")
	}

	// localDelete: git rm the path and commit, so HEAD diverges from the merge
	// base. The commit is required — without it the puller fast-forwards.
	localDelete = func() {
		rg(workDir, "rm", "-q", "--", "tasks/doomed.md")
		rg(workDir, "commit", "-q", "-m", "local deletes doomed")
	}

	cleanup = func() {
		_ = os.RemoveAll(workDir)
		_ = os.RemoveAll(remoteDir)
	}
	return workDir, remoteEdit, localDelete, cleanup
}

// countFilesUnder walks dir and counts non-directory entries. Returns 0 when dir
// does not exist, so an absent quarantine tree counts as empty.
func countFilesUnder(dir string) int {
	count := 0
	_ = filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if !d.IsDir() {
			count++
		}
		return nil
	})
	return count
}

// expectModifyDeleteResolved asserts every AC4 probe after a successful Pull of
// the modify/delete fixture: the repo is not mid-merge, the tree is clean, the
// upstream version was restored and committed, the commit message is the fixed
// format, HEAD equals origin/main, and nothing was quarantined.
func expectModifyDeleteResolved(workDir string) {
	_, statErr := os.Stat(filepath.Join(workDir, ".git", "MERGE_HEAD"))
	Expect(os.IsNotExist(statErr)).To(BeTrue(),
		".git/MERGE_HEAD must not exist after the resolved merge")
	Expect(strings.TrimSpace(gitOutputStr(workDir, "status", "--porcelain"))).
		To(BeEmpty(), "the working tree must be clean after the resolved merge")
	Expect(gitOutputStr(workDir, "show", "HEAD:tasks/doomed.md")).
		To(ContainSubstring("UPSTREAM EDIT"),
			"the upstream version must be restored and committed")

	names := strings.Split(
		strings.TrimSpace(gitOutputStr(workDir, "ls-tree", "-r", "--name-only", "HEAD")),
		"\n",
	)
	Expect(names).To(ContainElement("tasks/doomed.md"))
	occurrences := 0
	for _, n := range names {
		if n == "tasks/doomed.md" {
			occurrences++
		}
	}
	Expect(occurrences).To(Equal(1), "tasks/doomed.md must appear exactly once in the tree")

	Expect(strings.TrimSpace(gitOutputStr(workDir, "log", "-1", "--format=%s"))).
		To(MatchRegexp(`^merge: resolved=\[tasks/doomed\.md\] quarantined=\[\]$`))
	Expect(strings.TrimSpace(gitOutputStr(workDir, "rev-parse", "HEAD"))).
		To(Equal(strings.TrimSpace(gitOutputStr(workDir, "rev-parse", "origin/main"))),
			"the resolved merge must have been pushed")

	Expect(countFilesUnder(filepath.Join(workDir, "_conflicts"))).To(Equal(0),
		"the restored path must never be quarantined")
}

var _ = Describe("Modify/delete conflict resolution (spec 015)", func() {
	var (
		ctx         context.Context
		workDir     string
		remoteEdit  func()
		localDelete func()
		cleanup     func()
	)

	BeforeEach(func() {
		ctx = context.Background()
		workDir, remoteEdit, localDelete, cleanup = setupModifyDeleteFixture()
		DeferCleanup(cleanup)
		// Advance the remote (modify) and delete locally, forming the
		// modify/delete shape before the pull runs.
		remoteEdit()
		localDelete()
	})

	It("AC3/AC4/AC5: marker resolver restores the upstream version", func() {
		pg := git.New(
			workDir,
			&mocks.FakeMetrics{},
			libtime.NewCurrentDateTime(),
			"",
			git.NewMarkerResolver(workDir),
		)
		Expect(pg.Pull(ctx)).To(BeNil())
		expectModifyDeleteResolved(workDir)
	})

	It("AC3/AC4/AC5: YAML merge resolver restores the upstream version", func() {
		// The discriminating run: the version git leaves in the tree for a
		// modify/delete conflict carries no conflict markers, so a resolution that
		// delegates to the YAML merge resolver quarantines the path instead of
		// restoring it.
		pg := git.New(
			workDir,
			metrics.NewMetrics(),
			libtime.NewCurrentDateTime(),
			"",
			git.NewYAMLMergeResolver(workDir, metrics.NewMetrics()),
		)
		Expect(pg.Pull(ctx)).To(BeNil())
		expectModifyDeleteResolved(workDir)
	})
})

// setupQuarantinePathFixture seeds the given _conflicts/ path at the merge base on
// a local bare remote, then returns closures that advance the remote by deleting
// the path (the operator's drain) or by modifying it, that commit a local change
// to the same path and return the resulting local SHA, and a cleanup func.
func setupQuarantinePathFixture(
	path string,
) (
	workDir string,
	remoteDelete func(),
	remoteModify func(content string),
	localEdit func(content string) string,
	cleanup func(),
) {
	remoteDir, err := os.MkdirTemp("", "git-remote-drain-*")
	Expect(err).NotTo(HaveOccurred())
	workDir, err = os.MkdirTemp("", "git-work-drain-*")
	Expect(err).NotTo(HaveOccurred())

	rg := func(dir string, args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		out, e := cmd.CombinedOutput()
		Expect(e).NotTo(HaveOccurred(), "%s %v: %s", "git", args, string(out))
	}

	rg(remoteDir, "init", "--bare", "-b", "main")
	rg(workDir, "init", "-b", "main")
	rg(workDir, "config", "user.email", "test@example.com")
	rg(workDir, "config", "user.name", "Test")
	rg(workDir, "remote", "add", "origin", remoteDir)

	abs := filepath.Join(workDir, path)
	Expect(os.MkdirAll(filepath.Dir(abs), 0o750)).To(Succeed())
	Expect(
		os.WriteFile(abs, []byte("---\ntitle: a\n---\nbody\n"), 0o644),
	).To(Succeed())
	rg(workDir, "add", "--", path)
	rg(workDir, "commit", "-q", "-m", "seed")
	rg(workDir, "push", "-u", "origin", "main")

	// cloneRemote clones the bare remote into a fresh temp dir, configures an
	// identity, and returns the dir with its removal func.
	cloneRemote := func(prefix string) (string, func()) {
		extDir, err := os.MkdirTemp("", prefix)
		Expect(err).NotTo(HaveOccurred())
		rg(extDir, "clone", remoteDir, ".")
		rg(extDir, "config", "user.email", "ext@example.com")
		rg(extDir, "config", "user.name", "External")
		return extDir, func() { _ = os.RemoveAll(extDir) }
	}

	// remoteDelete is the operator's drain: delete the quarantined path upstream
	// in a committed, pushed change.
	remoteDelete = func() {
		extDir, removeExt := cloneRemote("git-ext-drain-*")
		defer removeExt()
		rg(extDir, "rm", "-q", "--", path)
		rg(extDir, "commit", "-q", "-m", "operator drains the quarantine")
		rg(extDir, "push", "origin", "main")
	}

	// remoteModify advances the remote by rewriting the path — the shape that
	// must stay a genuine re-quarantine refusal.
	remoteModify = func(content string) {
		extDir, removeExt := cloneRemote("git-ext-drain-*")
		defer removeExt()
		Expect(
			os.WriteFile(filepath.Join(extDir, path), []byte(content), 0o644),
		).To(Succeed())
		rg(extDir, "add", "--", path)
		rg(extDir, "commit", "-q", "-m", "external: "+path)
		rg(extDir, "push", "origin", "main")
	}

	// localEdit rewrites the path in the served repo and commits it, returning
	// the resulting local SHA. The commit is required: without it the puller
	// fast-forwards instead of merging.
	localEdit = func(content string) string {
		Expect(
			os.WriteFile(filepath.Join(workDir, path), []byte(content), 0o644),
		).To(Succeed())
		rg(workDir, "commit", "-q", "-am", "local replica edit")
		return strings.TrimSpace(gitOutputStr(workDir, "rev-parse", "HEAD"))
	}

	cleanup = func() {
		_ = os.RemoveAll(workDir)
		_ = os.RemoveAll(remoteDir)
	}
	return workDir, remoteDelete, remoteModify, localEdit, cleanup
}

// setupQuarantineDeleteFixture seeds the given _conflicts/ path at the merge base
// on a local bare remote, then returns closures that advance the remote by
// modifying the path and delete it locally with `git rm` plus a commit — the
// ours-deleted modify/delete shape for an already-quarantined path.
func setupQuarantineDeleteFixture(
	path string,
) (
	workDir string,
	remoteModify func(content string),
	localDelete func(),
	cleanup func(),
) {
	remoteDir, err := os.MkdirTemp("", "git-remote-quardelete-*")
	Expect(err).NotTo(HaveOccurred())
	workDir, err = os.MkdirTemp("", "git-work-quardelete-*")
	Expect(err).NotTo(HaveOccurred())

	rg := func(dir string, args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		out, e := cmd.CombinedOutput()
		Expect(e).NotTo(HaveOccurred(), "%s %v: %s", "git", args, string(out))
	}

	rg(remoteDir, "init", "--bare", "-b", "main")
	rg(workDir, "init", "-b", "main")
	rg(workDir, "config", "user.email", "test@example.com")
	rg(workDir, "config", "user.name", "Test")
	rg(workDir, "remote", "add", "origin", remoteDir)

	abs := filepath.Join(workDir, path)
	Expect(os.MkdirAll(filepath.Dir(abs), 0o750)).To(Succeed())
	Expect(os.WriteFile(abs, []byte("---\ntitle: a\n---\nbody\n"), 0o644)).To(Succeed())
	rg(workDir, "add", "--", path)
	rg(workDir, "commit", "-q", "-m", "seed")
	rg(workDir, "push", "-u", "origin", "main")

	remoteModify = func(content string) {
		extDir, extErr := os.MkdirTemp("", "git-ext-quardelete-*")
		Expect(extErr).NotTo(HaveOccurred())
		defer func() { _ = os.RemoveAll(extDir) }()
		rg(extDir, "clone", remoteDir, ".")
		rg(extDir, "config", "user.email", "ext@example.com")
		rg(extDir, "config", "user.name", "External")
		Expect(os.WriteFile(filepath.Join(extDir, path), []byte(content), 0o644)).To(Succeed())
		rg(extDir, "add", "--", path)
		rg(extDir, "commit", "-q", "-m", "external: "+path)
		rg(extDir, "push", "origin", "main")
	}

	localDelete = func() {
		rg(workDir, "rm", "-q", "--", path)
		rg(workDir, "commit", "-q", "-m", "local deletes "+path)
	}

	cleanup = func() {
		_ = os.RemoveAll(workDir)
		_ = os.RemoveAll(remoteDir)
	}
	return workDir, remoteModify, localDelete, cleanup
}

var _ = Describe("Upstream drain of a quarantined path (spec 015)", func() {
	const drainedPath = "_conflicts/25 Tasks/Prev A.1791388434.md"

	var ctx context.Context

	BeforeEach(func() {
		ctx = context.Background()
	})

	Context("an upstream deletion of a quarantined path", func() {
		It("AC6/AC7: accepts the drain, commits and pushes, and logs one INFO line", func() {
			workDir, remoteDelete, _, localEdit, cleanup := setupQuarantinePathFixture(
				drainedPath,
			)
			defer cleanup()

			remoteDelete()
			localSHA := localEdit("---\ntitle: a\n---\nLOCAL REPLICA EDIT\n")

			pg := git.New(
				workDir,
				metrics.NewMetrics(),
				libtime.NewCurrentDateTime(),
				"",
				git.NewMarkerResolver(workDir),
			)

			logs, restore := captureSlogLogs()
			defer restore()

			Expect(pg.Pull(ctx)).To(Succeed())

			// AC3 probe pair for the drain shape.
			_, statErr := os.Stat(filepath.Join(workDir, ".git", "MERGE_HEAD"))
			Expect(os.IsNotExist(statErr)).To(BeTrue(),
				".git/MERGE_HEAD must not exist after the resolved merge")
			Expect(strings.TrimSpace(gitOutputStr(workDir, "status", "--porcelain"))).
				To(BeEmpty(), "the working tree must be clean after the resolved merge")

			_, statErr = os.Stat(filepath.Join(workDir, drainedPath))
			Expect(os.IsNotExist(statErr)).To(BeTrue(),
				"the drained path must be removed from the tree")

			names := strings.Split(
				strings.TrimSpace(gitOutputStr(workDir, "ls-tree", "-r", "--name-only", "HEAD")),
				"\n",
			)
			Expect(names).NotTo(ContainElement(ContainSubstring("Prev A.1791388434")),
				"the drained path must be absent from the committed tree")

			Expect(strings.TrimSpace(gitOutputStr(workDir, "rev-parse", "HEAD"))).
				To(Equal(strings.TrimSpace(gitOutputStr(workDir, "rev-parse", "origin/main"))),
					"the accepted drain must have been pushed")

			Expect(gatherQuarantinedBacklog()).To(Equal(0.0),
				"the drained path must count down the backlog gauge")
			Expect(countFilesUnder(filepath.Join(workDir, "_conflicts"))).To(Equal(0),
				"nothing may remain under _conflicts/")

			// No content discarded: the local commit is a parent of the merge.
			// gitOutputStr panics on a non-zero exit, so reaching the next line is
			// the assertion that `merge-base --is-ancestor` exited 0.
			_ = gitOutputStr(workDir, "merge-base", "--is-ancestor", localSHA, "HEAD")

			// AC7: exactly one INFO record announces the accepted drain. Count
			// records, not raw substrings: the fixed record carries the phrase in
			// both its message and its reason attribute, so a substring count
			// within one record is 2. Counting lines still fails on a second,
			// duplicate announcement, which is the property under test.
			logStr := logs.String()
			Expect(logStr).To(ContainSubstring("level=INFO"))
			Expect(logStr).To(ContainSubstring(drainedPath))
			drainRecords := 0
			for _, line := range strings.Split(logStr, "\n") {
				if strings.Contains(line, "upstream deletion") {
					drainRecords++
				}
			}
			Expect(drainRecords).To(Equal(1),
				"exactly one record may announce the accepted drain")
		})

		It("AC8: does not trip the nesting guard", func() {
			workDir, remoteDelete, _, localEdit, cleanup := setupQuarantinePathFixture(
				drainedPath,
			)
			defer cleanup()

			remoteDelete()
			localEdit("---\ntitle: a\n---\nLOCAL REPLICA EDIT\n")

			pg := git.New(
				workDir,
				metrics.NewMetrics(),
				libtime.NewCurrentDateTime(),
				"",
				git.NewMarkerResolver(workDir),
			)

			before := gatherResolverFailure("nested_source")
			Expect(pg.Pull(ctx)).To(Succeed())
			Expect(gatherResolverFailure("nested_source")-before).To(Equal(0.0),
				"an accepted drain must not increment nested_source")
		})
	})

	Context("a content conflict under _conflicts/ with no upstream deletion", func() {
		It("AC8: is resolved in place and keeps the local version", func() {
			workDir, _, remoteModify, localEdit, cleanup := setupQuarantinePathFixture(
				drainedPath,
			)
			defer cleanup()

			// The remote side carries invalid YAML frontmatter (the trigger the
			// defect was observed with), the local side a valid change — a content
			// conflict, not a drain.
			remoteModify("---\ntitle: [unclosed\n---\nREMOTE CHANGE\n")
			localEdit("---\ntitle: a\n---\nLOCAL CHANGE\n")

			absDrained := filepath.Join(workDir, drainedPath)
			contentBefore, readErr := os.ReadFile(absDrained)
			Expect(readErr).NotTo(HaveOccurred())
			statBefore, statErr := os.Stat(absDrained)
			Expect(statErr).NotTo(HaveOccurred())

			pg := git.New(
				workDir,
				metrics.NewMetrics(),
				libtime.NewCurrentDateTime(),
				"",
				git.NewYAMLMergeResolver(workDir, metrics.NewMetrics()),
			)

			logs, restore := captureSlogLogs()
			defer restore()

			// AC4, presence half: the category must be registered at init() with
			// value 0, not merely have a value of 0.
			Expect(hasResolverFailureSeries("nested_source")).To(BeTrue(),
				"nested_source must be pre-initialised in init()")

			before := gatherResolverFailure("nested_source")

			Expect(pg.Pull(ctx)).To(Succeed())

			Expect(gatherResolverFailure("nested_source")-before).To(Equal(1.0),
				"a skipped quarantined path must increment nested_source by exactly 1")

			// Negative evidence: no second _conflicts/ level was created.
			_, statErr = os.Stat(filepath.Join(workDir, "_conflicts", "_conflicts"))
			Expect(os.IsNotExist(statErr)).To(BeTrue(),
				"_conflicts/_conflicts must not exist after a skipped path")
			_, statErr = os.Stat(filepath.Join(workDir, ".git", "MERGE_HEAD"))
			Expect(os.IsNotExist(statErr)).To(BeTrue(),
				".git/MERGE_HEAD must not exist after the resolved merge")
			Expect(strings.TrimSpace(gitOutputStr(workDir, "status", "--porcelain"))).
				To(BeEmpty(), "the merge must commit, leaving a clean worktree")

			contentAfter, readErr := os.ReadFile(absDrained)
			Expect(readErr).NotTo(HaveOccurred())
			Expect(contentAfter).To(Equal(contentBefore))
			statAfter, statErr := os.Stat(absDrained)
			Expect(statErr).NotTo(HaveOccurred())
			Expect(statAfter.Mode()).To(Equal(statBefore.Mode()))

			Expect(strings.TrimSpace(gitOutputStr(workDir, "log", "-1", "--format=%s"))).
				To(HavePrefix("merge: resolved=[_conflicts/25 Tasks/Prev A.1791388434.md]"))

			Expect(strings.Count(logs.String(), "already under _conflicts/ skipped")).To(Equal(1))
			Expect(logs.String()).To(ContainSubstring(drainedPath))
		})
	})
})

// expectSpec015LockIn asserts the invariant pair every spec-015 resolution
// shape shares — the repository is not mid-merge, the working tree is clean,
// nothing sits under _conflicts/, no second _conflicts/ level exists, and no
// quarantine event was recorded — as a delta against the counter reading taken
// immediately before the pull. It deliberately re-asserts none of the positive
// evidence (commit message, restored content, push, INFO line) that the
// spec-015 Describe blocks already own.
func expectSpec015LockIn(workDir string, quarantinedBefore float64) {
	_, statErr := os.Stat(filepath.Join(workDir, ".git", "MERGE_HEAD"))
	Expect(os.IsNotExist(statErr)).To(BeTrue(),
		".git/MERGE_HEAD must not exist after the pull")
	Expect(strings.TrimSpace(gitOutputStr(workDir, "status", "--porcelain"))).
		To(BeEmpty(), "the working tree must be clean after the pull")
	Expect(countFilesUnder(filepath.Join(workDir, "_conflicts"))).To(Equal(0),
		"nothing may remain under _conflicts/")
	_, statErr = os.Stat(filepath.Join(workDir, "_conflicts", "_conflicts"))
	Expect(os.IsNotExist(statErr)).To(BeTrue(),
		"no second _conflicts/ level may be created")
	Expect(gatherQuarantinedFiles()-quarantinedBefore).To(Equal(0.0),
		"no quarantine event may be recorded")
}

var _ = Describe("Spec 015 regression lock-in", func() {
	var ctx context.Context

	BeforeEach(func() {
		ctx = context.Background()
	})

	It("AC3: a resolved modify/delete conflict leaves no merge and no quarantine residue", func() {
		workDir, remoteEdit, localDelete, cleanup := setupModifyDeleteFixture()
		defer cleanup()

		remoteEdit()
		localDelete()

		pg := git.New(
			workDir,
			metrics.NewMetrics(),
			libtime.NewCurrentDateTime(),
			"",
			git.NewMarkerResolver(workDir),
		)

		quarantinedBefore := gatherQuarantinedFiles()

		Expect(pg.Pull(ctx)).To(Succeed())

		expectSpec015LockIn(workDir, quarantinedBefore)
	})

	It(
		"AC6/AC7: an accepted drain leaves no merge, no quarantine residue and no quarantine event",
		func() {
			const drainedPath = "_conflicts/25 Tasks/Prev A.1791388434.md"

			workDir, remoteDelete, _, localEdit, cleanup := setupQuarantinePathFixture(drainedPath)
			defer cleanup()

			remoteDelete()
			localEdit("---\ntitle: a\n---\nLOCAL REPLICA EDIT\n")

			pg := git.New(
				workDir,
				metrics.NewMetrics(),
				libtime.NewCurrentDateTime(),
				"",
				git.NewMarkerResolver(workDir),
			)

			quarantinedBefore := gatherQuarantinedFiles()

			Expect(pg.Pull(ctx)).To(Succeed())

			expectSpec015LockIn(workDir, quarantinedBefore)
		},
	)
})

// syncBuffer is a goroutine-safe log sink. The push-retry cancellation spec
// polls it from a second goroutine while slog writes, so a bare bytes.Buffer
// would race.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.String()
}

// shellQuote wraps path in single quotes for a POSIX shell script.
func shellQuote(path string) string {
	return "'" + strings.ReplaceAll(path, "'", `'\''`) + "'"
}

// pushAttempts returns the number of pre-push/pre-receive hook invocations
// recorded in countFile.
func pushAttempts(countFile string) int {
	data, err := os.ReadFile(countFile)
	if os.IsNotExist(err) {
		return 0
	}
	Expect(err).NotTo(HaveOccurred())
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" {
		return 0
	}
	return len(strings.Split(trimmed, "\n"))
}

// installPushCountingHook installs a pre-push hook on the working repo that
// records one line per push attempt and allows the push. Returns the count file.
func installPushCountingHook(workDir string) string {
	countFile := filepath.Join(workDir, "push-attempts.log")
	hooksDir := filepath.Join(workDir, "hooks")
	Expect(os.MkdirAll(hooksDir, 0o750)).To(Succeed())
	hook := "#!/bin/sh\n" +
		"echo attempt >> " + shellQuote(countFile) + "\n" +
		"exit 0\n"
	Expect(os.WriteFile(filepath.Join(hooksDir, "pre-push"), []byte(hook), 0o755)).
		To(Succeed())
	runGit(workDir, "config", "core.hooksPath", "hooks")
	return countFile
}

// installPreReceiveRejection installs a pre-receive hook on the bare remote
// that records the attempt and rejects it. A pre-receive rejection surfaces as
// `! [remote rejected] ... (pre-receive hook declined)` — the terminal shape.
func installPreReceiveRejection(remoteDir string) string {
	countFile := filepath.Join(remoteDir, "rejected-attempts.log")
	hooksDir := filepath.Join(remoteDir, "hooks")
	Expect(os.MkdirAll(hooksDir, 0o750)).To(Succeed())
	hook := "#!/bin/sh\n" +
		"echo attempt >> " + shellQuote(countFile) + "\n" +
		"exit 1\n"
	Expect(os.WriteFile(filepath.Join(hooksDir, "pre-receive"), []byte(hook), 0o755)).
		To(Succeed())
	runGit(remoteDir, "config", "core.hooksPath", "hooks")
	return countFile
}

// installSlowPreReceiveHook installs a pre-receive hook on the bare remote that
// sleeps for five seconds and then accepts the push. A marker file makes the
// hook a no-op after its first run, so its own work cannot re-enter the
// operation under test. Returns the marker path.
func installSlowPreReceiveHook(remoteDir string) string {
	marker := filepath.Join(remoteDir, "slow-hook.marker")
	hooksDir := filepath.Join(remoteDir, "hooks")
	Expect(os.MkdirAll(hooksDir, 0o750)).To(Succeed())
	hook := "#!/bin/sh\n" +
		"if [ -f " + shellQuote(marker) + " ]; then exit 0; fi\n" +
		"touch " + shellQuote(marker) + "\n" +
		"sleep 5\n" +
		"exit 0\n"
	Expect(os.WriteFile(filepath.Join(hooksDir, "pre-receive"), []byte(hook), 0o755)).
		To(Succeed())
	runGit(remoteDir, "config", "core.hooksPath", "hooks")
	return marker
}

// pushOperationSamples returns the durations of every "push" observation
// recorded by fakeMetrics, ignoring the other operations a Pull records (such as
// "pull"). Asserting on ObserveGitOperationCallCount() directly would count them.
func pushOperationSamples(fakeMetrics *mocks.FakeMetrics) []float64 {
	samples := make([]float64, 0)
	for i := 0; i < fakeMetrics.ObserveGitOperationCallCount(); i++ {
		operation, duration := fakeMetrics.ObserveGitOperationArgsForCall(i)
		if operation == "push" {
			samples = append(samples, duration)
		}
	}
	return samples
}

// advanceFileLines returns the shell lines that write the competing commit's
// file. An empty conflictPath writes a fresh external-<n>.txt; a non-empty one
// overwrites that path so the retry merge conflicts.
func advanceFileLines(conflictPath string) string {
	if conflictPath == "" {
		return "echo \"external $n\" > \"external-$n.txt\"\n" +
			"git add \"external-$n.txt\"\n"
	}
	return "echo \"remote $n\" > " + shellQuote(conflictPath) + "\n" +
		"git add " + shellQuote(conflictPath) + "\n"
}

// installRemoteAdvanceOnFetch configures the working repo's origin so that each
// `git fetch` first serves the current remote state and then advances the bare
// remote with a competing commit pushed from a second clone. With once=true
// only the first fetch advances the remote.
//
// A pre-push hook cannot produce a client-side `(fetch first)` rejection: git
// reads the remote refs before running that hook, so an advance from inside it
// is rejected server-side as `(failed to update ref)`. The upload-pack wrapper
// advances the remote after the fetch response, which is exactly the window a
// lost push race lives in.
func installRemoteAdvanceOnFetch(workDir string, once bool, conflictPath string) string {
	remoteDir := strings.TrimSpace(gitOutputStr(workDir, "remote", "get-url", "origin"))
	branch := strings.TrimSpace(gitOutputStr(workDir, "rev-parse", "--abbrev-ref", "HEAD"))
	base, err := os.MkdirTemp("", "git-advance-*")
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(func() { _ = os.RemoveAll(base) })

	countFile := filepath.Join(base, "count")
	script := filepath.Join(base, "advance.sh")
	guard := ""
	if once {
		marker := filepath.Join(base, "once")
		guard = "[ -f " + shellQuote(marker) + " ] && exit 0\n" +
			": > " + shellQuote(marker) + "\n"
	}
	body := "#!/bin/sh\n" + guard +
		"COUNT=" + shellQuote(countFile) + "\n" +
		"n=0\n" +
		"[ -f \"$COUNT\" ] && n=$(cat \"$COUNT\")\n" +
		"n=$((n+1))\n" +
		"echo \"$n\" > \"$COUNT\"\n" +
		"REPO=\"$1\"\n" +
		"TMP=$(mktemp -d)\n" +
		"git clone -q \"$REPO\" \"$TMP\" || exit 0\n" +
		"cd \"$TMP\" || exit 0\n" +
		"git config user.email ext@example.com\n" +
		"git config user.name External\n" +
		"git checkout -q -B " + branch + " origin/" + branch + " 2>/dev/null || true\n" +
		advanceFileLines(conflictPath) +
		"git commit -q -m \"external-$n\"\n" +
		"git push -q origin " + branch + " || exit 0\n" +
		"cd /\n" +
		"rm -rf \"$TMP\"\n"
	Expect(os.WriteFile(script, []byte(body), 0o755)).To(Succeed())
	runGit(
		workDir,
		"config",
		"remote.origin.uploadpack",
		"sh -c 'git-upload-pack \"$1\"; "+script+" \"$1\"' --",
	)
	return remoteDir
}

var _ = Describe("Push retry", func() {
	var (
		ctx          context.Context
		workDir      string
		externalPush func(file, content string)
		cleanup      func()
		fakeMetrics  *mocks.FakeMetrics
		pg           git.Git
	)

	BeforeEach(func() {
		ctx = context.Background()
		workDir, externalPush, cleanup = setupPullFixture()
		fakeMetrics = &mocks.FakeMetrics{}
		pg = git.New(
			workDir,
			fakeMetrics,
			libtime.NewCurrentDateTime(),
			"",
			git.NewMarkerResolver(workDir),
		)
	})

	AfterEach(func() {
		cleanup()
	})

	It("retries a fetch-first rejection in-attempt and succeeds", func() {
		writeLocalCommit(workDir, "local.txt", "local\n")
		remoteDir := installRemoteAdvanceOnFetch(workDir, true, "")
		branch := strings.TrimSpace(gitOutputStr(workDir, "rev-parse", "--abbrev-ref", "HEAD"))

		logs, restore := captureSlogLogs()
		defer restore()

		Expect(pg.Pull(ctx)).To(Succeed())

		Expect(fakeMetrics.IncPushRetryCallCount()).To(Equal(1))
		logStr := logs.String()
		Expect(logStr).To(ContainSubstring("push retry"))
		Expect(logStr).To(ContainSubstring("push succeeded after retry"))
		Expect(gitOutputStr(remoteDir, "show", branch+":local.txt")).To(Equal("local\n"))
	})

	It("does not retry a plain successful push", func() {
		countFile := installPushCountingHook(workDir)
		writeLocalCommit(workDir, "local.txt", "local\n")

		logs, restore := captureSlogLogs()
		defer restore()

		Expect(pg.Pull(ctx)).To(Succeed())

		Expect(pushAttempts(countFile)).To(Equal(1))
		Expect(fakeMetrics.IncPushRetryCallCount()).To(Equal(0))
		Expect(logs.String()).NotTo(ContainSubstring("push retry"))
	})

	It("retries a fetch-first rejection from WriteFile via the lazy @{u} lookup", func() {
		// The remote is ahead before WriteFile runs, so its push is rejected
		// (fetch first) without any fetch having happened in this operation.
		externalPush("remote.txt", "remote\n")
		remoteDir := strings.TrimSpace(gitOutputStr(workDir, "remote", "get-url", "origin"))
		branch := strings.TrimSpace(gitOutputStr(workDir, "rev-parse", "--abbrev-ref", "HEAD"))

		Expect(pg.WriteFile(ctx, "written.txt", []byte("hello"))).To(Succeed())

		Expect(fakeMetrics.IncPushRetryCallCount()).To(Equal(1))
		Expect(gitOutputStr(remoteDir, "show", branch+":written.txt")).To(Equal("hello"))
	})

	It("does not retry a terminal remote rejection", func() {
		remoteDir := strings.TrimSpace(gitOutputStr(workDir, "remote", "get-url", "origin"))
		countFile := installPreReceiveRejection(remoteDir)
		writeLocalCommit(workDir, "local.txt", "local\n")

		logs, restore := captureSlogLogs()
		defer restore()

		err := pg.Pull(ctx)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("git [push]"))
		Expect(err.Error()).To(ContainSubstring("remote rejected"))
		Expect(pushAttempts(countFile)).To(Equal(1))
		Expect(fakeMetrics.IncPushRetryCallCount()).To(Equal(0))
		Expect(logs.String()).NotTo(ContainSubstring("push retry"))
	})

	It("bounds retries at five push attempts", func() {
		writeLocalCommit(workDir, "local.txt", "local\n")
		installRemoteAdvanceOnFetch(workDir, false, "")
		countFile := installPushCountingHook(workDir)

		err := pg.Pull(ctx)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("fetch first"))
		Expect(pushAttempts(countFile)).To(Equal(5))
		Expect(fakeMetrics.IncPushRetryCallCount()).To(Equal(4))
	})

	It("stops before the retry when the context is cancelled", func() {
		writeLocalCommit(workDir, "local.txt", "local\n")
		installRemoteAdvanceOnFetch(workDir, true, "")
		countFile := installPushCountingHook(workDir)

		logs := &syncBuffer{}
		prev := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{
			Level: slog.LevelInfo,
		})))
		defer slog.SetDefault(prev)

		cancelCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		watcherDone := make(chan struct{})
		go func() {
			defer close(watcherDone)
			deadline := time.Now().Add(10 * time.Second)
			for time.Now().Before(deadline) {
				if strings.Contains(logs.String(), "push retry") {
					cancel()
					return
				}
				time.Sleep(time.Millisecond)
			}
		}()

		err := pg.Pull(cancelCtx)
		<-watcherDone

		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("push retry cancelled"))
		Expect(pushAttempts(countFile)).To(Equal(1))
		Expect(fakeMetrics.IncPushRetryCallCount()).To(Equal(0))
	})

	It("aborts the merge and surfaces the error when the retry merge conflicts", func() {
		writeLocalCommit(workDir, "conflict.txt", "local\n")
		installRemoteAdvanceOnFetch(workDir, true, "conflict.txt")

		err := pg.Pull(ctx)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("merge origin/"))
		Expect(fakeMetrics.IncPushRetryCallCount()).To(Equal(1))

		// The half-finished merge must not be left in the tree.
		_, statErr := os.Stat(filepath.Join(workDir, ".git", "MERGE_HEAD"))
		Expect(os.IsNotExist(statErr)).To(BeTrue())
		Expect(strings.TrimSpace(gitOutputStr(workDir, "status", "--porcelain"))).To(BeEmpty())
	})

	It("reports the retry merge cause without echoing the merge output", func() {
		writeLocalCommit(workDir, "conflict.txt", "local\n")
		installRemoteAdvanceOnFetch(workDir, true, "conflict.txt")

		logs, restore := captureSlogLogs()
		defer restore()

		err := pg.Pull(ctx)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).NotTo(ContainSubstring("Merge conflict in conflict.txt"))
		Expect(err.Error()).To(HaveSuffix("exit status 1"))

		logStr := logs.String()
		Expect(logStr).To(ContainSubstring("git-rest: retry merge failed"))
		Expect(logStr).To(ContainSubstring("Merge conflict in conflict.txt"))
	})

	It("records one push sample for a plain successful push", func() {
		writeLocalCommit(workDir, "local.txt", "local\n")

		Expect(pg.Pull(ctx)).To(Succeed())

		samples := pushOperationSamples(fakeMetrics)
		Expect(samples).To(HaveLen(1))
		for i := 0; i < fakeMetrics.ObserveGitOperationCallCount(); i++ {
			operation, _ := fakeMetrics.ObserveGitOperationArgsForCall(i)
			Expect(operation).To(BeElementOf("push", "pull"))
		}
	})

	It("records one push sample for a terminal rejection", func() {
		remoteDir := strings.TrimSpace(gitOutputStr(workDir, "remote", "get-url", "origin"))
		installPreReceiveRejection(remoteDir)
		writeLocalCommit(workDir, "local.txt", "local\n")

		err := pg.Pull(ctx)
		Expect(err).To(HaveOccurred())
		Expect(pushOperationSamples(fakeMetrics)).To(HaveLen(1))
	})

	It("records one push sample per retry attempt", func() {
		writeLocalCommit(workDir, "local.txt", "local\n")
		installRemoteAdvanceOnFetch(workDir, true, "")

		Expect(pg.Pull(ctx)).To(Succeed())
		Expect(fakeMetrics.IncPushRetryCallCount()).To(Equal(1))

		Expect(pushOperationSamples(fakeMetrics)).To(HaveLen(2))
	})

	It("records a push sample when the push is killed by its context", func() {
		remoteDir := strings.TrimSpace(gitOutputStr(workDir, "remote", "get-url", "origin"))
		marker := installSlowPreReceiveHook(remoteDir)
		writeLocalCommit(workDir, "local.txt", "local\n")

		// Cancel only once the push is in flight: the hook writes its marker
		// before it sleeps, so the marker proves the push reached the remote.
		// A fixed deadline instead would usually expire during the fetch, and
		// the push would never be attempted — the observation would then have
		// nothing to record, which is a different case from a killed push.
		cancelCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		watcherDone := make(chan struct{})
		go func() {
			defer close(watcherDone)
			deadline := time.Now().Add(20 * time.Second)
			for time.Now().Before(deadline) {
				if _, statErr := os.Stat(marker); statErr == nil {
					cancel()
					return
				}
				time.Sleep(5 * time.Millisecond)
			}
		}()

		err := pg.Pull(cancelCtx)
		<-watcherDone

		Expect(err).To(HaveOccurred())
		Expect(pushOperationSamples(fakeMetrics)).To(HaveLen(1))
	})
})

var _ = Describe("Dirty tree rescue on the diverged path", func() {
	var (
		workDir       string
		advanceRemote func()
		remoteDir     string
		rescueCleanup func()
		pg            git.Git
		ctx           context.Context
	)

	BeforeEach(func() {
		ctx = context.Background()
		workDir, advanceRemote, _, remoteDir, rescueCleanup = setupRescueFixture()
		pg = git.New(
			workDir,
			metrics.NewMetrics(),
			libtime.NewCurrentDateTime(),
			"",
			git.NewMarkerResolver(workDir),
		)
	})

	AfterEach(func() {
		rescueCleanup()
	})

	It("AC1/AC2/AC7: rescues, merges, pushes and keeps the local commit", func() {
		// A local commit on its own file makes the branch diverged; the remote
		// commit touches the file the working tree will dirty.
		runGit(workDir, "config", "user.email", "test@example.com")
		runGit(workDir, "config", "user.name", "Test User")
		Expect(os.WriteFile(
			filepath.Join(workDir, "tasks", "z.md"), []byte("local only\n"), 0o600,
		)).To(Succeed())
		runGit(workDir, "add", "-A")
		runGit(workDir, "commit", "-m", "local work")
		advanceRemote()
		Expect(os.WriteFile(
			filepath.Join(workDir, "tasks", "x.md"),
			[]byte("line one\nLOCAL UNCOMMITTED EDIT\n"),
			0o600,
		)).To(Succeed())

		before := gatherPullRescues()
		Expect(pg.Pull(ctx)).To(Succeed())

		Expect(strings.TrimSpace(gitOutputStr(workDir, "status", "--porcelain"))).To(BeEmpty())
		logs := gitOutputStr(workDir, "log", "--oneline")
		Expect(strings.Count(logs, "local work")).To(Equal(1))
		Expect(strings.Count(logs, "external: touches x")).To(Equal(1))
		Expect(gatherPullRescues() - before).To(Equal(1.0))

		refs := strings.Fields(strings.TrimSpace(gitOutputStr(
			workDir, "for-each-ref", "--format=%(refname)", "refs/heads/rescue/",
		)))
		Expect(refs).To(HaveLen(1))
		commit := strings.TrimSpace(gitOutputStr(workDir, "rev-parse", refs[0]))
		Expect(gitOutputStr(workDir, "show", commit+":tasks/x.md")).
			To(ContainSubstring("LOCAL UNCOMMITTED EDIT"))
		Expect(strings.TrimSpace(gitOutputStr(
			workDir, "ls-remote", "--heads", "origin", "refs/heads/rescue/*",
		))).To(ContainSubstring(refs[0]))
	})

	It("returns the rescue error, keeps HEAD and the dirty tree, and leaves no MERGE_HEAD", func() {
		runGit(workDir, "config", "user.email", "test@example.com")
		runGit(workDir, "config", "user.name", "Test User")
		Expect(os.WriteFile(
			filepath.Join(workDir, "tasks", "z.md"), []byte("local only\n"), 0o600,
		)).To(Succeed())
		runGit(workDir, "add", "-A")
		runGit(workDir, "commit", "-m", "local work")
		advanceRemote()
		Expect(os.WriteFile(
			filepath.Join(workDir, "tasks", "x.md"),
			[]byte("line one\nLOCAL UNCOMMITTED EDIT\n"),
			0o600,
		)).To(Succeed())
		headBefore := strings.TrimSpace(gitOutputStr(workDir, "rev-parse", "HEAD"))

		// A pre-receive hook in the bare remote rejects rescue/* refs.
		hooksDir := filepath.Join(remoteDir, "hooks")
		Expect(os.MkdirAll(hooksDir, 0o750)).To(Succeed())
		hook := "#!/bin/sh\n" +
			"while read old new ref; do\n" +
			"  case \"$ref\" in refs/heads/rescue/*) echo \"rejected by test hook\" >&2; exit 1;; esac\n" +
			"done\n" +
			"exit 0\n"
		Expect(os.WriteFile(filepath.Join(hooksDir, "pre-receive"), []byte(hook), 0o755)).
			To(Succeed())
		runGit(remoteDir, "config", "core.hooksPath", "hooks")

		err := pg.Pull(ctx)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("rescue push failed"))

		Expect(strings.TrimSpace(gitOutputStr(workDir, "rev-parse", "HEAD"))).To(Equal(headBefore))
		Expect(gitOutputStr(workDir, "status", "--porcelain")).To(ContainSubstring(" M tasks/x.md"))
		_, statErr := os.Stat(filepath.Join(workDir, ".git", "MERGE_HEAD"))
		Expect(os.IsNotExist(statErr)).To(BeTrue())
	})
})

var _ = Describe("Per-cycle stale lock cleanup", func() {
	var (
		workDir      string
		externalPush func(file, content string)
		pullCleanup  func()
		pg           git.Git
		ctx          context.Context
	)

	BeforeEach(func() {
		ctx = context.Background()
		// The liveness probe is inconclusive when /proc contains a process owned
		// by another uid whose fd directory this process cannot read (e.g. the
		// container's root-owned egress proxy). No lock-cleanup decision can be
		// made in that environment, so these specs would fail for reasons
		// unrelated to the code under test.
		probePath := filepath.Join(GinkgoT().TempDir(), "probe.lock")
		Expect(os.WriteFile(probePath, nil, 0o600)).To(Succeed())
		if _, determined := git.LockHeldByProcess(ctx, probePath); !determined {
			Skip("lock liveness probe is inconclusive in this environment")
		}
		workDir, externalPush, pullCleanup = setupPullFixture()
		pg = git.New(
			workDir,
			metrics.NewMetrics(),
			libtime.NewCurrentDateTime(),
			"",
			git.NewMarkerResolver(workDir),
		)
	})

	AfterEach(func() {
		pullCleanup()
	})

	It("AC4: removes a lock created after boot and completes the fast-forward", func() {
		externalPush("remote.txt", "remote\n")
		Expect(os.WriteFile(
			filepath.Join(workDir, ".git", "index.lock"), nil, 0o600,
		)).To(Succeed())
		logs, restore := captureSlogLogs()
		defer restore()

		Expect(pg.Pull(ctx)).To(Succeed())

		Expect(filepath.Join(workDir, ".git", "index.lock")).NotTo(BeAnExistingFile())
		Expect(strings.TrimSpace(gitOutputStr(workDir, "status", "--porcelain"))).To(BeEmpty())
		Expect(strings.TrimSpace(gitOutputStr(workDir, "rev-parse", "HEAD"))).
			To(Equal(strings.TrimSpace(gitOutputStr(workDir, "rev-parse", "@{u}"))))
		Expect(strings.Count(logs.String(), "stale lock removed during pull cycle")).To(Equal(1))
	})

	It("AC5: leaves a lock held by a live process in place", func() {
		externalPush("remote.txt", "remote\n")
		// A pure file-descriptor holder: this test process holds the file open.
		// Do NOT use flock/fcntl, and do NOT use a git command as the holder —
		// git exits immediately when the lock already exists.
		holder, err := os.OpenFile(
			filepath.Join(workDir, ".git", "index.lock"), os.O_CREATE|os.O_RDWR, 0o600,
		)
		Expect(err).NotTo(HaveOccurred())
		defer func() { _ = holder.Close() }()

		logs, restore := captureSlogLogs()
		defer restore()

		// The held lock blocks the cycle; the assertion is that it survives.
		Expect(pg.Pull(ctx)).To(HaveOccurred())

		Expect(filepath.Join(workDir, ".git", "index.lock")).To(BeAnExistingFile())
		Expect(logs.String()).NotTo(ContainSubstring("stale lock removed during pull cycle"))
	})

	It("AC6: covers every *.lock under .git and touches no non-lock file", func() {
		externalPush("remote.txt", "remote\n")
		Expect(os.WriteFile(
			filepath.Join(workDir, ".git", "HEAD.lock"), nil, 0o600,
		)).To(Succeed())

		Expect(pg.Pull(ctx)).To(Succeed())

		Expect(filepath.Join(workDir, ".git", "HEAD.lock")).NotTo(BeAnExistingFile())
		Expect(filepath.Join(workDir, ".git", "index")).To(BeAnExistingFile())
		Expect(strings.TrimSpace(gitOutputStr(workDir, "status", "--porcelain"))).To(BeEmpty())
	})

	It("leaves a lock in place when liveness cannot be determined", func() {
		lockPath := filepath.Join(workDir, ".git", "index.lock")
		Expect(os.WriteFile(lockPath, nil, 0o600)).To(Succeed())
		logs, restore := captureSlogLogs()
		defer restore()

		cleanupCycle := git.CleanupStaleLocksForCycle(
			workDir,
			func(context.Context, string) (bool, bool) { return false, false },
		)
		Expect(cleanupCycle(ctx)).To(Succeed())

		Expect(lockPath).To(BeAnExistingFile())
		Expect(logs.String()).NotTo(ContainSubstring("stale lock removed during pull cycle"))
		Expect(strings.Count(logs.String(), "liveness undetermined")).To(Equal(1))
	})

	It("probes a free lock and a live file-descriptor holder", func() {
		lockPath := filepath.Join(GinkgoT().TempDir(), "index.lock")
		Expect(os.WriteFile(lockPath, nil, 0o600)).To(Succeed())

		held, determined := git.LockHeldByProcess(ctx, lockPath)
		Expect(determined).To(BeTrue())
		Expect(held).To(BeFalse())

		holder, err := os.OpenFile(lockPath, os.O_RDWR, 0o600)
		Expect(err).NotTo(HaveOccurred())
		defer func() { _ = holder.Close() }()

		held, determined = git.LockHeldByProcess(ctx, lockPath)
		Expect(determined).To(BeTrue())
		Expect(held).To(BeTrue())
	})

	It("treats a vanished lock as free and a missing .git as a no-op", func() {
		held, determined := git.LockHeldByProcess(
			ctx, filepath.Join(GinkgoT().TempDir(), "absent.lock"),
		)
		Expect(determined).To(BeTrue())
		Expect(held).To(BeFalse())

		cleanupCycle := git.CleanupStaleLocksForCycle(
			GinkgoT().TempDir(),
			func(context.Context, string) (bool, bool) { return false, true },
		)
		Expect(cleanupCycle(ctx)).To(Succeed())
	})
})

var _ = Describe("lsof -t output parsing", func() {
	It("treats real lsof output as evidence", func() {
		pids, ok := git.ParseLsofPIDList("1234\n5678\n")
		Expect(ok).To(BeTrue())
		Expect(pids).To(Equal([]string{"1234", "5678"}))
	})

	It("treats the busybox listing as no evidence", func() {
		// Measured from the busybox lsof applet at /usr/bin/lsof in the agent
		// image: -t is ignored and a full open-file listing is printed.
		out := "1\t/bin/busybox\t0\t/dev/null\n" +
			"1\t/bin/busybox\t1\tpipe:[2033249]\n" +
			"1\t/bin/busybox\t2\tpipe:[2033250]\n"
		pids, ok := git.ParseLsofPIDList(out)
		Expect(ok).To(BeFalse())
		Expect(pids).To(BeEmpty())
	})

	It("treats empty output as no evidence", func() {
		for _, out := range []string{"", "  \n\n "} {
			pids, ok := git.ParseLsofPIDList(out)
			Expect(ok).To(BeFalse())
			Expect(pids).To(BeEmpty())
		}
	})

	It("treats a non-pid token as no evidence", func() {
		pids, ok := git.ParseLsofPIDList("1234\nnot-a-pid\n")
		Expect(ok).To(BeFalse())
		Expect(pids).To(BeEmpty())
	})

	It("treats zero as no pid", func() {
		pids, ok := git.ParseLsofPIDList("0\n")
		Expect(ok).To(BeFalse())
		Expect(pids).To(BeEmpty())
	})

	It("treats a signed number as no pid", func() {
		pids, ok := git.ParseLsofPIDList("+1234\n")
		Expect(ok).To(BeFalse())
		Expect(pids).To(BeEmpty())
	})

	Context("lockHeldByLsof with a stub lsof on PATH", func() {
		var lockPath string

		installStub := func(body string) {
			dir := GinkgoT().TempDir()
			script := filepath.Join(dir, "lsof")
			Expect(os.WriteFile(
				script, []byte("#!/bin/sh\n"+body+"\n"), 0o755,
			)).To(Succeed())
			GinkgoT().Setenv(
				"PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"),
			)
		}

		BeforeEach(func() {
			lockPath = filepath.Join(GinkgoT().TempDir(), "index.lock")
			Expect(os.WriteFile(lockPath, nil, 0o600)).To(Succeed())
		})

		It("treats a busybox-shaped listing as undetermined", func() {
			installStub("printf '1\\t/bin/busybox\\t0\\t/dev/null\\n'")
			held, determined := git.LockHeldByLsof(context.Background(), lockPath)
			Expect(held).To(BeFalse())
			Expect(determined).To(BeFalse())
		})

		It("treats a bare pid list as a determined held", func() {
			installStub("printf '1234\\n'")
			held, determined := git.LockHeldByLsof(context.Background(), lockPath)
			Expect(held).To(BeTrue())
			Expect(determined).To(BeTrue())
		})

		It("treats exit 1 with empty stderr as a determined free", func() {
			installStub("exit 1")
			held, determined := git.LockHeldByLsof(context.Background(), lockPath)
			Expect(held).To(BeFalse())
			Expect(determined).To(BeTrue())
		})
	})
})

var _ = Describe("Dirty tree rescue on the push-retry path", func() {
	var (
		workDir       string
		advanceRemote func()
		rescueCleanup func()
		pg            git.Git
		ctx           context.Context
	)

	upstreamRef := func() string {
		return strings.TrimSpace(gitOutputStr(
			workDir, "rev-parse", "--abbrev-ref", "--symbolic-full-name", "@{u}",
		))
	}
	rescueRefs := func() string {
		return strings.TrimSpace(gitOutputStr(
			workDir, "for-each-ref", "--format=%(refname)", "refs/heads/rescue/",
		))
	}
	commitLocalWork := func() {
		runGit(workDir, "config", "user.email", "test@example.com")
		runGit(workDir, "config", "user.name", "Test User")
		Expect(os.WriteFile(
			filepath.Join(workDir, "tasks", "z.md"), []byte("local only\n"), 0o600,
		)).To(Succeed())
		runGit(workDir, "add", "-A")
		runGit(workDir, "commit", "-m", "local work")
	}

	BeforeEach(func() {
		ctx = context.Background()
		workDir, advanceRemote, _, _, rescueCleanup = setupRescueFixture()
		pg = git.New(
			workDir,
			metrics.NewMetrics(),
			libtime.NewCurrentDateTime(),
			"",
			git.NewMarkerResolver(workDir),
		)
	})

	AfterEach(func() {
		rescueCleanup()
	})

	It("rescues the dirty tree, then merges, keeping the local commit", func() {
		commitLocalWork()
		advanceRemote()
		Expect(os.WriteFile(
			filepath.Join(workDir, "tasks", "x.md"),
			[]byte("line one\nLOCAL UNCOMMITTED EDIT\n"),
			0o600,
		)).To(Succeed())

		before := gatherPullRescues()
		Expect(git.RetryPushForTest(ctx, pg, upstreamRef(), 2)).To(Succeed())

		Expect(strings.TrimSpace(gitOutputStr(workDir, "status", "--porcelain"))).To(BeEmpty())
		Expect(gitOutputStr(workDir, "log", "--oneline")).To(ContainSubstring("local work"))
		Expect(gatherPullRescues() - before).To(Equal(1.0))

		refs := strings.Fields(rescueRefs())
		Expect(refs).To(HaveLen(1))
		commit := strings.TrimSpace(gitOutputStr(workDir, "rev-parse", refs[0]))
		Expect(gitOutputStr(workDir, "show", commit+":tasks/x.md")).
			To(ContainSubstring("LOCAL UNCOMMITTED EDIT"))
	})

	It("AC7: a clean tree on the retry path merges without a rescue", func() {
		commitLocalWork()
		advanceRemote()

		before := gatherPullRescues()
		Expect(git.RetryPushForTest(ctx, pg, upstreamRef(), 2)).To(Succeed())

		Expect(strings.TrimSpace(gitOutputStr(workDir, "status", "--porcelain"))).To(BeEmpty())
		Expect(gitOutputStr(workDir, "log", "--oneline")).To(ContainSubstring("local work"))
		Expect(rescueRefs()).To(BeEmpty())
		Expect(gatherPullRescues() - before).To(Equal(0.0))
	})
})

var _ = Describe("Dirty tree rescue on the diverged path — rejected rescue push", func() {
	var (
		workDir       string
		advanceRemote func()
		remoteDir     string
		rescueCleanup func()
		pg            git.Git
		ctx           context.Context
	)

	BeforeEach(func() {
		ctx = context.Background()
		workDir, advanceRemote, _, remoteDir, rescueCleanup = setupRescueFixture()
		pg = git.New(
			workDir,
			metrics.NewMetrics(),
			libtime.NewCurrentDateTime(),
			"",
			git.NewMarkerResolver(workDir),
		)
	})

	AfterEach(func() {
		rescueCleanup()
	})

	It("a rejected rescue push resets nothing on the diverged path", func() {
		runGit(workDir, "config", "user.email", "test@example.com")
		runGit(workDir, "config", "user.name", "Test User")
		Expect(os.WriteFile(
			filepath.Join(workDir, "tasks", "z.md"), []byte("local only\n"), 0o600,
		)).To(Succeed())
		runGit(workDir, "add", "-A")
		runGit(workDir, "commit", "-m", "local work")
		advanceRemote()
		Expect(os.WriteFile(
			filepath.Join(workDir, "tasks", "x.md"),
			[]byte("line one\nLOCAL UNCOMMITTED EDIT\n"),
			0o600,
		)).To(Succeed())

		headBefore := strings.TrimSpace(gitOutputStr(workDir, "rev-parse", "HEAD"))

		// A pre-receive hook in the bare remote rejects rescue/* refs. Point the bare
		// repo at its own hooks directory: a global core.hooksPath would make git
		// ignore the per-repo hooks/ directory and this test would false-pass.
		hooksDir := filepath.Join(remoteDir, "hooks")
		Expect(os.MkdirAll(hooksDir, 0o750)).To(Succeed())
		hook := "#!/bin/sh\n" +
			"while read old new ref; do\n" +
			"  case \"$ref\" in refs/heads/rescue/*) echo \"rejected by test hook\" >&2; exit 1;; esac\n" +
			"done\n" +
			"exit 0\n"
		Expect(os.WriteFile(filepath.Join(hooksDir, "pre-receive"), []byte(hook), 0o755)).
			To(Succeed())
		runGit(remoteDir, "config", "core.hooksPath", "hooks")

		err := pg.Pull(ctx)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("rescue push failed"))

		// Nothing was reset and nothing was cleaned: HEAD unmoved, the edit still in
		// the working tree, and the local rescue ref present for a manual retry.
		Expect(strings.TrimSpace(gitOutputStr(workDir, "rev-parse", "HEAD"))).To(Equal(headBefore))
		Expect(gitOutputStr(workDir, "status", "--porcelain")).To(ContainSubstring(" M tasks/x.md"))
		Expect(gitOutputStr(workDir, "log", "--oneline")).To(ContainSubstring("local work"))
		Expect(gitOutputStr(
			workDir, "ls-remote", "--heads", "origin", "refs/heads/rescue/*",
		)).To(BeEmpty())
		// The local rescue ref is the manual-retry path the docs promise.
		Expect(strings.Fields(strings.TrimSpace(gitOutputStr(
			workDir, "for-each-ref", "--format=%(refname)", "refs/heads/rescue/",
		)))).To(HaveLen(1))
	})
})
