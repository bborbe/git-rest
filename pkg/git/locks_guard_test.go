// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package git_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/git-rest/pkg/git"
)

const (
	guardTaskPath     = "25 Tasks/task.md"
	guardBaseContent  = "---\ntitle: Task One\nstatus: in_progress\nphase: execution\n---\n# Task\n\nbody\n"
	guardLockFields   = "lock_cluster: \"nuke\"\nlock_job: \"job-1\"\nlock_id: \"lock-1\"\nlock_valid_until: \"2099-01-01T00:00:00Z\"\nlock_keys: [\"task/test\"]\n"
	guardLockedTask   = "---\ntitle: Task One\nstatus: in_progress\nphase: execution\n" + guardLockFields + "---\n# Task\n\nbody\n"
	guardLockedTitle  = "---\ntitle: Task One\nstatus: in_progress\nphase: execution\n" + guardLockFields + "---\n# Task\n\nbody changed\n"
	guardRemoteLocked = "---\ntitle: Task One\nstatus: in_progress\nphase: execution\n" + guardLockFields + "---\n# Task\n\nbody after write\n"
)

// guardOtherLockID is guardLockedTask with a different lock_id, derived from
// the shared lock-field constant so a schema change cannot leave it stale.
var guardOtherLockID = "---\ntitle: Task One\nstatus: in_progress\nphase: execution\n" +
	strings.Replace(guardLockFields, "lock-1", "lock-2", 1) + "---\n# Task\n\nbody\n"

func readGuardTask(t ginkgoTestT, clone string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(clone, guardTaskPath))
	if err != nil {
		t.Fatalf("read task: %v", err)
	}
	return data
}

func lockedGuardFixture(t ginkgoTestT) (string, string, git.Git) {
	t.Helper()
	return newLockFixtureWithFiles(t, map[string]string{
		guardTaskPath: guardLockedTask,
	})
}

// forgetRemoteHead deletes the clone's origin/<branch> ref so lastKnownRemoteHead
// fails — the state of a fresh instance before its first fetch.
func forgetRemoteHead(t ginkgoTestT, clone string) {
	t.Helper()
	mustGit(t, clone, "update-ref", "-d", "refs/remotes/origin/main")
}

// makeDiskUnreadable chmods the task file write-only (0200) so os.ReadFile
// fails while os.WriteFile still succeeds — the disk copy is unknown, not empty.
// The spec is skipped when the process can still read the file (root), so the
// unreadable-disk specs never run against the readable branch.
func makeDiskUnreadable(t ginkgoTestT, clone string) {
	t.Helper()
	fullPath := filepath.Join(clone, guardTaskPath)
	if err := os.Chmod(fullPath, 0o200); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	if _, err := os.ReadFile(fullPath); err == nil {
		if os.Geteuid() == 0 {
			Skip("running as root: a write-only file is still readable")
		}
		t.Fatalf("write-only file is still readable: %s", fullPath)
	}
}

var _ = Describe("Lock guard", func() {
	var ctx context.Context
	BeforeEach(func() {
		ctx = context.Background()
	})

	Describe("refuses lock-field changes", func() {
		DescribeTable("refuses and leaves disk and remote unchanged",
			func(fixture func(ginkgoTestT) (string, string, git.Git), incoming, wantDisk string) {
				t := GinkgoT()
				bare, clone, client := fixture(t)
				headBefore := remoteHead(t, bare)
				err := client.WriteFile(ctx, guardTaskPath, []byte(incoming))
				Expect(errors.Is(err, git.ErrLockFieldsReadonly)).To(BeTrue(), "got %v", err)
				Expect(string(readGuardTask(t, clone))).To(Equal(wantDisk))
				Expect(remoteHead(t, bare)).To(Equal(headBefore))
			},
			Entry("set lock fields on an unlocked file",
				func(t ginkgoTestT) (string, string, git.Git) { return newLockFixture(t) },
				guardLockedTask, guardBaseContent),
			Entry("change lock_id on a locked file",
				lockedGuardFixture, guardOtherLockID, guardLockedTask),
			Entry("remove lock fields from a locked file",
				lockedGuardFixture, guardBaseContent, guardLockedTask),
			Entry("set an unknown lock_* field on an unlocked file",
				func(t ginkgoTestT) (string, string, git.Git) { return newLockFixture(t) },
				"---\ntitle: Task One\nstatus: in_progress\nphase: execution\nlock_extra: \"x\"\n---\n# Task\n\nbody\n",
				guardBaseContent),
		)

		It("refuses a lock change relative to the remote after take", func() {
			t := GinkgoT()
			_, clone, client := newLockFixture(t)
			_, err := client.TakeLock(ctx, guardTaskPath, lockTestRequest("lock-1"))
			Expect(err).NotTo(HaveOccurred())
			diskBefore := readGuardTask(t, clone)
			Expect(string(diskBefore)).NotTo(ContainSubstring("lock_"))
			err = client.WriteFile(ctx, guardTaskPath, []byte(guardOtherLockID))
			Expect(errors.Is(err, git.ErrLockFieldsReadonly)).To(BeTrue(), "got %v", err)
			Expect(string(readGuardTask(t, clone))).To(Equal(string(diskBefore)))
		})
	})

	Describe("accepts writes that keep lock fields", func() {
		It("accepts lock fields equal to disk", func() {
			t := GinkgoT()
			_, clone, client := lockedGuardFixture(t)
			Expect(client.WriteFile(ctx, guardTaskPath, []byte(guardLockedTitle))).To(Succeed())
			got := string(readGuardTask(t, clone))
			Expect(got).To(ContainSubstring("lock_id: \"lock-1\""))
			Expect(got).To(ContainSubstring("body changed"))
		})

		It("accepts a non-lock field change keeping disk lock fields", func() {
			t := GinkgoT()
			_, clone, client := lockedGuardFixture(t)
			incoming := strings.Replace(guardLockedTask, "title: Task One", "title: Changed", 1)
			Expect(client.WriteFile(ctx, guardTaskPath, []byte(incoming))).To(Succeed())
			got := string(readGuardTask(t, clone))
			Expect(got).To(ContainSubstring("title: Changed"))
			Expect(got).To(ContainSubstring("lock_id: \"lock-1\""))
		})

		It("accepts remote-head lock fields after take", func() {
			t := GinkgoT()
			_, clone, client := newLockFixture(t)
			_, err := client.TakeLock(ctx, guardTaskPath, lockTestRequest("lock-1"))
			Expect(err).NotTo(HaveOccurred())
			Expect(string(readGuardTask(t, clone))).NotTo(ContainSubstring("lock_"))
			Expect(client.WriteFile(ctx, guardTaskPath, []byte(guardRemoteLocked))).To(Succeed())
			got := string(readGuardTask(t, clone))
			Expect(got).To(ContainSubstring("lock_id: \"lock-1\""))
			Expect(got).To(ContainSubstring("body after write"))
		})

		It("accepts remote-head cleared lock fields after release", func() {
			t := GinkgoT()
			_, clone, client := newLockFixture(t)
			_, err := client.TakeLock(ctx, guardTaskPath, lockTestRequest("lock-1"))
			Expect(err).NotTo(HaveOccurred())
			Expect(client.Pull(ctx)).To(Succeed())
			Expect(string(readGuardTask(t, clone))).To(ContainSubstring("lock_"))
			_, err = client.ReleaseLock(ctx, guardTaskPath, "lock-1")
			Expect(err).NotTo(HaveOccurred())
			Expect(string(readGuardTask(t, clone))).To(ContainSubstring("lock_"))
			incoming := "---\ntitle: Task One\nstatus: in_progress\nphase: execution\n---\n# Task\n\nbody after release\n"
			Expect(client.WriteFile(ctx, guardTaskPath, []byte(incoming))).To(Succeed())
			got := string(readGuardTask(t, clone))
			Expect(got).NotTo(ContainSubstring("lock_"))
			Expect(got).To(ContainSubstring("body after release"))
		})

		It("allows lock field changes when the guard is disabled", func() {
			t := GinkgoT()
			_, clone, client := newLockFixtureWithFiles(t, nil, git.WithLockEnabled(false))
			Expect(client.WriteFile(ctx, guardTaskPath, []byte(guardLockedTask))).To(Succeed())
			Expect(string(readGuardTask(t, clone))).To(ContainSubstring("lock_id: \"lock-1\""))
		})
	})

	Describe("fails closed when a source is unknown", func() {
		It("refuses removing lock fields when the remote head is unknown", func() {
			t := GinkgoT()
			_, clone, client := lockedGuardFixture(t)
			forgetRemoteHead(t, clone)
			err := client.WriteFile(ctx, guardTaskPath, []byte(guardBaseContent))
			Expect(errors.Is(err, git.ErrLockFieldsReadonly)).To(BeTrue(), "got %v", err)
			Expect(string(readGuardTask(t, clone))).To(Equal(guardLockedTask))
		})

		It("refuses removing lock fields when the remote file is absent at the known head", func() {
			t := GinkgoT()
			_, clone, client := newLockFixture(t)
			// The page exists only on disk; the known remote head predates it.
			Expect(os.WriteFile(
				filepath.Join(clone, "25 Tasks", "stale.md"),
				[]byte(guardLockedTask),
				0o600,
			)).To(Succeed())
			err := client.WriteFile(ctx, "25 Tasks/stale.md", []byte(guardBaseContent))
			Expect(errors.Is(err, git.ErrLockFieldsReadonly)).To(BeTrue(), "got %v", err)
			got, readErr := os.ReadFile(filepath.Join(clone, "25 Tasks", "stale.md"))
			Expect(readErr).NotTo(HaveOccurred())
			Expect(string(got)).To(Equal(guardLockedTask))
		})

		It("refuses removing lock fields when disk is unreadable and the remote head is unknown", func() {
			t := GinkgoT()
			_, clone, client := lockedGuardFixture(t)
			makeDiskUnreadable(t, clone)
			forgetRemoteHead(t, clone)
			err := client.WriteFile(ctx, guardTaskPath, []byte(guardBaseContent))
			Expect(errors.Is(err, git.ErrLockFieldsReadonly)).To(BeTrue(), "got %v", err)
		})

		It("refuses removing lock fields when disk is unreadable and the remote copy carries them", func() {
			t := GinkgoT()
			_, clone, client := lockedGuardFixture(t)
			makeDiskUnreadable(t, clone)
			err := client.WriteFile(ctx, guardTaskPath, []byte(guardBaseContent))
			Expect(errors.Is(err, git.ErrLockFieldsReadonly)).To(BeTrue(), "got %v", err)
		})

		It("refuses setting lock fields when disk is unreadable and the remote head is unknown", func() {
			t := GinkgoT()
			_, clone, client := newLockFixture(t)
			makeDiskUnreadable(t, clone)
			forgetRemoteHead(t, clone)
			err := client.WriteFile(ctx, guardTaskPath, []byte(guardLockedTask))
			Expect(errors.Is(err, git.ErrLockFieldsReadonly)).To(BeTrue(), "got %v", err)
		})

		It("accepts a write with remote-head lock fields when disk is unreadable", func() {
			t := GinkgoT()
			_, clone, client := lockedGuardFixture(t)
			makeDiskUnreadable(t, clone)
			Expect(
				git.CheckLockFieldsUnchangedForTest(
					ctx,
					client,
					guardTaskPath,
					[]byte(guardLockedTitle),
					true,
				),
			).To(Succeed())
		})

		It("accepts a non-lock write on a page without lock fields when the remote head is unknown", func() {
			t := GinkgoT()
			_, clone, client := newLockFixture(t)
			forgetRemoteHead(t, clone)
			incoming := strings.Replace(guardBaseContent, "body", "body changed", 1)
			Expect(client.WriteFile(ctx, guardTaskPath, []byte(incoming))).To(Succeed())
			Expect(string(readGuardTask(t, clone))).To(Equal(incoming))
		})

		It("accepts creating a page without lock fields before any fetch", func() {
			t := GinkgoT()
			_, clone, client := newLockFixture(t)
			forgetRemoteHead(t, clone)
			Expect(client.WriteFile(ctx, "25 Tasks/new.md", []byte(guardBaseContent))).To(Succeed())
			got, err := os.ReadFile(filepath.Join(clone, "25 Tasks", "new.md"))
			Expect(err).NotTo(HaveOccurred())
			Expect(string(got)).To(Equal(guardBaseContent))
		})
	})

	Describe("signature encoding", func() {
		sig := func(content string) string {
			return git.LockFieldSignatureForTest([]byte(content))
		}
		fm := func(body string) string { return "---\n" + body + "---\n# Task\n" }

		DescribeTable("pairs that must not share a signature",
			func(a, b string) {
				Expect(sig(fm(a))).NotTo(Equal(sig(fm(b))))
			},
			Entry("embedded newline forging fields vs real fields",
				"lock_cluster: \"nuke\\nlock_id=s:lock-1\\nlock_job=s:job-1\\nlock_keys=q:[s:task/test]\\nlock_valid_until=s:2099-01-01T00:00:00Z\"\n",
				guardLockFields),
			Entry("sequence vs comma-joined scalar",
				"lock_keys: [\"a\", \"b\"]\n",
				"lock_keys: \"a,b\"\n"),
			Entry("different mapping values",
				"lock_x: {a: 1}\n",
				"lock_x: {a: 2}\n"),
			Entry("alias to different value vs literal",
				"v: &v \"lock-2\"\nlock_id: *v\n",
				"v: &v \"lock-2\"\nlock_id: \"lock-1\"\n"),
			Entry("merge key different content",
				"base: &b\n  lock_id: \"lock-1\"\n<<: *b\n",
				"base: &b\n  lock_id: \"lock-2\"\n<<: *b\n"),
			Entry("duplicate keys vs single key",
				"lock_id: \"a\"\nlock_id: \"b\"\n",
				"lock_id: \"b\"\n"),
			Entry("raw unparseable lock line vs parsed lock field",
				"title: Task One\nlock_id: \"lock-1\"\n: : :\n",
				"lock_id: \"lock-1\"\n"),
			Entry("mapping with embedded delimiter in value",
				"lock_x: {a: \"b,c=d\"}\n",
				"lock_x: {a: \"b\", c: \"d\"}\n"),
		)

		It("treats equivalent quoting as equal", func() {
			Expect(sig(fm("lock_id: \"x\"\n"))).To(Equal(sig(fm("lock_id: x\n"))))
		})

		DescribeTable("re-quoted scalars stay equal (another YAML writer may quote differently)",
			func(a, b string) {
				Expect(sig(fm(a))).To(Equal(sig(fm(b))))
			},
			Entry("quoted vs unquoted RFC3339 timestamp",
				"lock_valid_until: \"2099-01-01T00:00:00Z\"\n",
				"lock_valid_until: 2099-01-01T00:00:00Z\n"),
			Entry("quoted vs unquoted number-like id",
				"lock_id: \"123\"\n",
				"lock_id: 123\n"),
			Entry("quoted vs unquoted boolean-like id",
				"lock_id: \"true\"\n",
				"lock_id: true\n"),
			Entry("quoted vs unquoted null-like id",
				"lock_id: \"null\"\n",
				"lock_id: null\n"),
			Entry("empty string quoted vs plain",
				"lock_job: \"\"\n",
				"lock_job:\n"),
			Entry("single vs double quotes",
				"lock_id: 'lock-1'\n",
				"lock_id: \"lock-1\"\n"),
		)

		It("resolves an alias to the same value as the literal", func() {
			Expect(sig(fm("v: &v \"lock-1\"\nlock_id: *v\n"))).To(Equal(sig(fm("lock_id: \"lock-1\"\n"))))
		})

		It("refuses a crafted value that would forge another field's encoding", func() {
			t := GinkgoT()
			_, clone, client := lockedGuardFixture(t)
			forged := "---\ntitle: Task One\nstatus: in_progress\nphase: execution\n" +
				"lock_cluster: \"nuke\\nlock_id=s:lock-1\\nlock_job=s:job-1\\nlock_keys=q:[s:task/test]\\nlock_valid_until=s:2099-01-01T00:00:00Z\"\n" +
				"---\n# Task\n\nbody\n"
			err := client.WriteFile(ctx, guardTaskPath, []byte(forged))
			Expect(errors.Is(err, git.ErrLockFieldsReadonly)).To(BeTrue(), "got %v", err)
			Expect(string(readGuardTask(t, clone))).To(Equal(guardLockedTask))
		})
	})

	Describe("unparseable frontmatter", func() {
		brokenWithLock := "---\ntitle: Task One\nlock_id: \"x\"\n: : :\n---\n# Task\n\nbody\n"
		brokenNoLock := "---\ntitle: Task One\n: : :\n---\n# Task\n\nbody\n"

		It("refuses removing a raw lock line from a page with unparseable frontmatter", func() {
			t := GinkgoT()
			_, clone, client := newLockFixtureWithFiles(t, map[string]string{
				guardTaskPath: brokenWithLock,
			})
			err := client.WriteFile(ctx, guardTaskPath, []byte(guardBaseContent))
			Expect(errors.Is(err, git.ErrLockFieldsReadonly)).To(BeTrue(), "got %v", err)
			Expect(string(readGuardTask(t, clone))).To(Equal(brokenWithLock))
		})

		It("refuses planting a lock line into unparseable frontmatter that has none", func() {
			t := GinkgoT()
			_, clone, client := newLockFixtureWithFiles(t, map[string]string{
				guardTaskPath: brokenNoLock,
			})
			err := client.WriteFile(ctx, guardTaskPath, []byte(brokenWithLock))
			Expect(errors.Is(err, git.ErrLockFieldsReadonly)).To(BeTrue(), "got %v", err)
			Expect(string(readGuardTask(t, clone))).To(Equal(brokenNoLock))
		})

		It("refuses replacing raw lock lines with parsed lock fields", func() {
			t := GinkgoT()
			_, clone, client := newLockFixtureWithFiles(t, map[string]string{
				guardTaskPath: brokenWithLock,
			})
			err := client.WriteFile(ctx, guardTaskPath, []byte(guardLockedTask))
			Expect(errors.Is(err, git.ErrLockFieldsReadonly)).To(BeTrue(), "got %v", err)
			Expect(string(readGuardTask(t, clone))).To(Equal(brokenWithLock))
		})

		It("accepts a write to a broken page that carries no lock lines", func() {
			t := GinkgoT()
			_, clone, client := newLockFixtureWithFiles(t, map[string]string{
				guardTaskPath: brokenNoLock,
			})
			Expect(client.WriteFile(ctx, guardTaskPath, []byte(guardBaseContent))).To(Succeed())
			Expect(string(readGuardTask(t, clone))).To(Equal(guardBaseContent))
		})
	})
})
