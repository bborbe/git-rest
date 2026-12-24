// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package git

import (
	"errors"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("Locks", func() {
	Describe("withLockFields", func() {
		It("preserves the rest of the frontmatter and body", func() {
			original := "---\ntitle: Task One\nphase: execution\n---\n# Body\n\ntext\n"
			fields := LockFields{
				LockCluster:    "nuke",
				LockJob:        "job-1",
				LockID:         "lock-1",
				LockValidUntil: "2026-12-23T18:00:00Z",
				LockKeys:       []string{"task/one", "pr/o/r/1"},
			}
			updated, err := withLockFields([]byte(original), fields)
			Expect(err).NotTo(HaveOccurred(), "withLockFields")
			got := string(updated)
			Expect(got).To(HavePrefix("---\ntitle: Task One\nphase: execution\n"),
				"frontmatter changed unexpectedly:\n%s", got)
			Expect(got).To(HaveSuffix("---\n# Body\n\ntext\n"),
				"body changed unexpectedly:\n%s", got)
			Expect(got).To(ContainSubstring("lock_cluster: \"nuke\"\n"))
			Expect(got).To(ContainSubstring("lock_valid_until: \"2026-12-23T18:00:00Z\"\n"))
			Expect(got).To(ContainSubstring("lock_keys: [\"task/one\", \"pr/o/r/1\"]\n"))
			parsed, hasFM, err := parseLockFields(updated)
			Expect(err).NotTo(HaveOccurred(), "parseLockFields")
			Expect(hasFM).To(BeTrue(), "parseLockFields hasFM")
			Expect(parsed.LockID).To(Equal(fields.LockID))
			Expect(parsed.LockCluster).To(Equal(fields.LockCluster))
			Expect(parsed.LockJob).To(Equal(fields.LockJob))
			Expect(parsed.LockValidUntil).To(Equal(fields.LockValidUntil))
			Expect(strings.Join(parsed.LockKeys, ",")).To(Equal("task/one,pr/o/r/1"))
		})

		It("replaces existing lock fields and the block list", func() {
			original := "---\ntitle: T\nlock_id: old\nlock_keys:\n  - old-key\n  - other\nphase: execution\n---\nbody\n"
			fields := LockFields{
				LockCluster:    "c",
				LockJob:        "j",
				LockID:         "new",
				LockValidUntil: "2026-12-23T18:00:00Z",
				LockKeys:       []string{},
			}
			updated, err := withLockFields([]byte(original), fields)
			Expect(err).NotTo(HaveOccurred(), "withLockFields")
			got := string(updated)
			Expect(got).NotTo(ContainSubstring("old-key"), "old lock fields not removed:\n%s", got)
			Expect(got).NotTo(ContainSubstring("lock_id: old"),
				"old lock fields not removed:\n%s", got)
			Expect(got).To(ContainSubstring("lock_keys: []\n"),
				"empty lock_keys not rendered as []:\n%s", got)
			Expect(got).To(ContainSubstring("title: T\n"), "other frontmatter lost:\n%s", got)
			Expect(got).To(ContainSubstring("phase: execution\n"),
				"other frontmatter lost:\n%s", got)
			Expect(strings.Count(got, "lock_id:")).To(Equal(1),
				"expected exactly one lock_id line:\n%s", got)
		})

		It("quotes values so they cannot inject frontmatter keys", func() {
			original := "---\ntitle: T\n---\nbody\n"
			fields := LockFields{
				LockCluster:    "c\ninjected: yes",
				LockJob:        "---\nlock_id: evil",
				LockID:         "id: \"quoted\"",
				LockValidUntil: "2026-12-23T18:00:00Z",
				LockKeys:       []string{"a\nb", "c: d", "---"},
			}
			updated, err := withLockFields([]byte(original), fields)
			Expect(err).NotTo(HaveOccurred(), "withLockFields")
			parsed, hasFM, err := parseLockFields(updated)
			Expect(err).NotTo(HaveOccurred(), "parseLockFields")
			Expect(hasFM).To(BeTrue(), "parseLockFields hasFM")
			Expect(parsed.LockCluster).To(Equal(fields.LockCluster))
			Expect(parsed.LockJob).To(Equal(fields.LockJob))
			Expect(parsed.LockID).To(Equal(fields.LockID))
			Expect(parsed.LockKeys).To(HaveLen(3))
			Expect(parsed.LockKeys[0]).To(Equal("a\nb"))
			Expect(parsed.LockKeys[1]).To(Equal("c: d"))
			Expect(parsed.LockKeys[2]).To(Equal("---"))
			Expect(string(updated)).NotTo(ContainSubstring("\ninjected:"),
				"value injected a frontmatter key:\n%s", updated)
		})

		It("returns ErrMissingFrontmatter when the file has no frontmatter", func() {
			_, err := withLockFields([]byte("no frontmatter\n"), LockFields{LockID: "x"})
			Expect(errors.Is(err, ErrMissingFrontmatter)).To(
				BeTrue(),
				"expected ErrMissingFrontmatter, got %v",
				err,
			)
		})

		It("writes CRLF lock lines when the frontmatter uses CRLF", func() {
			original := "---\r\ntitle: T\r\nlock_id: \"old\"\r\nphase: execution\r\n---\r\nbody\r\n"
			fields := LockFields{
				LockCluster:    "c",
				LockJob:        "j",
				LockID:         "new",
				LockValidUntil: "2026-12-23T18:00:00Z",
				LockKeys:       []string{"task/x"},
			}
			updated, err := withLockFields([]byte(original), fields)
			Expect(err).NotTo(HaveOccurred(), "withLockFields")
			got := string(updated)
			Expect(got).To(ContainSubstring("lock_cluster: \"c\"\r\n"))
			Expect(got).To(ContainSubstring("lock_job: \"j\"\r\n"))
			Expect(got).To(ContainSubstring("lock_id: \"new\"\r\n"))
			Expect(got).To(ContainSubstring("lock_valid_until: \"2026-12-23T18:00:00Z\"\r\n"))
			Expect(got).To(ContainSubstring("lock_keys: [\"task/x\"]\r\n"))
			Expect(got).NotTo(ContainSubstring("lock_id: \"old\""))
			Expect(got).To(HavePrefix("---\r\ntitle: T\r\n"))
			Expect(got).To(HaveSuffix("phase: execution\r\n---\r\nbody\r\n"))
		})
	})

	Describe("withoutLockFields", func() {
		It("removes only the named lock fields", func() {
			original := "---\ntitle: T\nlock_cluster: \"c\"\nlock_job: \"j\"\nlock_id: \"id\"\nlock_valid_until: \"2026-12-23T18:00:00Z\"\nlock_keys: [\"a\"]\nlock_extra: keep\nphase: execution\n---\nbody\n"
			updated, err := withoutLockFields([]byte(original))
			Expect(err).NotTo(HaveOccurred(), "withoutLockFields")
			want := "---\ntitle: T\nlock_extra: keep\nphase: execution\n---\nbody\n"
			Expect(string(updated)).To(Equal(want))
		})

		It("returns content without frontmatter unchanged", func() {
			original := "plain body\n"
			updated, err := withoutLockFields([]byte(original))
			Expect(err).NotTo(HaveOccurred(), "withoutLockFields")
			Expect(string(updated)).To(Equal(original))
		})

		It("removes CRLF lock fields and keeps CRLF lines", func() {
			original := "---\r\ntitle: T\r\nlock_cluster: \"c\"\r\nlock_job: \"j\"\r\nlock_id: \"id\"\r\nlock_valid_until: \"2026-12-23T18:00:00Z\"\r\nlock_keys: [\"a\"]\r\nlock_extra: keep\r\nphase: execution\r\n---\r\nbody\r\n"
			updated, err := withoutLockFields([]byte(original))
			Expect(err).NotTo(HaveOccurred(), "withoutLockFields")
			want := "---\r\ntitle: T\r\nlock_extra: keep\r\nphase: execution\r\n---\r\nbody\r\n"
			Expect(string(updated)).To(Equal(want))
		})
	})

	Describe("isLockLive", func() {
		now := time.Date(2026, 12, 23, 18, 0, 0, 0, time.UTC)

		DescribeTable("reports whether the lock is live",
			func(fields LockFields, want bool) {
				Expect(isLockLive(fields, now)).To(Equal(want),
					"isLockLive(%+v)", fields)
			},
			Entry("valid until plus margin equals now is live",
				LockFields{
					LockID:         "id",
					LockValidUntil: now.Add(-lockSkewMargin).Format(time.RFC3339),
				},
				true,
			),
			Entry("one second past margin is expired",
				LockFields{
					LockID:         "id",
					LockValidUntil: now.Add(-lockSkewMargin - time.Second).Format(time.RFC3339),
				},
				false,
			),
			Entry("missing lock id is not live",
				LockFields{LockValidUntil: now.Add(time.Hour).Format(time.RFC3339)},
				false,
			),
			Entry("unparseable lock_valid_until is live",
				LockFields{LockID: "id", LockValidUntil: "not-a-time"},
				true,
			),
			Entry("empty lock_valid_until is live",
				LockFields{LockID: "id"},
				true,
			),
		)
	})

	Describe("isLenientLockLive", func() {
		now := time.Date(2026, 12, 23, 18, 0, 0, 0, time.UTC)

		DescribeTable("treats missing or unparseable validity as live without requiring a lock id",
			func(fields LockFields, want bool) {
				Expect(isLenientLockLive(fields, now)).To(Equal(want),
					"isLenientLockLive(%+v)", fields)
			},
			Entry("empty lock id with unparseable lock_valid_until is live",
				LockFields{LockValidUntil: "not-a-time"},
				true,
			),
			Entry("empty lock id with missing lock_valid_until is live",
				LockFields{},
				true,
			),
			Entry("future lock_valid_until is live",
				LockFields{LockValidUntil: now.Add(time.Hour).Format(time.RFC3339)},
				true,
			),
			Entry("one second past margin is expired",
				LockFields{
					LockValidUntil: now.Add(-lockSkewMargin - time.Second).Format(time.RFC3339),
				},
				false,
			),
		)
	})

	Describe("parseLockFields", func() {
		It("reports ErrMissingFrontmatter for invalid frontmatter YAML", func() {
			_, hasFM, err := parseLockFields([]byte("---\n: : :\n---\nbody\n"))
			Expect(hasFM).To(BeTrue(), "expected hasFrontmatter true")
			Expect(errors.Is(err, ErrMissingFrontmatter)).To(
				BeTrue(),
				"expected ErrMissingFrontmatter, got %v",
				err,
			)
		})
	})

	Describe("parseLockFieldsLenient", func() {
		DescribeTable("parses lock fields leniently",
			func(content string, wantFields LockFields, wantHasFM, wantHasLockID bool) {
				fields, hasFM, hasLockID := parseLockFieldsLenient([]byte(content))
				Expect(hasFM).To(Equal(wantHasFM), "hasFrontmatter")
				Expect(hasLockID).To(Equal(wantHasLockID), "hasLockIDLine")
				Expect(fields).To(Equal(wantFields), "fields")
			},
			Entry(
				"quoted and unquoted scalars with status and phase",
				"---\n"+
					"title: broken: [\n"+
					"lock_cluster: nuke\n"+
					"lock_job: \"job-1\"\n"+
					"lock_id: 'lock-1'\n"+
					"lock_valid_until: 2099-01-01T00:00:00Z\n"+
					"lock_keys: [\"task/one\", 'pr/o/r/1']\n"+
					"status: in_progress\n"+
					"phase: \"execution\"\n"+
					"---\nbody\n",
				LockFields{
					LockCluster:    "nuke",
					LockJob:        "job-1",
					LockID:         "lock-1",
					LockValidUntil: "2099-01-01T00:00:00Z",
					LockKeys:       []string{"task/one", "pr/o/r/1"},
					Status:         "in_progress",
					Phase:          "execution",
				},
				true,
				true,
			),
			Entry(
				"block list",
				"---\n"+
					"title: [unclosed\n"+
					"lock_id: \"lock-2\"\n"+
					"lock_valid_until: \"2099-01-01T00:00:00Z\"\n"+
					"lock_keys:\n"+
					"  - \"task/two\"\n"+
					"  - pr/o/r/2\n"+
					"status: in_progress\n"+
					"---\nbody\n",
				LockFields{
					LockID:         "lock-2",
					LockValidUntil: "2099-01-01T00:00:00Z",
					LockKeys:       []string{"task/two", "pr/o/r/2"},
					Status:         "in_progress",
				},
				true,
				true,
			),
			Entry(
				"CRLF lines",
				"---\r\n"+
					"title: [unclosed\r\n"+
					"lock_id: \"lock-3\"\r\n"+
					"lock_valid_until: \"2099-01-01T00:00:00Z\"\r\n"+
					"lock_keys:\r\n"+
					"  - \"task/three\"\r\n"+
					"status: done\r\n"+
					"phase: execution\r\n"+
					"---\r\nbody\r\n",
				LockFields{
					LockID:         "lock-3",
					LockValidUntil: "2099-01-01T00:00:00Z",
					LockKeys:       []string{"task/three"},
					Status:         "done",
					Phase:          "execution",
				},
				true,
				true,
			),
			Entry(
				"unknown lock key ignored",
				"---\n"+
					"title: [unclosed\n"+
					"lock_id: \"lock-4\"\n"+
					"lock_extra: ignore-me\n"+
					"lock_valid_until: \"2099-01-01T00:00:00Z\"\n"+
					"lock_keys: [\"task/four\"]\n"+
					"---\nbody\n",
				LockFields{
					LockID:         "lock-4",
					LockValidUntil: "2099-01-01T00:00:00Z",
					LockKeys:       []string{"task/four"},
				},
				true,
				true,
			),
			Entry(
				"no lock line",
				"---\ntitle: [unclosed\nstatus: in_progress\n---\nbody\n",
				LockFields{Status: "in_progress", LockKeys: []string{}},
				true,
				false,
			),
			Entry(
				"empty quoted lock id",
				"---\ntitle: [unclosed\nlock_id: \"\"\n---\nbody\n",
				LockFields{LockKeys: []string{}},
				true,
				true,
			),
			Entry(
				"bare lock id line",
				"---\ntitle: [unclosed\nlock_id:\n---\nbody\n",
				LockFields{LockKeys: []string{}},
				true,
				true,
			),
			Entry(
				"garbled lock id value",
				"---\ntitle: [unclosed\nlock_id: [unclosed\n---\nbody\n",
				LockFields{LockID: "[unclosed", LockKeys: []string{}},
				true,
				true,
			),
			Entry(
				"no frontmatter",
				"plain body\n",
				LockFields{LockKeys: []string{}},
				false,
				false,
			),
		)
	})
})
