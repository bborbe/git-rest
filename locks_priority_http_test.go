// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	main "github.com/bborbe/git-rest"
	"github.com/bborbe/git-rest/pkg/git"
	"github.com/bborbe/git-rest/pkg/metrics"
)

const (
	lockPriorityHTTPOrdinaryInitial = "---\ntitle: Ordinary\nstatus: in_progress\n---\nbody v0\n"
	lockPriorityHTTPLockedInitial   = "---\ntitle: Locked\nstatus: in_progress\n---\nbody v0\n"
)

func newLockPriorityHTTPFixture() (bare, clone string, router http.Handler) {
	root := GinkgoT().TempDir()
	bare = filepath.Join(root, "origin.git")
	cmd := exec.Command("git", "init", "--bare", "--initial-branch=main", bare)
	out, err := cmd.CombinedOutput()
	Expect(err).NotTo(HaveOccurred(), string(out))

	seed := filepath.Join(root, "seed")
	runGit(root, "init", seed)
	runGit(seed, "config", "user.email", "test@example.com")
	runGit(seed, "config", "user.name", "Test")
	runGit(seed, "checkout", "-b", "main")
	Expect(os.MkdirAll(filepath.Join(seed, "25 Tasks"), 0o750)).To(Succeed())
	Expect(
		os.WriteFile(
			filepath.Join(seed, "25 Tasks", "ordinary.md"),
			[]byte(lockPriorityHTTPOrdinaryInitial),
			0o600,
		),
	).To(Succeed())
	Expect(
		os.WriteFile(
			filepath.Join(seed, "25 Tasks", "locked.md"),
			[]byte(lockPriorityHTTPLockedInitial),
			0o600,
		),
	).To(Succeed())
	runGit(seed, "add", "-A")
	runGit(seed, "commit", "-m", "init")
	runGit(seed, "remote", "add", "origin", bare)
	runGit(seed, "push", "origin", "main")
	runGit(bare, "symbolic-ref", "HEAD", "refs/heads/main")

	clone = filepath.Join(root, "clone")
	runGit(root, "clone", bare, clone)
	runGit(clone, "config", "user.email", "test@example.com")
	runGit(clone, "config", "user.name", "Test")

	client := git.New(
		clone,
		metrics.NewMetrics(),
		libtime.NewCurrentDateTime(),
		"",
		git.NewMarkerResolver(clone),
		git.WithLockEnabled(true),
		git.WithCluster("test"),
		git.WithCoalesce(git.CoalesceConfig{
			Enabled:  true,
			Delay:    10 * time.Minute,
			MaxDelay: 10 * time.Minute,
		}),
	)
	router = main.NewRouter(
		context.Background(),
		client,
		metrics.NewMetrics(),
		clone,
		"",
		true,
	)
	return bare, clone, router
}

var _ = Describe("Lock priority", func() {
	It("serves a lock commit ahead of a pending ordinary write", func() {
		bare, _, router := newLockPriorityHTTPFixture()
		currentLockRouter = router
		preHead := remoteHeadOf(bare)

		ordinaryContent := "---\ntitle: Ordinary\nstatus: in_progress\nphase: execution\n" +
			"---\nbody v2\n"
		ordinaryTarget := (&url.URL{Path: "/api/v1/files/25 Tasks/ordinary.md"}).String()
		rec := serveLockHTTP(http.MethodPost, ordinaryTarget, ordinaryContent)
		Expect(rec.Code).To(Equal(http.StatusOK))

		rec = serveLockHTTP(
			http.MethodPost,
			lockHTTPTarget("25 Tasks/locked.md"),
			lockHTTPBody("lock-1"),
		)
		Expect(rec.Code).To(Equal(http.StatusOK))
		var result git.LockResult
		Expect(json.Unmarshal(rec.Body.Bytes(), &result)).To(Succeed())
		Expect(result.HeadSHA).To(Equal(remoteHeadOf(bare)))
		Expect(result.HeadSHA).NotTo(Equal(preHead))

		locked := remoteFileAt(bare, "refs/heads/main", "25 Tasks/locked.md")
		Expect(locked).To(ContainSubstring(`lock_id: "lock-1"`))
		// The ordinary write is still staged in the coalesce buffer: the lock
		// commit did not flush or batch it.
		ordinary := remoteFileAt(bare, "refs/heads/main", "25 Tasks/ordinary.md")
		Expect(ordinary).To(Equal(lockPriorityHTTPOrdinaryInitial))
		Expect(strings.Contains(ordinary, "body v2")).To(BeFalse())
	})
})
