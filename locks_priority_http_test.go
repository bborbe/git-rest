// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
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
	priorityHTTPOrdinarySeed    = "---\ntitle: Ordinary Task\nstatus: todo\nphase: execution\n---\n# Ordinary\n\nseed\n"
	priorityHTTPOrdinaryUpdated = "---\ntitle: Ordinary Task\nstatus: todo\nphase: execution\n---\n# Ordinary\n\nupdated\n"
	priorityHTTPLockedSeed      = "---\ntitle: Locked Task\nstatus: in_progress\nphase: execution\n---\n# Locked\n\nbody\n"
)

type lockPriorityHTTPFixture struct {
	bare   string
	clone  string
	router http.Handler
}

func newLockPriorityHTTPFixture() *lockPriorityHTTPFixture {
	root := GinkgoT().TempDir()
	bare := filepath.Join(root, "origin.git")
	runGit(root, "init", "--bare", "--initial-branch=main", bare)

	seed := filepath.Join(root, "seed")
	runGit(root, "init", seed)
	runGit(seed, "config", "user.email", "test@example.com")
	runGit(seed, "config", "user.name", "Test")
	runGit(seed, "checkout", "-b", "main")
	Expect(os.MkdirAll(filepath.Join(seed, "tasks"), 0o750)).To(Succeed())
	Expect(
		os.WriteFile(
			filepath.Join(seed, "tasks", "ordinary.md"),
			[]byte(priorityHTTPOrdinarySeed),
			0o600,
		),
	).To(Succeed())
	Expect(
		os.WriteFile(
			filepath.Join(seed, "tasks", "locked.md"),
			[]byte(priorityHTTPLockedSeed),
			0o600,
		),
	).To(Succeed())
	runGit(seed, "add", "-A")
	runGit(seed, "commit", "-m", "init")
	runGit(seed, "remote", "add", "origin", bare)
	runGit(seed, "push", "origin", "main")
	runGit(bare, "symbolic-ref", "HEAD", "refs/heads/main")

	clone := filepath.Join(root, "clone")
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
	router := main.NewRouter(
		context.Background(),
		client,
		metrics.NewMetrics(),
		clone,
		"",
		true,
	)
	return &lockPriorityHTTPFixture{bare: bare, clone: clone, router: router}
}

func servePriorityHTTP(
	router http.Handler,
	method, target, body string,
) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	return rec
}

var _ = Describe("Lock priority", func() {
	It("AC9: a lock commit reaches the remote while an ordinary write is still pending", func() {
		f := newLockPriorityHTTPFixture()
		baseHead := strings.TrimSpace(runGit(f.bare, "rev-parse", "refs/heads/main"))

		rec := servePriorityHTTP(
			f.router,
			http.MethodPost,
			"/api/v1/files/tasks/ordinary.md",
			priorityHTTPOrdinaryUpdated,
		)
		Expect(rec.Code).To(Equal(http.StatusOK))

		rec = servePriorityHTTP(
			f.router,
			http.MethodPost,
			lockHTTPTarget("tasks/locked.md"),
			lockHTTPBody("lock-1"),
		)
		Expect(rec.Code).To(Equal(http.StatusOK))

		head := strings.TrimSpace(runGit(f.bare, "rev-parse", "refs/heads/main"))
		Expect(head).NotTo(Equal(baseHead))
		Expect(strings.TrimSpace(runGit(f.bare, "rev-parse", head+"^"))).To(Equal(baseHead))
		Expect(
			runGit(f.bare, "show", "main:tasks/locked.md"),
		).To(ContainSubstring(`lock_id: "lock-1"`))
		Expect(runGit(f.bare, "show", "main:tasks/ordinary.md")).To(Equal(priorityHTTPOrdinarySeed))

		// The ordinary write is staged and pending in the clone, not committed
		// or pushed, because the 10-minute flush window has not elapsed.
		Expect(strings.TrimSpace(runGit(f.clone, "status", "--porcelain"))).
			To(ContainSubstring("tasks/ordinary.md"))
		Expect(
			strings.TrimSpace(runGit(f.clone, "rev-parse", "refs/heads/main")),
		).To(Equal(baseHead))
	})
})
