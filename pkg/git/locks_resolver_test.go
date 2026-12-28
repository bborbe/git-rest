// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package git_test

import (
	"context"
	stderrors "errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/git-rest/mocks"
	"github.com/bborbe/git-rest/pkg/git"
)

const (
	resolverRemoteLockFM = "title: Task\n" +
		"lock_cluster: \"remote\"\n" +
		"lock_job: \"remote-job\"\n" +
		"lock_id: \"remote-lock\"\n" +
		"lock_valid_until: \"2099-01-01T00:00:00Z\"\n" +
		"lock_keys: [\"task/remote\"]\n"
	resolverOursLockFM = "title: Task\n" +
		"lock_cluster: \"ours\"\n" +
		"lock_job: \"ours-job\"\n" +
		"lock_id: \"ours-lock\"\n" +
		"lock_valid_until: \"2099-01-01T00:00:00Z\"\n" +
		"lock_keys: [\"task/ours\"]\n"
)

func readResolverLockFields(path string) git.LockFields {
	raw, err := os.ReadFile(path)
	Expect(err).NotTo(HaveOccurred())
	fields, _, parseErr := git.ParseLockFieldsForTest(raw)
	Expect(parseErr).NotTo(HaveOccurred())
	return fields
}

func lockResolverGit(dir string, args ...string) string {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	Expect(err).NotTo(HaveOccurred(), "git %v: %s", args, string(out))
	return string(out)
}

func lockResolverGitInput(dir, input string, args ...string) string {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Stdin = strings.NewReader(input)
	out, err := cmd.CombinedOutput()
	Expect(err).NotTo(HaveOccurred(), "git %v: %s", args, string(out))
	return string(out)
}

var _ = Describe("Lock field conflict resolver", func() {
	ctx := context.Background()

	Describe("YAML merge resolver", func() {
		It("keeps the remote lock fields verbatim and never unions lock_keys", func() {
			oursFM := "title: Task\n" +
				"lock_cluster: \"ours\"\n" +
				"lock_job: \"ours-job\"\n" +
				"lock_id: \"ours-lock\"\n" +
				"lock_valid_until: \"2099-01-01T00:00:00Z\"\n" +
				"lock_keys: [\"task/ours\", \"task/extra\"]\n"
			workDir, rel, cleanup := setupYAMLConflictRepo(
				oursFM, "ours body",
				resolverRemoteLockFM, "theirs body",
			)
			defer cleanup()

			r := git.NewYAMLMergeResolver(
				workDir,
				&mocks.FakeMetrics{},
				git.WithRemoteLockFields(true),
			)
			Expect(r.Resolve(ctx, []string{rel})).To(Succeed())

			fields := readResolverLockFields(filepath.Join(workDir, rel))
			Expect(fields.LockCluster).To(Equal("remote"))
			Expect(fields.LockJob).To(Equal("remote-job"))
			Expect(fields.LockID).To(Equal("remote-lock"))
			Expect(fields.LockValidUntil).To(Equal("2099-01-01T00:00:00Z"))
			Expect(fields.LockKeys).To(Equal([]string{"task/remote"}))

			raw, err := os.ReadFile(filepath.Join(workDir, rel))
			Expect(err).NotTo(HaveOccurred())
			Expect(string(raw)).NotTo(ContainSubstring("task/ours"))
			Expect(string(raw)).NotTo(ContainSubstring("task/extra"))
		})

		It(
			"lets the remote side win when the local side carries the remote state plus a key",
			func() {
				oursFM := "title: Task\n" +
					"lock_cluster: \"remote\"\n" +
					"lock_job: \"remote-job\"\n" +
					"lock_id: \"remote-lock\"\n" +
					"lock_valid_until: \"2099-01-01T00:00:00Z\"\n" +
					"lock_keys: [\"task/remote\", \"task/ours-extra\"]\n"
				workDir, rel, cleanup := setupYAMLConflictRepo(
					oursFM, "ours body",
					resolverRemoteLockFM, "theirs body",
				)
				defer cleanup()

				r := git.NewYAMLMergeResolver(
					workDir,
					&mocks.FakeMetrics{},
					git.WithRemoteLockFields(true),
				)
				Expect(r.Resolve(ctx, []string{rel})).To(Succeed())

				fields := readResolverLockFields(filepath.Join(workDir, rel))
				Expect(fields.LockKeys).To(Equal([]string{"task/remote"}))
			},
		)

		It("removes all lock_* keys when the remote side cleared them", func() {
			oursFM := "title: Ours\n" +
				"lock_cluster: \"ours\"\n" +
				"lock_job: \"ours-job\"\n" +
				"lock_id: \"ours-lock\"\n" +
				"lock_valid_until: \"2099-01-01T00:00:00Z\"\n" +
				"lock_keys: [\"task/ours\"]\n"
			workDir, rel, cleanup := setupYAMLConflictRepo(
				oursFM, "ours body",
				"title: Remote\n", "theirs body",
			)
			defer cleanup()

			r := git.NewYAMLMergeResolver(
				workDir,
				&mocks.FakeMetrics{},
				git.WithRemoteLockFields(true),
			)
			Expect(r.Resolve(ctx, []string{rel})).To(Succeed())

			raw, err := os.ReadFile(filepath.Join(workDir, rel))
			Expect(err).NotTo(HaveOccurred())
			Expect(string(raw)).NotTo(ContainSubstring("lock_"))
			fields := readResolverLockFields(filepath.Join(workDir, rel))
			Expect(fields.LockID).To(BeEmpty())
		})

		It("keeps the existing merge rules for other frontmatter keys and body", func() {
			oursFM := "title: Ours\na: 1\n" +
				"lock_cluster: \"ours\"\n" +
				"lock_job: \"ours-job\"\n" +
				"lock_id: \"ours-lock\"\n" +
				"lock_valid_until: \"2099-01-01T00:00:00Z\"\n" +
				"lock_keys: [\"task/ours\"]\n"
			theirsFM := "title: Theirs\nb: 2\n" +
				"lock_cluster: \"remote\"\n" +
				"lock_job: \"remote-job\"\n" +
				"lock_id: \"remote-lock\"\n" +
				"lock_valid_until: \"2099-01-01T00:00:00Z\"\n" +
				"lock_keys: [\"task/remote\"]\n"
			workDir, rel, cleanup := setupYAMLConflictRepo(
				oursFM, "ours body",
				theirsFM, "theirs body",
			)
			defer cleanup()

			r := git.NewYAMLMergeResolver(
				workDir,
				&mocks.FakeMetrics{},
				git.WithRemoteLockFields(true),
			)
			Expect(r.Resolve(ctx, []string{rel})).To(Succeed())

			abs := filepath.Join(workDir, rel)
			fm := parseFrontmatterOf(abs)
			Expect(fm).To(HaveKeyWithValue("title", "Theirs"))
			Expect(fm).To(HaveKeyWithValue("a", 1))
			Expect(fm).To(HaveKeyWithValue("b", 2))
			Expect(bodyOf(abs)).To(Equal("ours body\n\ntheirs body"))
			Expect(readResolverLockFields(abs).LockID).To(Equal("remote-lock"))
		})

		It("keeps the legacy output when remote lock fields are disabled", func() {
			oursFM := "title: Ours\n" +
				"lock_cluster: \"ours\"\n" +
				"lock_job: \"ours-job\"\n" +
				"lock_id: \"ours-lock\"\n" +
				"lock_valid_until: \"2099-01-01T00:00:00Z\"\n" +
				"lock_keys: [\"task/ours\"]\n"
			workDir, rel, cleanup := setupYAMLConflictRepo(
				oursFM, "ours body",
				"title: Remote\n", "theirs body",
			)
			defer cleanup()

			r := git.NewYAMLMergeResolver(
				workDir,
				&mocks.FakeMetrics{},
				git.WithRemoteLockFields(false),
			)
			Expect(r.Resolve(ctx, []string{rel})).To(Succeed())

			fields := readResolverLockFields(filepath.Join(workDir, rel))
			Expect(fields.LockID).To(Equal("ours-lock"))
			Expect(fields.LockKeys).To(Equal([]string{"task/ours"}))
		})
	})

	Describe("Vault-api merge resolver", func() {
		It("restores the remote side's lock fields over the returned merge", func() {
			workDir, rel, cleanup := setupYAMLConflictRepo(
				resolverOursLockFM, "ours body",
				resolverRemoteLockFM, "theirs body",
			)
			defer cleanup()

			client := &mocks.FakeVaultAPIMergeClient{}
			client.MergeReturns(git.VaultAPIMergeResult{
				Result: "merged",
				Content: "---\ntitle: Merged\n" +
					"lock_cluster: \"ours\"\n" +
					"lock_job: \"ours-job\"\n" +
					"lock_id: \"ours-lock\"\n" +
					"lock_valid_until: \"2099-01-01T00:00:00Z\"\n" +
					"lock_keys: [\"task/remote\", \"task/ours\"]\n" +
					"---\nbody\n",
			}, nil)
			fallback := &mocks.FakeConflictResolver{}
			r := git.NewVaultAPIMergeResolver(
				workDir,
				client,
				fallback,
				&mocks.FakeMetrics{},
				git.WithRemoteLockFields(true),
			)
			Expect(r.Resolve(ctx, []string{rel})).To(Succeed())
			Expect(fallback.ResolveCallCount()).To(Equal(0))

			fields := readResolverLockFields(filepath.Join(workDir, rel))
			Expect(fields.LockCluster).To(Equal("remote"))
			Expect(fields.LockJob).To(Equal("remote-job"))
			Expect(fields.LockID).To(Equal("remote-lock"))
			Expect(fields.LockValidUntil).To(Equal("2099-01-01T00:00:00Z"))
			Expect(fields.LockKeys).To(Equal([]string{"task/remote"}))
		})

		It("keeps the vault-api content verbatim when remote lock fields are disabled", func() {
			workDir, rel, cleanup := setupYAMLConflictRepo(
				resolverOursLockFM, "ours body",
				resolverRemoteLockFM, "theirs body",
			)
			defer cleanup()

			merged := "---\ntitle: Merged\n" +
				"lock_cluster: \"ours\"\n" +
				"lock_job: \"ours-job\"\n" +
				"lock_id: \"ours-lock\"\n" +
				"lock_valid_until: \"2099-01-01T00:00:00Z\"\n" +
				"lock_keys: [\"task/remote\", \"task/ours\"]\n" +
				"---\nbody\n"
			client := &mocks.FakeVaultAPIMergeClient{}
			client.MergeReturns(git.VaultAPIMergeResult{Result: "merged", Content: merged}, nil)
			fallback := &mocks.FakeConflictResolver{}
			r := git.NewVaultAPIMergeResolver(
				workDir,
				client,
				fallback,
				&mocks.FakeMetrics{},
				git.WithRemoteLockFields(false),
			)
			Expect(r.Resolve(ctx, []string{rel})).To(Succeed())

			raw, err := os.ReadFile(filepath.Join(workDir, rel))
			Expect(err).NotTo(HaveOccurred())
			Expect(string(raw)).To(Equal(merged))
		})
	})

	It("keeps the remote lock fields after an end-to-end Pull conflict", func() {
		root := GinkgoT().TempDir()
		bare := filepath.Join(root, "origin.git")
		Expect(os.MkdirAll(bare, 0o750)).To(Succeed())
		lockResolverGit(root, "init", "--bare", "--initial-branch=main", bare)

		seed := filepath.Join(root, "seed")
		lockResolverGit(root, "init", "-q", "-b", "main", seed)
		lockResolverGit(seed, "config", "user.email", "test@example.com")
		lockResolverGit(seed, "config", "user.name", "Test")
		Expect(os.MkdirAll(filepath.Join(seed, "25 Tasks"), 0o750)).To(Succeed())
		base := "---\ntitle: Task\nstatus: in_progress\nphase: execution\n" +
			"lock_cluster: \"base\"\n" +
			"lock_job: \"base-job\"\n" +
			"lock_id: \"base-lock\"\n" +
			"lock_valid_until: \"2099-01-01T00:00:00Z\"\n" +
			"lock_keys: [\"task/base\"]\n" +
			"---\nbody\n"
		taskRel := "25 Tasks/task.md"
		Expect(
			os.WriteFile(filepath.Join(seed, taskRel), []byte(base), 0o600),
		).To(Succeed())
		lockResolverGit(seed, "add", "-A")
		lockResolverGit(seed, "commit", "-q", "-m", "init")
		lockResolverGit(seed, "remote", "add", "origin", bare)
		lockResolverGit(seed, "push", "origin", "main")
		lockResolverGit(bare, "symbolic-ref", "HEAD", "refs/heads/main")

		work := filepath.Join(root, "work")
		other := filepath.Join(root, "other")
		lockResolverGit(root, "clone", bare, work)
		lockResolverGit(root, "clone", bare, other)
		for _, dir := range []string{work, other} {
			lockResolverGit(dir, "config", "user.email", "test@example.com")
			lockResolverGit(dir, "config", "user.name", "Test")
		}

		ours := "---\ntitle: Task\nstatus: in_progress\nphase: execution\n" +
			"lock_cluster: \"ours\"\n" +
			"lock_job: \"ours-job\"\n" +
			"lock_id: \"ours-lock\"\n" +
			"lock_valid_until: \"2099-01-01T00:00:00Z\"\n" +
			"lock_keys: [\"task/ours\", \"task/shared\"]\n" +
			"---\nours body\n"
		theirs := "---\ntitle: Task\nstatus: in_progress\nphase: execution\n" +
			"lock_cluster: \"remote\"\n" +
			"lock_job: \"remote-job\"\n" +
			"lock_id: \"remote-lock\"\n" +
			"lock_valid_until: \"2099-01-01T00:00:00Z\"\n" +
			"lock_keys: [\"task/remote\", \"task/shared\"]\n" +
			"---\ntheirs body\n"
		Expect(os.WriteFile(filepath.Join(work, taskRel), []byte(ours), 0o600)).To(Succeed())
		lockResolverGit(work, "add", "--", taskRel)
		lockResolverGit(work, "commit", "-q", "-m", "ours change")
		Expect(os.WriteFile(filepath.Join(other, taskRel), []byte(theirs), 0o600)).To(Succeed())
		lockResolverGit(other, "add", "--", taskRel)
		lockResolverGit(other, "commit", "-q", "-m", "theirs change")
		lockResolverGit(other, "push", "origin", "main")

		resolver := git.NewYAMLMergeResolver(
			work,
			&mocks.FakeMetrics{},
			git.WithRemoteLockFields(true),
		)
		client := git.New(
			work,
			&noopMetrics{},
			libtime.NewCurrentDateTime(),
			"",
			resolver,
			git.WithLockEnabled(true),
		)
		Expect(client.Pull(ctx)).To(Succeed())

		remoteContent := lockResolverGit(bare, "show", "refs/heads/main:"+taskRel)
		fields, _, parseErr := git.ParseLockFieldsForTest([]byte(remoteContent))
		Expect(parseErr).NotTo(HaveOccurred())
		Expect(fields.LockCluster).To(Equal("remote"))
		Expect(fields.LockJob).To(Equal("remote-job"))
		Expect(fields.LockID).To(Equal("remote-lock"))
		Expect(fields.LockKeys).To(Equal([]string{"task/remote", "task/shared"}))
		Expect(remoteContent).NotTo(ContainSubstring("task/ours"))
		Expect(remoteContent).NotTo(ContainSubstring("ours-lock"))
	})

	Describe("Remote lock state fail-closed", func() {
		oursLockMerged := "---\ntitle: Merged\n" +
			"lock_cluster: \"ours\"\nlock_job: \"ours-job\"\nlock_id: \"ours-lock\"\n" +
			"lock_valid_until: \"2099-01-01T00:00:00Z\"\nlock_keys: [\"task/ours\"]\n" +
			"---\nbody\n"
		remoteLockedPage := "---\ntitle: Remote\n" + resolverRemoteLockFM + "---\ntheirs body\n"
		noLockMerged := "---\ntitle: Merged\n---\nbody\n"
		noLockRemote := "---\ntitle: Remote\n---\ntheirs body\n"

		setupStaged := func(remote string, present bool) string {
			dir := GinkgoT().TempDir()
			lockResolverGit(dir, "init", "-q", "-b", "main")
			lockResolverGit(dir, "config", "user.email", "test@example.com")
			lockResolverGit(dir, "config", "user.name", "Test")
			Expect(
				os.WriteFile(
					filepath.Join(dir, "task.md"),
					[]byte("---\ntitle: Base\n---\nbody\n"),
					0o600,
				),
			).To(Succeed())
			lockResolverGit(dir, "add", "task.md")
			lockResolverGit(dir, "commit", "-q", "-m", "seed")
			if present {
				blobPath := filepath.Join(dir, ".remote-blob")
				Expect(os.WriteFile(blobPath, []byte(remote), 0o600)).To(Succeed())
				sha := strings.TrimSpace(lockResolverGit(dir, "hash-object", "-w", blobPath))
				Expect(os.Remove(blobPath)).To(Succeed())
				lockResolverGitInput(
					dir,
					"100644 "+sha+" 3\ttask.md\n",
					"update-index", "--index-info",
				)
			}
			return dir
		}

		It("treats an absent stage 3 as no remote lock and removes lock fields", func() {
			dir := setupStaged("", false)
			out, err := git.ApplyRemoteLockFieldsForTest(ctx, dir, "task.md", oursLockMerged)
			Expect(err).NotTo(HaveOccurred())
			Expect(out).NotTo(ContainSubstring("lock_"))
			Expect(out).To(ContainSubstring("title: Merged"))
			Expect(out).To(ContainSubstring("body"))
		})

		It("keeps merged content unchanged when neither side carries a lock field", func() {
			dir := setupStaged(noLockRemote, true)
			out, err := git.ApplyRemoteLockFieldsForTest(ctx, dir, "task.md", noLockMerged)
			Expect(err).NotTo(HaveOccurred())
			Expect(out).To(Equal(noLockMerged))
		})

		It("restores remote lock fields verbatim from stage 3", func() {
			dir := setupStaged(remoteLockedPage, true)
			out, err := git.ApplyRemoteLockFieldsForTest(ctx, dir, "task.md", oursLockMerged)
			Expect(err).NotTo(HaveOccurred())
			Expect(out).To(ContainSubstring("lock_id: \"remote-lock\""))
			Expect(out).To(ContainSubstring("lock_keys: [\"task/remote\"]"))
			Expect(out).NotTo(ContainSubstring("ours-lock"))
		})

		It("fails closed when the remote page does not parse and shows a lock line", func() {
			remote := "---\ntitle: Remote\nlock_id: \"remote-lock\"\n: : :\n---\nbody\n"
			dir := setupStaged(remote, true)
			_, err := git.ApplyRemoteLockFieldsForTest(ctx, dir, "task.md", noLockMerged)
			Expect(stderrors.Is(err, git.ErrConflictResolutionFailed)).To(BeTrue(), "got %v", err)
			_, err = git.ApplyRemoteLockFieldsForTest(ctx, dir, "task.md", oursLockMerged)
			Expect(stderrors.Is(err, git.ErrConflictResolutionFailed)).To(BeTrue(), "got %v", err)
		})

		It(
			"fails closed when the remote page does not parse and merged carries lock fields",
			func() {
				remote := "---\ntitle: Remote\n: : :\n---\nbody\n"
				dir := setupStaged(remote, true)
				_, err := git.ApplyRemoteLockFieldsForTest(ctx, dir, "task.md", oursLockMerged)
				Expect(
					stderrors.Is(err, git.ErrConflictResolutionFailed),
				).To(BeTrue(), "got %v", err)
			},
		)

		It(
			"keeps merged when the remote page does not parse and neither side shows a lock",
			func() {
				remote := "---\ntitle: Remote\n: : :\n---\nbody\n"
				dir := setupStaged(remote, true)
				out, err := git.ApplyRemoteLockFieldsForTest(ctx, dir, "task.md", noLockMerged)
				Expect(err).NotTo(HaveOccurred())
				Expect(out).To(Equal(noLockMerged))
			},
		)

		It(
			"fails closed on a read error with merged lock fields and keeps a page without locks",
			func() {
				missing := filepath.Join(GinkgoT().TempDir(), "missing")
				_, err := git.ApplyRemoteLockFieldsForTest(ctx, missing, "task.md", oursLockMerged)
				Expect(
					stderrors.Is(err, git.ErrConflictResolutionFailed),
				).To(BeTrue(), "got %v", err)
				out, err := git.ApplyRemoteLockFieldsForTest(ctx, missing, "task.md", noLockMerged)
				Expect(err).NotTo(HaveOccurred())
				Expect(out).To(Equal(noLockMerged))
			},
		)

		It("fails closed when applying the remote lock fields fails", func() {
			dir := setupStaged(remoteLockedPage, true)
			_, err := git.ApplyRemoteLockFieldsForTest(
				ctx,
				dir,
				"task.md",
				"body without frontmatter\n",
			)
			Expect(stderrors.Is(err, git.ErrConflictResolutionFailed)).To(BeTrue(), "got %v", err)
		})

		It(
			"keeps today's output for a page without lock fields with lock enabled and disabled",
			func() {
				for _, enabled := range []bool{true, false} {
					workDir, rel, cleanup := setupYAMLConflictRepo(
						"title: Ours\na: 1\n", "ours body",
						"title: Theirs\nb: 2\n", "theirs body",
					)
					r := git.NewYAMLMergeResolver(
						workDir,
						&mocks.FakeMetrics{},
						git.WithRemoteLockFields(enabled),
					)
					Expect(r.Resolve(ctx, []string{rel})).To(Succeed())
					abs := filepath.Join(workDir, rel)
					Expect(parseFrontmatterOf(abs)).To(HaveKeyWithValue("title", "Theirs"))
					Expect(bodyOf(abs)).To(Equal("ours body\n\ntheirs body"))
					Expect(readResolverLockFields(abs).LockID).To(BeEmpty())
					cleanup()
				}
			},
		)

		It("fails closed in the vault-api resolver when the remote page does not parse", func() {
			theirsFM := "title: Theirs\nlock_id: \"remote-lock\"\n: : :\n"
			workDir, rel, cleanup := setupYAMLConflictRepo(
				resolverOursLockFM, "ours body",
				theirsFM, "theirs body",
			)
			defer cleanup()
			client := &mocks.FakeVaultAPIMergeClient{}
			client.MergeReturns(git.VaultAPIMergeResult{
				Result:  "merged",
				Content: "---\ntitle: Merged\n---\nbody\n",
			}, nil)
			fallback := &mocks.FakeConflictResolver{}
			r := git.NewVaultAPIMergeResolver(
				workDir,
				client,
				fallback,
				&mocks.FakeMetrics{},
				git.WithRemoteLockFields(true),
			)
			err := r.Resolve(ctx, []string{rel})
			Expect(stderrors.Is(err, git.ErrConflictResolutionFailed)).To(BeTrue(), "got %v", err)
			Expect(fallback.ResolveCallCount()).To(Equal(0))
		})

		It(
			"keeps vault-api output for a page without lock fields with lock enabled and disabled",
			func() {
				merged := "---\ntitle: Merged\n---\nbody\n"
				for _, enabled := range []bool{true, false} {
					workDir, rel, cleanup := setupYAMLConflictRepo(
						"title: Ours\na: 1\n", "ours body",
						"title: Theirs\nb: 2\n", "theirs body",
					)
					client := &mocks.FakeVaultAPIMergeClient{}
					client.MergeReturns(
						git.VaultAPIMergeResult{Result: "merged", Content: merged},
						nil,
					)
					fallback := &mocks.FakeConflictResolver{}
					r := git.NewVaultAPIMergeResolver(
						workDir,
						client,
						fallback,
						&mocks.FakeMetrics{},
						git.WithRemoteLockFields(enabled),
					)
					Expect(r.Resolve(ctx, []string{rel})).To(Succeed())
					raw, err := os.ReadFile(filepath.Join(workDir, rel))
					Expect(err).NotTo(HaveOccurred())
					Expect(string(raw)).To(Equal(merged))
					cleanup()
				}
			},
		)
	})
})
