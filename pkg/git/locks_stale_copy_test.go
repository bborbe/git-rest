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

	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/git-rest/pkg/git"
)

const startNoteFields = "current_job: \"job-1\"\n" +
	"job_started_at: \"2026-12-30T18:14:14Z\"\n"

// staleStartNote builds the start-note write a caller that read the working
// tree before a pull merge builds: the pre-pull copy plus the start-note
// fields, with no lock fields.
func staleStartNote(prePull []byte) []byte {
	return []byte(strings.Replace(
		string(prePull),
		"title: Task One",
		"title: Task One\n"+startNoteFields,
		1,
	))
}

// commitLocalOtherChange commits a change to another task file in clone so the
// next pull diverges and produces a merge commit.
func commitLocalOtherChange(t ginkgoTestT, clone string) {
	t.Helper()
	otherPath := filepath.Join(clone, "25 Tasks", "other.md")
	content := "---\ntitle: Other\n---\nlocal change\n"
	if err := os.WriteFile(otherPath, []byte(content), 0600); err != nil {
		t.Fatalf("write other task: %v", err)
	}
	mustGit(t, clone, "add", "-A")
	mustGit(t, clone, "commit", "-m", "local change")
}

// pushRemoteTaskChange clones bare, edits the guard task file and pushes the
// commit, simulating another cluster's ordinary write on the remote.
func pushRemoteTaskChange(t ginkgoTestT, bare, replacement string) {
	t.Helper()
	second := filepath.Join(t.TempDir(), "second")
	mustGit(t, t.TempDir(), "clone", bare, second)
	configureClaimIdentity(t, second)
	path := filepath.Join(second, guardTaskPath)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read task in second clone: %v", err)
	}
	updated := strings.Replace(string(data), "title: Task One", replacement, 1)
	if err := os.WriteFile(path, []byte(updated), 0600); err != nil {
		t.Fatalf("write task in second clone: %v", err)
	}
	mustGit(t, second, "add", "-A")
	mustGit(t, second, "commit", "-m", "remote change")
	mustGit(t, second, "push", "origin", "main")
}

// otherLockFields is the five lock fields with a different lock_id.
var otherLockFields = strings.Replace(guardLockFields, "lock-1", "lock-2", 1)

var _ = Describe("Lock guard pre-merge working-copy copy", func() {
	var ctx context.Context
	BeforeEach(func() {
		ctx = context.Background()
	})

	It("accepts a start note read before a merge pull that carried the lock commit", func() {
		t := GinkgoT()
		_, clone, client := newLockFixture(t)
		prePull := readGuardTask(t, clone)
		_, err := client.TakeLock(ctx, guardTaskPath, lockTestRequest("lock-1"))
		Expect(err).NotTo(HaveOccurred())
		commitLocalOtherChange(t, clone)
		Expect(client.Pull(ctx)).To(Succeed())
		Expect(string(readGuardTask(t, clone))).To(ContainSubstring("lock_id: \"lock-1\""))

		Expect(client.WriteFile(ctx, guardTaskPath, staleStartNote(prePull))).To(Succeed())
		got := string(readGuardTask(t, clone))
		Expect(got).To(ContainSubstring("current_job: \"job-1\""))
		Expect(got).To(ContainSubstring("job_started_at: \"2026-12-30T18:14:14Z\""))
		Expect(got).To(ContainSubstring("lock_cluster: \"nuke\""))
		Expect(got).To(ContainSubstring("lock_id: \"lock-1\""))
		Expect(got).To(ContainSubstring("lock_keys: [\"task/test\"]"))
		remote := mustGit(t, clone, "show", "origin/main:"+guardTaskPath)
		Expect(remote).To(ContainSubstring("current_job: \"job-1\""))
		Expect(remote).To(ContainSubstring("lock_id: \"lock-1\""))
	})

	It("accepts a start note read before a fast-forward pull that carried the lock commit", func() {
		t := GinkgoT()
		_, clone, client := newLockFixture(t)
		prePull := readGuardTask(t, clone)
		_, err := client.TakeLock(ctx, guardTaskPath, lockTestRequest("lock-1"))
		Expect(err).NotTo(HaveOccurred())
		Expect(client.Pull(ctx)).To(Succeed())
		Expect(string(readGuardTask(t, clone))).To(ContainSubstring("lock_id: \"lock-1\""))

		Expect(client.WriteFile(ctx, guardTaskPath, staleStartNote(prePull))).To(Succeed())
		got := string(readGuardTask(t, clone))
		Expect(got).To(ContainSubstring("current_job: \"job-1\""))
		Expect(got).To(ContainSubstring("lock_id: \"lock-1\""))
		Expect(got).To(ContainSubstring("lock_valid_until: \"2099-01-01T00:00:00Z\""))
	})

	It("refuses a stale write when the pull also changed another field", func() {
		t := GinkgoT()
		bare, clone, client := newLockFixture(t)
		prePull := readGuardTask(t, clone)
		_, err := client.TakeLock(ctx, guardTaskPath, lockTestRequest("lock-1"))
		Expect(err).NotTo(HaveOccurred())
		pushRemoteTaskChange(t, bare, "title: Task One\nextra_field: \"remote\"")
		Expect(client.Pull(ctx)).To(Succeed())
		Expect(string(readGuardTask(t, clone))).To(ContainSubstring("extra_field: \"remote\""))

		err = client.WriteFile(ctx, guardTaskPath, staleStartNote(prePull))
		Expect(errors.Is(err, git.ErrLockFieldsReadonly)).To(BeTrue(), "got %v", err)
		Expect(string(readGuardTask(t, clone))).NotTo(ContainSubstring("current_job"))
	})

	It("refuses a stale write when another write changed the path after the pull", func() {
		t := GinkgoT()
		_, clone, client := newLockFixture(t)
		prePull := readGuardTask(t, clone)
		_, err := client.TakeLock(ctx, guardTaskPath, lockTestRequest("lock-1"))
		Expect(err).NotTo(HaveOccurred())
		Expect(client.Pull(ctx)).To(Succeed())
		afterPull := strings.Replace(
			string(readGuardTask(t, clone)),
			"title: Task One",
			"title: Task One\nlater_field: \"later\"",
			1,
		)
		Expect(client.WriteFile(ctx, guardTaskPath, []byte(afterPull))).To(Succeed())

		err = client.WriteFile(ctx, guardTaskPath, staleStartNote(prePull))
		Expect(errors.Is(err, git.ErrLockFieldsReadonly)).To(BeTrue(), "got %v", err)
	})

	It("refuses a stale write that really changes a lock field", func() {
		t := GinkgoT()
		_, clone, client := newLockFixture(t)
		prePull := readGuardTask(t, clone)
		_, err := client.TakeLock(ctx, guardTaskPath, lockTestRequest("lock-1"))
		Expect(err).NotTo(HaveOccurred())
		Expect(client.Pull(ctx)).To(Succeed())

		incoming := strings.Replace(
			string(prePull),
			"title: Task One",
			"title: Task One\n"+otherLockFields,
			1,
		)
		err = client.WriteFile(ctx, guardTaskPath, []byte(incoming))
		Expect(errors.Is(err, git.ErrLockFieldsReadonly)).To(BeTrue(), "got %v", err)
		Expect(string(readGuardTask(t, clone))).To(ContainSubstring("lock_id: \"lock-1\""))
	})

	It("accepts a stale pre-release write after the pull removed the lock fields", func() {
		t := GinkgoT()
		_, clone, client := newLockFixture(t)
		_, err := client.TakeLock(ctx, guardTaskPath, lockTestRequest("lock-1"))
		Expect(err).NotTo(HaveOccurred())
		Expect(client.Pull(ctx)).To(Succeed())
		preRelease := readGuardTask(t, clone)
		Expect(string(preRelease)).To(ContainSubstring("lock_id: \"lock-1\""))
		_, err = client.ReleaseLock(ctx, guardTaskPath, "lock-1")
		Expect(err).NotTo(HaveOccurred())
		Expect(client.Pull(ctx)).To(Succeed())
		Expect(string(readGuardTask(t, clone))).NotTo(ContainSubstring("lock_"))

		incoming := []byte(strings.Replace(
			string(preRelease), "body", "body after stale release", 1,
		))
		Expect(client.WriteFile(ctx, guardTaskPath, incoming)).To(Succeed())
		got := string(readGuardTask(t, clone))
		Expect(got).NotTo(ContainSubstring("lock_"))
		Expect(got).To(ContainSubstring("body after stale release"))
	})

	It("refuses a stale write after the pre-merge copy expired", func() {
		t := GinkgoT()
		clock := libtime.NewCurrentDateTime()
		clock.SetNow(libtime.DateTime(time.Date(2026, 12, 30, 18, 0, 0, 0, time.UTC)))
		_, clone, client := newLockFixtureCore(t, nil, clock)
		prePull := readGuardTask(t, clone)
		_, err := client.TakeLock(ctx, guardTaskPath, lockTestRequest("lock-1"))
		Expect(err).NotTo(HaveOccurred())
		Expect(client.Pull(ctx)).To(Succeed())
		clock.SetNow(libtime.DateTime(time.Date(2026, 12, 30, 18, 2, 0, 0, time.UTC)))

		err = client.WriteFile(ctx, guardTaskPath, staleStartNote(prePull))
		Expect(errors.Is(err, git.ErrLockFieldsReadonly)).To(BeTrue(), "got %v", err)
		Expect(string(readGuardTask(t, clone))).NotTo(ContainSubstring("current_job"))
	})
})
