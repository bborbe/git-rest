// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main_test

import (
	"net/http"
	"os"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

const (
	guardHTTPTaskPath  = "25 Tasks/task.md"
	guardHTTPLockBody  = "lock_cluster: \"nuke\"\nlock_job: \"job-1\"\nlock_id: \"lock-1\"\nlock_valid_until: \"2099-01-01T00:00:00Z\"\nlock_keys: [\"task/test\"]\n"
	guardHTTPBase      = "---\ntitle: Task One\nstatus: in_progress\nphase: execution\n---\n# Task\n\nbody\n"
	guardHTTPLocked    = "---\ntitle: Task One\nstatus: in_progress\nphase: execution\n" + guardHTTPLockBody + "---\n# Task\n\nbody\n"
	guardHTTPChangedID = "---\ntitle: Task One\nstatus: in_progress\nphase: execution\nlock_cluster: \"nuke\"\nlock_job: \"job-1\"\nlock_id: \"lock-2\"\nlock_valid_until: \"2099-01-01T00:00:00Z\"\nlock_keys: [\"task/test\"]\n---\n# Task\n\nbody\n"
	guardHTTPUpdated   = "---\ntitle: Task One\nstatus: in_progress\nphase: execution\n" + guardHTTPLockBody + "---\n# Task\n\nbody updated\n"
)

func seedGuardHTTPLockedTask(f *lockHTTPFixture) {
	Expect(
		os.WriteFile(filepath.Join(f.clone, guardHTTPTaskPath), []byte(guardHTTPLocked), 0o600),
	).To(Succeed())
	runGit(f.clone, "add", "--", guardHTTPTaskPath)
	runGit(f.clone, "commit", "-m", "seed locked task")
	runGit(f.clone, "push", "origin", "main")
	runGit(f.clone, "fetch", "origin")
}

func readGuardHTTPTask(f *lockHTTPFixture) string {
	data, err := os.ReadFile(filepath.Join(f.clone, guardHTTPTaskPath))
	Expect(err).NotTo(HaveOccurred())
	return string(data)
}

var _ = Describe("Lock field guard HTTP", func() {
	It("returns 422 and leaves the file unchanged when a write sets a lock field", func() {
		f := newLockHTTPFixture(true)
		currentLockRouter = f.router
		before := readGuardHTTPTask(f)

		rec := serveLockHTTP(
			http.MethodPost,
			"/api/v1/files/25%20Tasks/task.md",
			guardHTTPLocked,
		)
		Expect(rec.Code).To(Equal(http.StatusUnprocessableEntity))
		Expect(lockHTTPErrorCode(rec)).To(Equal("LOCK_FIELDS_READONLY"))
		Expect(readGuardHTTPTask(f)).To(Equal(before))
	})

	It("returns 422 and leaves the file unchanged when a write changes a lock field", func() {
		f := newLockHTTPFixture(true)
		currentLockRouter = f.router
		seedGuardHTTPLockedTask(f)

		rec := serveLockHTTP(
			http.MethodPost,
			"/api/v1/files/25%20Tasks/task.md",
			guardHTTPChangedID,
		)
		Expect(rec.Code).To(Equal(http.StatusUnprocessableEntity))
		Expect(lockHTTPErrorCode(rec)).To(Equal("LOCK_FIELDS_READONLY"))
		Expect(readGuardHTTPTask(f)).To(Equal(guardHTTPLocked))
	})

	It("returns 422 and leaves the file unchanged when a write removes a lock field", func() {
		f := newLockHTTPFixture(true)
		currentLockRouter = f.router
		seedGuardHTTPLockedTask(f)

		rec := serveLockHTTP(
			http.MethodPost,
			"/api/v1/files/25%20Tasks/task.md",
			guardHTTPBase,
		)
		Expect(rec.Code).To(Equal(http.StatusUnprocessableEntity))
		Expect(lockHTTPErrorCode(rec)).To(Equal("LOCK_FIELDS_READONLY"))
		Expect(readGuardHTTPTask(f)).To(Equal(guardHTTPLocked))
	})

	It(
		"returns 422 for take and release on an escaped lock key spelling and writes nothing",
		func() {
			f := newLockHTTPFixture(true)
			currentLockRouter = f.router
			escaped := "---\ntitle: Task One\nstatus: in_progress\nphase: execution\n" +
				"\"lock_cluster\": \"nuke\"\n\"lock_job\": \"job-1\"\n" +
				"\"lock\\u005fid\": \"lock-1\"\n" +
				"\"lock_valid_until\": \"2099-01-01T00:00:00Z\"\n" +
				"\"lock_keys\": [\"task/test\"]\n---\n# Task\n\nbody\n"
			Expect(
				os.WriteFile(filepath.Join(f.clone, guardHTTPTaskPath), []byte(escaped), 0o600),
			).To(Succeed())
			runGit(f.clone, "add", "--", guardHTTPTaskPath)
			runGit(f.clone, "commit", "-m", "seed escaped lock keys")
			runGit(f.clone, "push", "origin", "main")
			runGit(f.clone, "fetch", "origin")
			before := remoteHeadOf(f.bare)

			rec := serveLockHTTP(
				http.MethodPost,
				"/api/v1/locks/25%20Tasks/task.md",
				lockHTTPBody("lock-2"),
			)
			Expect(rec.Code).To(Equal(http.StatusUnprocessableEntity))
			Expect(lockHTTPErrorCode(rec)).To(Equal("LOCK_FIELDS_READONLY"))

			rec = serveLockHTTP(
				http.MethodDelete,
				"/api/v1/locks/25%20Tasks/task.md?lock_id=lock-1",
				"",
			)
			Expect(rec.Code).To(Equal(http.StatusUnprocessableEntity))
			Expect(lockHTTPErrorCode(rec)).To(Equal("LOCK_FIELDS_READONLY"))

			Expect(remoteHeadOf(f.bare)).To(Equal(before))
			Expect(readGuardHTTPTask(f)).To(Equal(escaped))
		},
	)

	It("accepts a write whose lock fields equal the disk copy", func() {
		f := newLockHTTPFixture(true)
		currentLockRouter = f.router
		seedGuardHTTPLockedTask(f)

		rec := serveLockHTTP(
			http.MethodPost,
			"/api/v1/files/25%20Tasks/task.md",
			guardHTTPUpdated,
		)
		Expect(rec.Code).To(Equal(http.StatusOK))
		Expect(rec.Body.String()).To(ContainSubstring(`"ok"`))
		written := readGuardHTTPTask(f)
		Expect(written).To(ContainSubstring(`lock_id: "lock-1"`))
		Expect(written).To(ContainSubstring("body updated"))
	})
})
