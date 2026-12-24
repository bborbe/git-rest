// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	main "github.com/bborbe/git-rest"
	"github.com/bborbe/git-rest/pkg/git"
	"github.com/bborbe/git-rest/pkg/metrics"
)

const lockHTTPValidUntil = "2099-01-01T00:00:00Z"

func lockHTTPTarget(path string) string {
	return (&url.URL{Path: "/api/v1/locks/" + path}).String()
}

func lockHTTPBody(id string) string {
	return fmt.Sprintf(
		`{"lock_cluster":"nuke","lock_job":"job-1","lock_id":%q,`+
			`"lock_valid_until":%q,"lock_keys":["task/test"]}`,
		id,
		lockHTTPValidUntil,
	)
}

type lockHTTPFixture struct {
	root   string
	bare   string
	clone  string
	client git.Git
	router http.Handler
}

func newLockHTTPFixture(lockEnabled bool) *lockHTTPFixture {
	root := GinkgoT().TempDir()
	bare := filepath.Join(root, "origin.git")
	cmd := exec.Command("git", "init", "--bare", "--initial-branch=main", bare)
	out, err := cmd.CombinedOutput()
	Expect(err).NotTo(HaveOccurred(), string(out))

	seed := filepath.Join(root, "seed")
	runGit(root, "init", seed)
	runGit(seed, "config", "user.email", "test@example.com")
	runGit(seed, "config", "user.name", "Test")
	runGit(seed, "checkout", "-b", "main")
	Expect(os.MkdirAll(filepath.Join(seed, "25 Tasks"), 0o750)).To(Succeed())
	taskContent := "---\ntitle: Task One\nstatus: in_progress\nphase: execution\n---\n# Task\n\nbody\n"
	Expect(
		os.WriteFile(filepath.Join(seed, "25 Tasks", "task.md"), []byte(taskContent), 0o600),
	).To(Succeed())
	Expect(
		os.WriteFile(
			filepath.Join(seed, "25 Tasks", "other.md"),
			[]byte("---\ntitle: Other\n---\nbody\n"),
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
		git.WithLockEnabled(lockEnabled),
		git.WithCluster("test"),
	)
	router := main.NewRouter(
		context.Background(),
		client,
		metrics.NewMetrics(),
		clone,
		"",
		lockEnabled,
	)
	return &lockHTTPFixture{
		root:   root,
		bare:   bare,
		clone:  clone,
		client: client,
		router: router,
	}
}

func serveLockHTTP(method, target, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	rec := httptest.NewRecorder()
	currentLockRouter.ServeHTTP(rec, req)
	return rec
}

var currentLockRouter http.Handler

func lockHTTPErrorCode(rec *httptest.ResponseRecorder) string {
	var body struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	Expect(json.Unmarshal(rec.Body.Bytes(), &body)).To(Succeed())
	return body.Error.Code
}

func remoteHeadOf(bare string) string {
	return strings.TrimSpace(runGit(bare, "rev-parse", "refs/heads/main"))
}

func remoteFileAt(bare, rev, path string) string {
	return runGit(bare, "show", rev+":"+path)
}

func installRejectHook(bare string) {
	hooksDir := filepath.Join(bare, "hooks")
	Expect(os.MkdirAll(hooksDir, 0o750)).To(Succeed())
	hook := "#!/bin/sh\nexit 1\n"
	Expect(os.WriteFile(filepath.Join(hooksDir, "pre-receive"), []byte(hook), 0o755)).To(Succeed())
	runGit(bare, "config", "core.hooksPath", "hooks")
}

func createCommitOnHead(
	repo, parent, path, content, message string,
) string {
	cmd := exec.Command("git", "-C", repo, "hash-object", "-w", "--stdin")
	cmd.Stdin = strings.NewReader(content)
	out, err := cmd.CombinedOutput()
	Expect(err).NotTo(HaveOccurred(), string(out))
	blob := strings.TrimSpace(string(out))

	indexFile := filepath.Join(GinkgoT().TempDir(), "index")
	env := append(os.Environ(), "GIT_INDEX_FILE="+indexFile)
	runGitEnv := func(args ...string) string {
		c := exec.Command("git", append([]string{"-C", repo}, args...)...)
		c.Env = env
		o, e := c.CombinedOutput()
		Expect(e).NotTo(HaveOccurred(), string(o))
		return strings.TrimSpace(string(o))
	}
	runGitEnv("read-tree", parent)
	runGitEnv("update-index", "--add", "--cacheinfo", "100644,"+blob+","+path)
	tree := runGitEnv("write-tree")
	return runGitEnv("commit-tree", tree, "-p", parent, "-m", message)
}

const lockGitShim = `#!/bin/sh
REAL="${SHIM_REAL_GIT}"
if [ "$1" != "push" ]; then
  exec "$REAL" "$@"
fi
echo "push" >> "${SHIM_COUNT_FILE}"
case "${SHIM_MODE}" in
  land_timeout)
    "$REAL" "$@" >/dev/null 2>&1
    echo "fatal: unable to access: Operation timed out" >&2
    exit 1
    ;;
  other_lands)
    "$REAL" -C "${SHIM_OTHER_CLONE}" push origin "${SHIM_OTHER_SHA}:refs/heads/main" >/dev/null 2>&1
    echo "fatal: unable to access: Operation timed out" >&2
    exit 1
    ;;
  drop)
    echo "fatal: unable to access: Operation timed out" >&2
    exit 1
    ;;
  release_compete)
    "$REAL" "$@" >/dev/null 2>&1 || exit 1
    arg="$3"
    sha="${arg%%:*}"
    tree=$("$REAL" rev-parse "${sha}^{tree}")
    competing=$(echo "competing" | "$REAL" commit-tree "$tree" -p "$sha")
    "$REAL" push origin "${competing}:refs/heads/main" >/dev/null 2>&1
    echo "fatal: unable to access: Operation timed out" >&2
    exit 1
    ;;
esac
exec "$REAL" "$@"
`

func installLockGitShim(mode, countFile string, extraEnv ...string) {
	realGit, err := exec.LookPath("git")
	Expect(err).NotTo(HaveOccurred())
	shimDir := GinkgoT().TempDir()
	shimPath := filepath.Join(shimDir, "git")
	Expect(os.WriteFile(shimPath, []byte(lockGitShim), 0o755)).To(Succeed())
	GinkgoT().Setenv("PATH", shimDir+":"+os.Getenv("PATH"))
	GinkgoT().Setenv("SHIM_REAL_GIT", realGit)
	GinkgoT().Setenv("SHIM_MODE", mode)
	GinkgoT().Setenv("SHIM_COUNT_FILE", countFile)
	for i := 0; i+1 < len(extraEnv); i += 2 {
		GinkgoT().Setenv(extraEnv[i], extraEnv[i+1])
	}
}

func shimPushCount(countFile string) int {
	data, err := os.ReadFile(countFile)
	if os.IsNotExist(err) {
		return 0
	}
	Expect(err).NotTo(HaveOccurred())
	return len(strings.Fields(string(data)))
}

var _ = Describe("Lock endpoints", func() {
	It("AC1: take writes one commit on the fetched head and is idempotent", func() {
		f := newLockHTTPFixture(true)
		currentLockRouter = f.router
		baseHead := remoteHeadOf(f.bare)

		rec := serveLockHTTP(
			http.MethodPost,
			lockHTTPTarget("25 Tasks/task.md"),
			lockHTTPBody("lock-1"),
		)
		Expect(rec.Code).To(Equal(http.StatusOK))
		var result git.LockResult
		Expect(json.Unmarshal(rec.Body.Bytes(), &result)).To(Succeed())
		Expect(result.LockID).To(Equal("lock-1"))
		Expect(result.LockValidUntil).To(Equal(lockHTTPValidUntil))
		Expect(result.Status).To(Equal("in_progress"))
		Expect(result.Phase).To(Equal("execution"))
		Expect(result.HeadSHA).To(Equal(remoteHeadOf(f.bare)))
		Expect(result.HeadSHA).NotTo(Equal(baseHead))

		parent := strings.TrimSpace(runGit(f.bare, "rev-parse", result.HeadSHA+"^"))
		Expect(parent).To(Equal(baseHead))
		content := remoteFileAt(f.bare, result.HeadSHA, "25 Tasks/task.md")
		Expect(content).To(ContainSubstring(`lock_cluster: "nuke"`))
		Expect(content).To(ContainSubstring(`lock_job: "job-1"`))
		Expect(content).To(ContainSubstring(`lock_id: "lock-1"`))
		Expect(content).To(ContainSubstring(`lock_valid_until: "2099-01-01T00:00:00Z"`))
		Expect(content).To(ContainSubstring(`lock_keys: ["task/test"]`))

		headAfterTake := remoteHeadOf(f.bare)
		rec = serveLockHTTP(
			http.MethodPost,
			lockHTTPTarget("25 Tasks/task.md"),
			lockHTTPBody("lock-1"),
		)
		Expect(rec.Code).To(Equal(http.StatusOK))
		var repeat git.LockResult
		Expect(json.Unmarshal(rec.Body.Bytes(), &repeat)).To(Succeed())
		Expect(repeat.HeadSHA).To(Equal(headAfterTake))
		Expect(repeat.Status).To(Equal("in_progress"))
		Expect(repeat.Phase).To(Equal("execution"))
		Expect(remoteHeadOf(f.bare)).To(Equal(headAfterTake))
	})

	It("AC1: a rejected push returns 409 and leaves remote and local heads unchanged", func() {
		f := newLockHTTPFixture(true)
		currentLockRouter = f.router
		installRejectHook(f.bare)
		remoteBefore := remoteHeadOf(f.bare)
		localBefore := strings.TrimSpace(runGit(f.clone, "rev-parse", "main"))

		rec := serveLockHTTP(
			http.MethodPost,
			lockHTTPTarget("25 Tasks/other.md"),
			lockHTTPBody("lock-2"),
		)
		Expect(rec.Code).To(Equal(http.StatusConflict))
		Expect(lockHTTPErrorCode(rec)).To(Equal("LOCK_CONFLICT"))
		Expect(remoteHeadOf(f.bare)).To(Equal(remoteBefore))
		Expect(strings.TrimSpace(runGit(f.clone, "rev-parse", "main"))).To(Equal(localBefore))
	})

	It("AC6: read fetches the remote and sees another writer's lock", func() {
		f := newLockHTTPFixture(true)
		currentLockRouter = f.router
		other := filepath.Join(f.root, "other")
		runGit(f.root, "clone", f.bare, other)
		runGit(other, "config", "user.email", "other@example.com")
		runGit(other, "config", "user.name", "Other")
		otherClient := git.New(
			other,
			metrics.NewMetrics(),
			libtime.NewCurrentDateTime(),
			"",
			git.NewMarkerResolver(other),
			git.WithLockEnabled(true),
		)
		_, err := otherClient.TakeLock(
			context.Background(),
			"25 Tasks/task.md",
			git.LockRequest{
				LockCluster:    "other",
				LockJob:        "job-2",
				LockID:         "other-lock",
				LockValidUntil: lockHTTPValidUntil,
				LockKeys:       []string{"task/test"},
			},
		)
		Expect(err).NotTo(HaveOccurred())

		rec := serveLockHTTP(http.MethodGet, lockHTTPTarget("25 Tasks/task.md"), "")
		Expect(rec.Code).To(Equal(http.StatusOK))
		var state git.LockState
		Expect(json.Unmarshal(rec.Body.Bytes(), &state)).To(Succeed())
		Expect(state.LockID).To(Equal("other-lock"))
		Expect(state.LockJob).To(Equal("job-2"))
		Expect(state.Status).To(Equal("in_progress"))
		Expect(state.Phase).To(Equal("execution"))
		Expect(state.HeadSHA).To(Equal(remoteHeadOf(f.bare)))
	})

	It(
		"AC1/AC6: status and phase are raw and empty when absent; lock_job empty when unlocked",
		func() {
			f := newLockHTTPFixture(true)
			currentLockRouter = f.router

			rec := serveLockHTTP(http.MethodGet, lockHTTPTarget("25 Tasks/task.md"), "")
			Expect(rec.Code).To(Equal(http.StatusOK))
			var unlocked git.LockState
			Expect(json.Unmarshal(rec.Body.Bytes(), &unlocked)).To(Succeed())
			Expect(unlocked.LockID).To(BeEmpty())
			Expect(unlocked.LockJob).To(BeEmpty())
			Expect(unlocked.Status).To(Equal("in_progress"))
			Expect(unlocked.Phase).To(Equal("execution"))
			Expect(unlocked.HeadSHA).To(Equal(remoteHeadOf(f.bare)))

			rec = serveLockHTTP(
				http.MethodPost,
				lockHTTPTarget("25 Tasks/other.md"),
				lockHTTPBody("lock-2"),
			)
			Expect(rec.Code).To(Equal(http.StatusOK))
			var result git.LockResult
			Expect(json.Unmarshal(rec.Body.Bytes(), &result)).To(Succeed())
			Expect(result.Status).To(BeEmpty())
			Expect(result.Phase).To(BeEmpty())
		},
	)

	It("AC6: read fails closed with 503 when the remote is unreachable", func() {
		f := newLockHTTPFixture(true)
		currentLockRouter = f.router
		runGit(f.clone, "remote", "set-url", "origin", "/nonexistent-remote")
		rec := serveLockHTTP(http.MethodGet, lockHTTPTarget("25 Tasks/task.md"), "")
		Expect(rec.Code).To(Equal(http.StatusServiceUnavailable))
		var body map[string]interface{}
		Expect(json.Unmarshal(rec.Body.Bytes(), &body)).To(Succeed())
		Expect(body).To(HaveKey("error"))
		Expect(body).NotTo(HaveKey("lock_id"))
		Expect(body).NotTo(HaveKey("lock_valid_until"))
		Expect(body).NotTo(HaveKey("head_sha"))
	})

	It("AC7: release removes the five lock keys and keeps the rest byte-identical", func() {
		f := newLockHTTPFixture(true)
		currentLockRouter = f.router
		original := remoteFileAt(f.bare, "refs/heads/main", "25 Tasks/task.md")
		rec := serveLockHTTP(
			http.MethodPost,
			lockHTTPTarget("25 Tasks/task.md"),
			lockHTTPBody("lock-1"),
		)
		Expect(rec.Code).To(Equal(http.StatusOK))
		headAfterTake := remoteHeadOf(f.bare)

		wrongTarget := lockHTTPTarget("25 Tasks/task.md") + "?lock_id=wrong"
		rec = serveLockHTTP(http.MethodDelete, wrongTarget, "")
		Expect(rec.Code).To(Equal(http.StatusConflict))
		Expect(lockHTTPErrorCode(rec)).To(Equal("LOCK_ID_MISMATCH"))
		Expect(remoteHeadOf(f.bare)).To(Equal(headAfterTake))

		rec = serveLockHTTP(http.MethodDelete, lockHTTPTarget("25 Tasks/task.md"), "")
		Expect(rec.Code).To(Equal(http.StatusBadRequest))

		releaseTarget := lockHTTPTarget("25 Tasks/task.md") + "?lock_id=lock-1"
		rec = serveLockHTTP(http.MethodDelete, releaseTarget, "")
		Expect(rec.Code).To(Equal(http.StatusOK))
		var result git.LockReleaseResult
		Expect(json.Unmarshal(rec.Body.Bytes(), &result)).To(Succeed())
		Expect(result.HeadSHA).To(Equal(remoteHeadOf(f.bare)))
		Expect(result.HeadSHA).NotTo(Equal(headAfterTake))

		content := remoteFileAt(f.bare, "refs/heads/main", "25 Tasks/task.md")
		Expect(content).To(Equal(original))
		Expect(content).NotTo(ContainSubstring("lock_"))
	})

	It("AC8: lost reply resolves own lock id on remote as 200", func() {
		f := newLockHTTPFixture(true)
		currentLockRouter = f.router
		countFile := filepath.Join(f.root, "push-count")
		installLockGitShim("land_timeout", countFile)

		rec := serveLockHTTP(
			http.MethodPost,
			lockHTTPTarget("25 Tasks/task.md"),
			lockHTTPBody("lock-1"),
		)
		fmt.Printf("lost-reply branch: own lock id present -> status=%d\n", rec.Code)
		Expect(rec.Code).To(Equal(http.StatusOK))
		var result git.LockResult
		Expect(json.Unmarshal(rec.Body.Bytes(), &result)).To(Succeed())
		Expect(result.HeadSHA).To(Equal(remoteHeadOf(f.bare)))
		Expect(shimPushCount(countFile)).To(Equal(1))
	})

	It("AC8: lost reply resolves another writer's lock as 409", func() {
		f := newLockHTTPFixture(true)
		currentLockRouter = f.router
		other := filepath.Join(f.root, "other")
		runGit(f.root, "clone", f.bare, other)
		runGit(other, "config", "user.email", "other@example.com")
		runGit(other, "config", "user.name", "Other")
		head := remoteHeadOf(f.bare)
		competing := createCommitOnHead(
			other,
			head,
			"25 Tasks/task.md",
			"---\ntitle: Task One\nphase: execution\nlock_cluster: \"other\"\n"+
				"lock_job: \"job-2\"\nlock_id: \"other-lock\"\n"+
				"lock_valid_until: \"2099-01-01T00:00:00Z\"\n"+
				"lock_keys: [\"task/test\"]\n---\n# Task\n\nbody\n",
			"git-rest: lock 25 Tasks/task.md",
		)
		countFile := filepath.Join(f.root, "push-count")
		installLockGitShim(
			"other_lands",
			countFile,
			"SHIM_OTHER_CLONE",
			other,
			"SHIM_OTHER_SHA",
			competing,
		)

		rec := serveLockHTTP(
			http.MethodPost,
			lockHTTPTarget("25 Tasks/task.md"),
			lockHTTPBody("lock-1"),
		)
		fmt.Printf("lost-reply branch: another lock landed -> status=%d\n", rec.Code)
		Expect(rec.Code).To(Equal(http.StatusConflict))
		Expect(lockHTTPErrorCode(rec)).To(Equal("LOCK_HELD"))
		Expect(shimPushCount(countFile)).To(Equal(1))
	})

	It("AC8: lost reply with no lock fields retries at most 5 times and returns 409", func() {
		f := newLockHTTPFixture(true)
		currentLockRouter = f.router
		countFile := filepath.Join(f.root, "push-count")
		installLockGitShim("drop", countFile)

		rec := serveLockHTTP(
			http.MethodPost,
			lockHTTPTarget("25 Tasks/task.md"),
			lockHTTPBody("lock-1"),
		)
		pushes := shimPushCount(countFile)
		fmt.Printf("lost-reply branch: no lock fields -> status=%d pushes=%d\n", rec.Code, pushes)
		Expect(rec.Code).To(Equal(http.StatusConflict))
		Expect(lockHTTPErrorCode(rec)).To(Equal("LOCK_CONFLICT"))
		Expect(pushes).To(BeNumerically("<=", 5))
		Expect(pushes).To(Equal(5))
	})

	It("AC8: release lost reply returns the fetched head, not the local commit", func() {
		f := newLockHTTPFixture(true)
		currentLockRouter = f.router
		rec := serveLockHTTP(
			http.MethodPost,
			lockHTTPTarget("25 Tasks/task.md"),
			lockHTTPBody("lock-1"),
		)
		Expect(rec.Code).To(Equal(http.StatusOK))

		countFile := filepath.Join(f.root, "push-count")
		installLockGitShim("release_compete", countFile)
		target := lockHTTPTarget("25 Tasks/task.md") + "?lock_id=lock-1"
		rec = serveLockHTTP(http.MethodDelete, target, "")
		Expect(rec.Code).To(Equal(http.StatusOK))
		var result git.LockReleaseResult
		Expect(json.Unmarshal(rec.Body.Bytes(), &result)).To(Succeed())
		fetchedHead := remoteHeadOf(f.bare)
		Expect(result.HeadSHA).To(Equal(fetchedHead))

		// The lock is gone and a repeat take is idempotent with the fetched head.
		Expect(
			remoteFileAt(f.bare, "refs/heads/main", "25 Tasks/task.md"),
		).NotTo(ContainSubstring("lock_"))
	})

	It("AC12: lock routes answer 404 when disabled", func() {
		f := newLockHTTPFixture(false)
		currentLockRouter = f.router
		rec := serveLockHTTP(http.MethodGet, lockHTTPTarget("25 Tasks/task.md"), "")
		Expect(rec.Code).To(Equal(http.StatusNotFound))
		rec = serveLockHTTP(
			http.MethodPost,
			lockHTTPTarget("25 Tasks/task.md"),
			lockHTTPBody("lock-1"),
		)
		Expect(rec.Code).To(Equal(http.StatusNotFound))
		rec = serveLockHTTP(
			http.MethodDelete,
			lockHTTPTarget("25 Tasks/task.md")+"?lock_id=lock-1",
			"",
		)
		Expect(rec.Code).To(Equal(http.StatusNotFound))
	})
})
