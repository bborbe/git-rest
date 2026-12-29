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
	"time"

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
			Entry(
				"set an unknown lock_* field on an unlocked file",
				func(t ginkgoTestT) (string, string, git.Git) { return newLockFixture(t) },
				"---\ntitle: Task One\nstatus: in_progress\nphase: execution\nlock_extra: \"x\"\n---\n# Task\n\nbody\n",
				guardBaseContent,
			),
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

		It(
			"accepts a stale disk copy after release and removes the lock fields with the remote",
			func() {
				t := GinkgoT()
				_, clone, client := newLockFixture(t)
				_, err := client.TakeLock(ctx, guardTaskPath, lockTestRequest("lock-1"))
				Expect(err).NotTo(HaveOccurred())
				Expect(client.Pull(ctx)).To(Succeed())
				Expect(string(readGuardTask(t, clone))).To(ContainSubstring("lock_"))
				_, err = client.ReleaseLock(ctx, guardTaskPath, "lock-1")
				Expect(err).NotTo(HaveOccurred())
				Expect(string(readGuardTask(t, clone))).To(ContainSubstring("lock_"))
				incoming := strings.Replace(
					guardLockedTask, "body", "body after stale release", 1,
				)
				Expect(client.WriteFile(ctx, guardTaskPath, []byte(incoming))).To(Succeed())
				got := string(readGuardTask(t, clone))
				Expect(got).NotTo(ContainSubstring("lock_"))
				Expect(got).To(ContainSubstring("body after stale release"))
			},
		)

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

		It(
			"refuses removing lock fields when disk is unreadable and the remote head is unknown",
			func() {
				t := GinkgoT()
				_, clone, client := lockedGuardFixture(t)
				makeDiskUnreadable(t, clone)
				forgetRemoteHead(t, clone)
				err := client.WriteFile(ctx, guardTaskPath, []byte(guardBaseContent))
				Expect(errors.Is(err, git.ErrLockFieldsReadonly)).To(BeTrue(), "got %v", err)
			},
		)

		It(
			"refuses removing lock fields when disk is unreadable and the remote copy carries them",
			func() {
				t := GinkgoT()
				_, clone, client := lockedGuardFixture(t)
				makeDiskUnreadable(t, clone)
				err := client.WriteFile(ctx, guardTaskPath, []byte(guardBaseContent))
				Expect(errors.Is(err, git.ErrLockFieldsReadonly)).To(BeTrue(), "got %v", err)
			},
		)

		It(
			"refuses setting lock fields when disk is unreadable and the remote head is unknown",
			func() {
				t := GinkgoT()
				_, clone, client := newLockFixture(t)
				makeDiskUnreadable(t, clone)
				forgetRemoteHead(t, clone)
				err := client.WriteFile(ctx, guardTaskPath, []byte(guardLockedTask))
				Expect(errors.Is(err, git.ErrLockFieldsReadonly)).To(BeTrue(), "got %v", err)
			},
		)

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

		It(
			"accepts a non-lock write on a page without lock fields when the remote head is unknown",
			func() {
				t := GinkgoT()
				_, clone, client := newLockFixture(t)
				forgetRemoteHead(t, clone)
				incoming := strings.Replace(guardBaseContent, "body", "body changed", 1)
				Expect(client.WriteFile(ctx, guardTaskPath, []byte(incoming))).To(Succeed())
				Expect(string(readGuardTask(t, clone))).To(Equal(incoming))
			},
		)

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

	Describe("reader-based rule", func() {
		accepts := func(incoming, before string) bool {
			return git.LockGuardAcceptsForTest([]byte(incoming), []byte(before))
		}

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

		It("refuses alias-valued lock fields that the reader reads as anchor names", func() {
			t := GinkgoT()
			_, clone, client := lockedGuardFixture(t)
			aliased := "---\ntitle: Task One\nstatus: in_progress\nphase: execution\n" +
				"v: &v \"lock-1\"\nu: &u \"2099-01-01T00:00:00Z\"\nk: &k [\"task/test\"]\n" +
				"lock_cluster: \"nuke\"\nlock_job: \"job-1\"\n" +
				"lock_id: *v\nlock_valid_until: *u\nlock_keys: *k\n" +
				"---\n# Task\n\nbody\n"
			err := client.WriteFile(ctx, guardTaskPath, []byte(aliased))
			Expect(errors.Is(err, git.ErrLockFieldsReadonly)).To(BeTrue(), "got %v", err)
			Expect(string(readGuardTask(t, clone))).To(Equal(guardLockedTask))
		})

		It("handles a self-referencing anchor quickly and refuses it", func() {
			incoming := "---\nlock_cluster: \"nuke\"\nlock_x: &a [*a]\n---\nbody\n"
			start := time.Now()
			Expect(accepts(incoming, guardLockedTask)).To(BeFalse())
			Expect(time.Since(start)).To(BeNumerically("<", 5*time.Second))
		})

		It("handles an alias bomb quickly and refuses it", func() {
			bomb := strings.Repeat("a: &a [", 8) + "\"x\"" + strings.Repeat("]", 8) + "\n"
			incoming := "---\n" + bomb + "lock_id: *a\n---\nbody\n"
			start := time.Now()
			Expect(accepts(incoming, guardLockedTask)).To(BeFalse())
			Expect(time.Since(start)).To(BeNumerically("<", 5*time.Second))
		})

		It("refuses changing block lock_keys on a broken page", func() {
			broken := "---\ntitle: Task One\nlock_id: \"x\"\nlock_keys:\n  - \"task/a\"\n: : :\n---\n# Task\n\nbody\n"
			changed := "---\ntitle: Task One\nlock_id: \"x\"\nlock_keys:\n  - \"task/b\"\n: : :\n---\n# Task\n\nbody\n"
			Expect(accepts(changed, broken)).To(BeFalse())
		})

		It(
			"accepts a broken page rewrite when the raw lock block and reader result are equal",
			func() {
				broken := "---\ntitle: Task One\nlock_id: \"x\"\n: : :\n---\n# Task\n\nbody\n"
				rewritten := "---\ntitle: Task One\nlock_id: \"x\"\n: : :\n---\n# Task\n\nbody changed\n"
				Expect(accepts(rewritten, broken)).To(BeTrue())
			},
		)

		It(
			"accepts a repair of a broken page when the raw lock block and reader result stay equal",
			func() {
				broken := "---\ntitle: Task One\nlock_id: \"x\"\n: : :\n---\n# Task\n\nbody\n"
				repaired := "---\ntitle: Task One\nlock_id: \"x\"\n---\n# Task\n\nbody\n"
				Expect(accepts(repaired, broken)).To(BeTrue())
			},
		)

		It("refuses a duplicate lock key", func() {
			dup := "---\ntitle: Task One\nstatus: in_progress\nphase: execution\n" +
				guardLockFields + "lock_id: \"lock-1\"\n---\n# Task\n\nbody\n"
			Expect(accepts(dup, guardLockedTask)).To(BeFalse())
		})

		It("refuses a merge key on a lock field even with all five fields present", func() {
			merged := "---\ntitle: Task One\nstatus: in_progress\nphase: execution\n" +
				guardLockFields + "base: &b\n  lock_id: \"lock-1\"\n<<: *b\n" +
				"---\n# Task\n\nbody\n"
			Expect(accepts(merged, guardLockedTask)).To(BeFalse())
		})

		It("refuses an escaped key spelling injected before an unchanged plain lock field", func() {
			injected := "---\ntitle: Task One\nstatus: in_progress\nphase: execution\n" +
				"\"lock\\u005fid\": \"evil\"\n" + guardLockFields +
				"---\n# Task\n\nbody\n"
			Expect(accepts(injected, guardLockedTask)).To(BeFalse())
		})

		It(
			"refuses an explicit key spelling injected before an unchanged plain lock field",
			func() {
				injected := "---\ntitle: Task One\nstatus: in_progress\nphase: execution\n" +
					"? lock_id\n: \"evil\"\n" + guardLockFields +
					"---\n# Task\n\nbody\n"
				Expect(accepts(injected, guardLockedTask)).To(BeFalse())
			},
		)

		It("refuses an escaped or explicit lock key spelling on its own", func() {
			plain := "---\ntitle: Task One\nstatus: in_progress\nphase: execution\n" +
				"lock_id: \"lock-1\"\n---\n# Task\n\nbody\n"
			escaped := "---\ntitle: Task One\nstatus: in_progress\nphase: execution\n" +
				"\"lock\\u005fid\": \"lock-1\"\n---\n# Task\n\nbody\n"
			explicit := "---\ntitle: Task One\nstatus: in_progress\nphase: execution\n" +
				"? lock_id\n: \"lock-1\"\n---\n# Task\n\nbody\n"
			Expect(accepts(escaped, plain)).To(BeFalse())
			Expect(accepts(explicit, plain)).To(BeFalse())
			// An unchanged page is still accepted through the raw-block exception.
			Expect(accepts(escaped, escaped)).To(BeTrue())
			Expect(accepts(explicit, explicit)).To(BeTrue())
		})

		It(
			"refuses a decoded lock key change on a non-simple page with an identical raw block",
			func() {
				base := "---\ntitle: Task One\nv: &v \"lock-1\"\nlock_id: *v\n---\nbody\n"
				injected := "---\ntitle: Task One\nv: &v \"lock-1\"\nlock_id: *v\n" +
					"\"lock\\u005fid\": \"lock-1\"\n---\nbody\n"
				Expect(accepts(injected, base)).To(BeFalse())
				Expect(
					accepts(
						"---\ntitle: Task One\nv: &v \"lock-1\"\nlock_id: *v\n---\nbody changed\n",
						base,
					),
				).
					To(BeTrue())
			},
		)

		It("accepts an unchanged unknown lock scalar and refuses a changed one", func() {
			disk := "---\ntitle: Task One\n" + guardLockFields + "lock_extra: \"x\"\n---\n# Task\n\nbody\n"
			same := "---\ntitle: Task One\n" + guardLockFields + "lock_extra: \"x\"\n---\n# Task\n\nbody changed\n"
			changed := "---\ntitle: Task One\n" + guardLockFields + "lock_extra: \"y\"\n---\n# Task\n\nbody\n"
			Expect(accepts(same, disk)).To(BeTrue())
			Expect(accepts(changed, disk)).To(BeFalse())
		})

		It("refuses a non-scalar unknown lock field", func() {
			incoming := "---\ntitle: Task One\n" + guardLockFields + "lock_extra: [a]\n---\n# Task\n\nbody\n"
			Expect(accepts(incoming, guardLockedTask)).To(BeFalse())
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
