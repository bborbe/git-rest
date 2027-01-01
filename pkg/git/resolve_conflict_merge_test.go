// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

// This file holds INTERNAL tests for unexported quarantine helpers
// (resolveConflictPaths, quarantineOne, unsafeConflictPath,
// quarantineDestPath) and pathological branches that cannot be reached
// via the external Pull API (e.g. crafted unsafe paths a real git merge
// cannot produce, all-fail-abort fixtures).
//
// END-TO-END integration tests for the successful quarantine path
// (resolver fails -> quarantine succeeds -> merge commits with
// `quarantined=[...]`, IncQuarantinedFiles fires, working tree clean)
// live in pkg/git/git_test.go:
//   - AC3 (single conflict, file quarantined) -> line 977
//   - AC1-AC6 + AC12 (1-of-11 happy path)    -> line 1067
//   - AC2 (resolver succeeds, no quarantine)  -> line 919
// Those tests use the external test package (package git_test) +
// mocks.FakeMetrics. The split is intentional and called out in
// unsafeTestMetrics's doc comment below.

package git

import (
	"context"
	stderrors "errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	liberrors "github.com/bborbe/errors"
	libtime "github.com/bborbe/time"

	pkgmetrics "github.com/bborbe/git-rest/pkg/metrics"
)

// unsafeTestMetrics is a minimal metrics.Metrics implementation used by the
// internal tests in this file. It records per-method call counts and
// arguments so the tests can assert on counters and merge outcomes WITHOUT
// importing mocks.FakeMetrics.
//
// Why not Counterfeiter mocks: the tests in this file live in `package git`
// (internal) because they call unexported symbols (resolveConflictPaths,
// quarantineOne, quarantineDestPath, unsafeConflictPath). The generated mock
// at `mocks/metrics.go` already imports `pkg/git` (counterfeiter directive
// lives there), so importing `mocks` from inside `package git` would create
// a cycle (pkg/git -> mocks -> pkg/git). External-test-package tests in
// `git_test.go` correctly use mocks.FakeMetrics; these internal tests have
// to roll their own.
type unsafeTestMetrics struct {
	mu                      sync.Mutex
	incResolverFailureCalls []string
	incMergeOutcomeCalls    []string
	incQuarantineCauseCalls []pkgmetrics.QuarantineCause
}

func (u *unsafeTestMetrics) ObserveGitOperation(_ string, _ float64) {}

func (u *unsafeTestMetrics) IncGitOperationError(_ string) {}

func (u *unsafeTestMetrics) IncHTTPRequest(_, _, _ string) {}

func (u *unsafeTestMetrics) IncRebaseConflict() {}

func (u *unsafeTestMetrics) IncMergeOutcome(result string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.incMergeOutcomeCalls = append(u.incMergeOutcomeCalls, result)
}

func (u *unsafeTestMetrics) IncConflictPaths(_ int) {}

func (u *unsafeTestMetrics) IncResolverFailure(category string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.incResolverFailureCalls = append(u.incResolverFailureCalls, category)
}

func (u *unsafeTestMetrics) IncQuarantinedFiles() {}

func (u *unsafeTestMetrics) IncQuarantineCause(cause pkgmetrics.QuarantineCause) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.incQuarantineCauseCalls = append(u.incQuarantineCauseCalls, cause)
}

func (u *unsafeTestMetrics) quarantineCauseCount() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return len(u.incQuarantineCauseCalls)
}

func (u *unsafeTestMetrics) quarantineCauseAt(i int) pkgmetrics.QuarantineCause {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.incQuarantineCauseCalls[i]
}

func (u *unsafeTestMetrics) SetQuarantinedBacklog(_ int) {}

func (u *unsafeTestMetrics) IncPullRescue() {}

func (u *unsafeTestMetrics) IncAutoresolved() {}

func (u *unsafeTestMetrics) IncBodyMerged() {}

func (u *unsafeTestMetrics) IncRefRequest(_, _ string) {}

func (u *unsafeTestMetrics) IncPushRetry() {}

func (u *unsafeTestMetrics) ObservePushLockWait(_, _ string, _ float64) {}

func (u *unsafeTestMetrics) ObservePushGitRun(_, _ string, _ float64) {}

func (u *unsafeTestMetrics) ObservePushBytesSent(_, _ string, _ float64) {}

func (u *unsafeTestMetrics) ObservePushReply(_, _ string, _ float64) {}

func (u *unsafeTestMetrics) IncLockAttempt(_, _, _ string) {}

func (u *unsafeTestMetrics) IncWriteFlush(_ string) {}

func (u *unsafeTestMetrics) IncWriteCoalesced() {}

func (u *unsafeTestMetrics) SetWritePending(_ int) {}

func (u *unsafeTestMetrics) unsafePathCount() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	n := 0
	for _, c := range u.incResolverFailureCalls {
		if c == "unsafe_path" {
			n++
		}
	}
	return n
}

func (u *unsafeTestMetrics) nestedCount() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	n := 0
	for _, c := range u.incResolverFailureCalls {
		if c == "nested_source" {
			n++
		}
	}
	return n
}

func (u *unsafeTestMetrics) quarantineIOCount() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	n := 0
	for _, c := range u.incResolverFailureCalls {
		if c == "quarantine_io_failed" {
			n++
		}
	}
	return n
}

func (u *unsafeTestMetrics) abortedCount() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	n := 0
	for _, c := range u.incMergeOutcomeCalls {
		if c == "aborted" {
			n++
		}
	}
	return n
}

// fakeResolver is a noop ConflictResolver used to drive the per-file loop into
// the abort branches without depending on MarkerResolver or YAMLMergeResolver.
type fakeResolver struct{}

func (fakeResolver) Resolve(_ context.Context, _ []string) error { return nil }

// TestResolveConflictPathsUnsafePath verifies the AC11 behaviour: a path that
// escapes the repo root (e.g. "../escape.md") is rejected by the
// unsafeConflictPath pre-flight check, the unsafe_path counter increments
// exactly once, the aborted merge outcome is recorded, no file is written
// outside the repo, and no _conflicts/** entry mentions the escape attempt.
//
// This test lives in `package git` (internal) because it constructs *git
// directly and calls the unexported resolveConflictPaths helper with a
// crafted conflictPaths list that a real git merge cannot produce. The
// top-level mocks package cannot be imported here because it would create an
// import cycle (mocks -> pkg/git).
func TestResolveConflictPathsUnsafePath(t *testing.T) {
	ctx := context.Background()
	workDir, err := os.MkdirTemp("", "git-resolve-conflict-paths-*")
	if err != nil {
		t.Fatalf("mkdir workdir: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(workDir) })

	run := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = workDir
		out, e := cmd.CombinedOutput()
		if e != nil {
			t.Fatalf("%s %v: %s", "git", args, string(out))
		}
	}
	run("init", "-q", "-b", "main")
	run("config", "user.email", "test@example.com")
	run("config", "user.name", "Test")
	run("commit", "--allow-empty", "-q", "-m", "init")

	metrics := &unsafeTestMetrics{}
	repo, ok := New(
		workDir, metrics, libtime.NewCurrentDateTime(), "", fakeResolver{},
	).(*git)
	if !ok {
		t.Fatal("New did not return *git")
	}

	err = repo.resolveConflictPaths(ctx, "other", []string{"../escape.md"})
	if err == nil {
		t.Fatal("expected an error, got nil")
	}
	if !stderrors.Is(err, ErrConflictResolutionFailed) {
		t.Fatalf("expected wrapped ErrConflictResolutionFailed, got: %v", err)
	}

	if got := metrics.unsafePathCount(); got != 1 {
		t.Fatalf("unsafe_path counter must increment exactly once, got %d", got)
	}
	if got := metrics.abortedCount(); got != 1 {
		t.Fatalf("aborted outcome must be recorded exactly once, got %d", got)
	}

	externalPath := filepath.Clean(filepath.Join(workDir, "..", "escape.md"))
	if _, statErr := os.Stat(externalPath); !os.IsNotExist(statErr) {
		t.Fatalf(
			"escape path must not exist on disk outside the repo root (stat err: %v)",
			statErr,
		)
	}
	// Negative-evidence check: _conflicts/ MUST NOT exist after an unsafe-path
	// abort. The validateConflictPathsSafe pre-flight runs BEFORE
	// ensureConflictsDir, so the directory is never created on this path.
	// (Earlier impl used `filepath.Glob("_conflicts/**")` which is silently
	// broken in Go — `**` is not a recursive wildcard there — giving false
	// safety assurance. Stat is the precise check.)
	if _, statErr := os.Stat(filepath.Join(workDir, "_conflicts")); !os.IsNotExist(statErr) {
		t.Fatalf(
			"_conflicts/ must not exist after unsafe-path abort (stat err: %v)",
			statErr,
		)
	}
}

// setupMidMergeFixture creates a temp repo holding a genuine in-progress merge:
// a.md is committed on main and on a diverged `other` branch, and the merge is
// left conflicted (unmerged entry in the index, MERGE_HEAD present). The repo is
// removed via t.Cleanup. Used to prove a code path aborts a real merge rather
// than one asserted only in the abstract.
func setupMidMergeFixture(t *testing.T) string {
	t.Helper()
	workDir, err := os.MkdirTemp("", "git-empty-conflict-abort-*")
	if err != nil {
		t.Fatalf("mkdir workdir: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(workDir) })

	run := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = workDir
		out, e := cmd.CombinedOutput()
		if e != nil {
			t.Fatalf("%s %v: %s", "git", args, string(out))
		}
	}
	write := func(content string) {
		if writeErr := os.WriteFile(
			filepath.Join(workDir, "a.md"), []byte(content), 0o600,
		); writeErr != nil {
			t.Fatalf("write a.md: %v", writeErr)
		}
	}

	run("init", "-q", "-b", "main")
	run("config", "user.email", "test@example.com")
	run("config", "user.name", "Test")
	write("one\n")
	run("add", "--", "a.md")
	run("commit", "-q", "-m", "base")

	run("checkout", "-q", "-b", "other")
	write("two\n")
	run("commit", "-q", "-am", "other change")

	run("checkout", "-q", "main")
	write("three\n")
	run("commit", "-q", "-am", "main change")

	// `git merge` exits non-zero on the conflict, so it runs directly rather
	// than through the failing helper.
	mergeCmd := exec.Command("git", "merge", "--no-edit", "other")
	mergeCmd.Dir = workDir
	if mergeOut, mergeErr := mergeCmd.CombinedOutput(); mergeErr == nil {
		t.Fatalf("expected the merge to conflict, got success: %s", string(mergeOut))
	}
	return workDir
}

// TestResolveConflictMergeEmptyListAborts verifies AC3's third clause: the
// empty-conflict-list branch aborts the in-progress merge before returning, so
// Pull never returns while the repository is mid-merge.
func TestResolveConflictMergeEmptyListAborts(t *testing.T) {
	ctx := context.Background()
	workDir := setupMidMergeFixture(t)

	// Prove the fixture is mid-merge BEFORE the call under test, so the
	// assertion below cannot pass vacuously.
	if _, statErr := os.Stat(filepath.Join(workDir, ".git", "MERGE_HEAD")); statErr != nil {
		t.Fatalf("fixture must be mid-merge before the call under test: %v", statErr)
	}

	metrics := &unsafeTestMetrics{}
	repo, ok := New(
		workDir, metrics, libtime.NewCurrentDateTime(), "", fakeResolver{},
	).(*git)
	if !ok {
		t.Fatal("New did not return *git")
	}

	err := repo.resolveConflictMerge(
		ctx,
		"other",
		[]byte("fatal: refusing to merge unrelated histories\n"),
		stderrors.New("exit status 1"),
	)
	if err == nil {
		t.Fatal("expected an error, got nil")
	}

	if _, statErr := os.Stat(filepath.Join(workDir, ".git", "MERGE_HEAD")); !os.IsNotExist(
		statErr,
	) {
		t.Fatalf("the empty-conflict-list branch must abort the merge (stat err: %v)", statErr)
	}

	statusCmd := exec.Command("git", "status", "--porcelain")
	statusCmd.Dir = workDir
	statusOut, statusErr := statusCmd.CombinedOutput()
	if statusErr != nil {
		t.Fatalf("git status --porcelain: %s", string(statusOut))
	}
	if got := strings.TrimSpace(string(statusOut)); got != "" {
		t.Fatalf("the worktree must be clean after the abort, got: %q", got)
	}

	if got := metrics.abortedCount(); got != 1 {
		t.Fatalf(
			"the empty-conflict-list branch must record the aborted outcome once, got %d",
			got,
		)
	}
}

// TestParseMergeConflictPaths covers both conflict forms git emits on a failed
// merge: the content form ("Merge conflict in <path>") and the modify/delete form
// ("CONFLICT (modify/delete): <path> deleted in <ref> and modified in <ref>"),
// where either ref order may appear. Paths may contain spaces, so the parser must
// never split on whitespace.
func TestParseMergeConflictPaths(t *testing.T) {
	const incidentPath = "25 Tasks/The Parity Harness Compares Generated UUIDs and Timestamps Raw.md"
	const drainPath = "_conflicts/25 Tasks/Prev A.1791388434.md"
	cases := []struct {
		name  string
		input string
		want  []string
	}{
		{
			name:  "verbatim incident modify/delete line",
			input: "CONFLICT (modify/delete): " + incidentPath + " deleted in HEAD and modified in origin/master.  Version origin/master of " + incidentPath + " left in tree.\n",
			want:  []string{incidentPath},
		},
		{
			name:  "swapped ref order on a _conflicts path",
			input: "CONFLICT (modify/delete): " + drainPath + " deleted in origin/main and modified in HEAD.  Version HEAD of " + drainPath + " left in tree.\n",
			want:  []string{drainPath},
		},
		{
			name:  "content form is unchanged",
			input: "CONFLICT (content): Merge conflict in a.md\n",
			want:  []string{"a.md"},
		},
		{
			name:  "no conflict line yields nothing",
			input: "fatal: refusing to merge unrelated histories\n",
			want:  []string{},
		},
		{
			name: "content and modify/delete lines both extracted, duplicates collapse",
			input: "CONFLICT (content): Merge conflict in a.md\n" +
				"CONFLICT (modify/delete): " + incidentPath + " deleted in HEAD and modified in origin/master.  Version origin/master of " + incidentPath + " left in tree.\n" +
				"CONFLICT (content): Merge conflict in a.md\n",
			want: []string{"a.md", incidentPath},
		},
		{
			name:  "modify/delete line without a ref marker yields nothing",
			input: "CONFLICT (modify/delete): broken line with no ref phrase\n",
			want:  []string{},
		},
	}
	for _, tc := range cases {
		got := parseMergeConflictPaths(tc.input)
		if len(got) != len(tc.want) {
			t.Fatalf(
				"%s: got %v (len %d), want %v (len %d)",
				tc.name,
				got,
				len(got),
				tc.want,
				len(tc.want),
			)
		}
		for i := range tc.want {
			if got[i] != tc.want[i] {
				t.Fatalf("%s: element %d = %q, want %q", tc.name, i, got[i], tc.want[i])
			}
		}
	}
}

// TestUnsafeConflictPathEdges covers the empty-path and absolute-path
// short-circuit branches of unsafeConflictPath that the integration test
// (which only exercises "../escape.md") does not reach.
func TestUnsafeConflictPathEdges(t *testing.T) {
	repoRoot := "/tmp/some-repo"
	cases := []struct {
		name       string
		path       string
		wantUnsafe bool
		wantReason string
	}{
		{"empty path", "", true, "empty path"},
		{"absolute path", "/etc/passwd", true, "absolute path"},
		{"clean relative path stays safe", "tasks/foo.md", false, ""},
		{"nested clean path stays safe", "a/b/c.md", false, ""},
	}
	for _, tc := range cases {
		gotUnsafe, gotReason := unsafeConflictPath(repoRoot, tc.path)
		if gotUnsafe != tc.wantUnsafe {
			t.Errorf("%s: unsafe = %v, want %v", tc.name, gotUnsafe, tc.wantUnsafe)
		}
		if gotReason != tc.wantReason {
			t.Errorf("%s: reason = %q, want %q", tc.name, gotReason, tc.wantReason)
		}
	}
}

// TestQuarantineDestPath covers the .md vs non-.md split, the root-dir vs
// nested-dir paths, and the timestamp-insertion position. Pure function; no
// fixture needed.
func TestQuarantineDestPath(t *testing.T) {
	const ts int64 = 1700000000
	cases := []struct {
		name string
		path string
		want string
	}{
		{
			"md at repo root",
			"note.md",
			filepath.Join("_conflicts", "note.1700000000.md"),
		},
		{
			"md in nested dir",
			"tasks/build/note.md",
			filepath.Join("_conflicts", "tasks/build", "note.1700000000.md"),
		},
		{
			"non-md at repo root",
			"foo.bin",
			filepath.Join("_conflicts", "foo.bin.1700000000.quarantined"),
		},
		{
			"non-md in nested dir",
			"a/b/foo.bin",
			filepath.Join("_conflicts", "a/b", "foo.bin.1700000000.quarantined"),
		},
		{
			"extensionless at repo root",
			"README",
			filepath.Join("_conflicts", "README.1700000000.quarantined"),
		},
		{
			"md already under _conflicts at repo root",
			"_conflicts/note.md",
			filepath.Join("_conflicts", "note.1700000000.md"),
		},
		{
			"md already under _conflicts in nested dir",
			"_conflicts/tasks/build/note.md",
			filepath.Join("_conflicts", "tasks/build", "note.1700000000.md"),
		},
		{
			"doubly nested md collapses to one level",
			"_conflicts/_conflicts/note.md",
			filepath.Join("_conflicts", "note.1700000000.md"),
		},
		{
			"non-md already under _conflicts",
			"_conflicts/foo.bin",
			filepath.Join("_conflicts", "foo.bin.1700000000.quarantined"),
		},
	}
	for _, tc := range cases {
		got := quarantineDestPath(tc.path, ts)
		if got != tc.want {
			t.Errorf("%s: quarantineDestPath(%q) = %q, want %q", tc.name, tc.path, got, tc.want)
		}
	}
}

// TestQuarantineDestPathSingleConflictsSegment asserts the spec's destination
// contract: whatever the input, the destination carries exactly one "_conflicts/"
// segment. Both a nested input and an ordinary input are checked, so the
// normalization is total rather than special-cased.
func TestQuarantineDestPathSingleConflictsSegment(t *testing.T) {
	const ts int64 = 1700000000
	for _, path := range []string{"_conflicts/dir/b.md", "dir/b.md", "_conflicts/_conflicts/b.md"} {
		got := quarantineDestPath(path, ts)
		if n := strings.Count(got, "_conflicts/"); n != 1 {
			t.Errorf(
				"quarantineDestPath(%q) = %q carries %d \"_conflicts/\" segments, want 1",
				path, got, n,
			)
		}
	}
}

// TestIsUnderConflictsDir covers the prefix rule that decides whether a conflicted
// path is already quarantined. The "_conflicts-archive/a.md" case pins the
// boundary: only the exact "_conflicts" directory and its children count.
func TestIsUnderConflictsDir(t *testing.T) {
	cases := []struct {
		name string
		path string
		want bool
	}{
		{"ordinary path", "notes/a.md", false},
		{"sibling dir with the same prefix", "_conflicts-archive/a.md", false},
		{"nested path at the root", "_conflicts/a.md", true},
		{"nested path in a subdir", "_conflicts/25 Tasks/Prev A.md", true},
		{"bare _conflicts", "_conflicts", true},
	}
	for _, tc := range cases {
		if got := isUnderConflictsDir(tc.path); got != tc.want {
			t.Errorf("%s: isUnderConflictsDir(%q) = %v, want %v", tc.name, tc.path, got, tc.want)
		}
	}
}

// TestSkipQuarantinedPathFailure verifies the failure branch of
// skipQuarantinedPath: when `git checkout --ours` fails (the path does not
// exist in the index), the helper reports false, records no nested_source
// event and records no merge outcome. Leaving the index entry unmerged is what
// makes a later commit refuse rather than silently drop the conflict.
func TestSkipQuarantinedPathFailure(t *testing.T) {
	ctx := context.Background()
	workDir, err := os.MkdirTemp("", "git-skip-quarantined-*")
	if err != nil {
		t.Fatalf("mkdir workdir: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(workDir) })

	run := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = workDir
		out, e := cmd.CombinedOutput()
		if e != nil {
			t.Fatalf("%s %v: %s", "git", args, string(out))
		}
	}
	run("init", "-q", "-b", "main")
	run("config", "user.email", "test@example.com")
	run("config", "user.name", "Test")
	run("commit", "--allow-empty", "-q", "-m", "init")

	metrics := &unsafeTestMetrics{}
	repo, ok := New(
		workDir, metrics, libtime.NewCurrentDateTime(), "", fakeResolver{},
	).(*git)
	if !ok {
		t.Fatal("New did not return *git")
	}

	if repo.skipQuarantinedPath(ctx, "missing.md") {
		t.Fatal("skipQuarantinedPath must return false when checkout --ours fails")
	}
	if got := metrics.nestedCount(); got != 0 {
		t.Fatalf("a failed skip must not record nested_source, got %d", got)
	}
	if got := len(metrics.incMergeOutcomeCalls); got != 0 {
		t.Fatalf("a failed skip must not record a merge outcome, got %d", got)
	}
}

// failingResolver always returns an error, driving the per-file loop into the
// quarantine branch (which then also fails because the path does not exist on
// disk). Used by TestResolveConflictPathsAllFailAbort.
type failingResolver struct{}

func (failingResolver) Resolve(_ context.Context, _ []string) error {
	return stderrors.New("resolver intentionally fails")
}

// TestResolveConflictPathsAllFailAbort verifies the pathological "every path
// fails BOTH resolve and quarantine" branch — the function aborts the merge
// and returns wrapped ErrConflictResolutionFailed.
//
// All paths are safe (no unsafe-path) AND non-existent on disk (so
// quarantineOne's os.ReadFile fails for each), giving the all-fail abort.
func TestResolveConflictPathsAllFailAbort(t *testing.T) {
	ctx := context.Background()
	workDir, err := os.MkdirTemp("", "git-allfail-abort-*")
	if err != nil {
		t.Fatalf("mkdir workdir: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(workDir) })

	run := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = workDir
		out, e := cmd.CombinedOutput()
		if e != nil {
			t.Fatalf("%s %v: %s", "git", args, string(out))
		}
	}
	run("init", "-q", "-b", "main")
	run("config", "user.email", "test@example.com")
	run("config", "user.name", "Test")
	run("commit", "--allow-empty", "-q", "-m", "init")

	metrics := &unsafeTestMetrics{}
	repo, ok := New(
		workDir, metrics, libtime.NewCurrentDateTime(), "", failingResolver{},
	).(*git)
	if !ok {
		t.Fatal("New did not return *git")
	}

	err = repo.resolveConflictPaths(ctx, "other", []string{"missing-a.md", "missing-b.md"})
	if err == nil {
		t.Fatal("expected an error, got nil")
	}
	if !stderrors.Is(err, ErrConflictResolutionFailed) {
		t.Fatalf("expected wrapped ErrConflictResolutionFailed, got: %v", err)
	}
	if got := metrics.abortedCount(); got != 1 {
		t.Fatalf("aborted outcome must be recorded exactly once, got %d", got)
	}
	if got := metrics.quarantineIOCount(); got != 2 {
		t.Fatalf(
			"quarantine_io_failed must increment once per failed path (got %d, want 2)",
			got,
		)
	}

	// Defense-in-depth: _conflicts/ was created by ensureConflictsDir (the
	// paths passed pre-flight) but no quarantine succeeded, so the directory
	// must be empty after the abort.
	conflictsEntries, _ := os.ReadDir(filepath.Join(workDir, "_conflicts"))
	if len(conflictsEntries) != 0 {
		names := make([]string, 0, len(conflictsEntries))
		for _, e := range conflictsEntries {
			names = append(names, e.Name())
		}
		t.Fatalf(
			"_conflicts/ must be empty after all-fail abort; got: %v",
			names,
		)
	}
}

// TestQuarantineOneGitRmFails verifies the git-rm-failure branch of
// quarantineOne increments the quarantine_io_failed counter and returns
// false. Fixture: file exists on disk (so os.ReadFile succeeds) but is NOT
// tracked by git (so `git rm` fails with "pathspec did not match").
func TestQuarantineOneGitRmFails(t *testing.T) {
	ctx := context.Background()
	workDir, err := os.MkdirTemp("", "git-quarantineone-rmfail-*")
	if err != nil {
		t.Fatalf("mkdir workdir: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(workDir) })

	run := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = workDir
		out, e := cmd.CombinedOutput()
		if e != nil {
			t.Fatalf("%s %v: %s", "git", args, string(out))
		}
	}
	run("init", "-q", "-b", "main")
	run("config", "user.email", "test@example.com")
	run("config", "user.name", "Test")
	run("commit", "--allow-empty", "-q", "-m", "init")

	// File on disk but unstaged -> ReadFile OK, `git rm` fails.
	untracked := filepath.Join(workDir, "untracked.md")
	if writeErr := os.WriteFile(untracked, []byte("---\nbody\n---\n"), 0o600); writeErr != nil {
		t.Fatalf("write untracked: %v", writeErr)
	}

	metrics := &unsafeTestMetrics{}
	repo, ok := New(
		workDir, metrics, libtime.NewCurrentDateTime(), "", fakeResolver{},
	).(*git)
	if !ok {
		t.Fatal("New did not return *git")
	}

	got := repo.quarantineOne(ctx, "untracked.md", 1700000000, pkgmetrics.QuarantineCauseOther)
	if got {
		t.Fatal("quarantineOne must return false when git rm fails")
	}
	if c := metrics.quarantineIOCount(); c != 1 {
		t.Fatalf("quarantine_io_failed must increment exactly once, got %d", c)
	}
}

// TestQuarantineOneSourceMissing verifies the quarantine_io_failed counter
// fires when os.ReadFile cannot read the source file (e.g. source already
// removed mid-merge). The per-file loop continues; this test calls
// quarantineOne directly to isolate the failure branch.
func TestQuarantineOneSourceMissing(t *testing.T) {
	ctx := context.Background()
	workDir, err := os.MkdirTemp("", "git-quarantineone-missing-*")
	if err != nil {
		t.Fatalf("mkdir workdir: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(workDir) })

	metrics := &unsafeTestMetrics{}
	repo, ok := New(
		workDir, metrics, libtime.NewCurrentDateTime(), "", fakeResolver{},
	).(*git)
	if !ok {
		t.Fatal("New did not return *git")
	}

	// Source file deliberately absent — os.ReadFile inside quarantineOne fails.
	got := repo.quarantineOne(ctx, "missing.md", 1700000000, pkgmetrics.QuarantineCauseOther)
	if got {
		t.Fatal("quarantineOne must return false when source file is missing")
	}
	if c := metrics.quarantineIOCount(); c != 1 {
		t.Fatalf("quarantine_io_failed must increment exactly once, got %d", c)
	}
}

// TestQuarantineOneRecordsCause verifies that a successful quarantine records
// the passed cause on the companion counter, once, alongside IncQuarantinedFiles.
func TestQuarantineOneRecordsCause(t *testing.T) {
	ctx := context.Background()
	workDir := setupMidMergeFixture(t)

	metricsRecorder := &unsafeTestMetrics{}
	repo, ok := New(
		workDir, metricsRecorder, libtime.NewCurrentDateTime(), "", fakeResolver{},
	).(*git)
	if !ok {
		t.Fatal("New did not return *git")
	}

	if !repo.quarantineOne(ctx, "a.md", 1700000000, pkgmetrics.QuarantineCauseBreak) {
		t.Fatal("quarantineOne must succeed on a genuine mid-merge conflict")
	}
	if got := metricsRecorder.quarantineCauseCount(); got != 1 {
		t.Fatalf("IncQuarantineCause must be called exactly once, got %d", got)
	}
	if got := metricsRecorder.quarantineCauseAt(0); got != pkgmetrics.QuarantineCauseBreak {
		t.Fatalf("quarantine cause = %q, want %q", got, pkgmetrics.QuarantineCauseBreak)
	}
}

// errResolver returns a fixed error from Resolve, so resolveEachPath can be
// driven into the quarantine branch with a tagged or untagged error.
type errResolver struct{ err error }

func (r errResolver) Resolve(_ context.Context, _ []string) error { return r.err }

// TestResolveEachPathReadsQuarantineCause verifies that resolveEachPath reads
// the cause tag from a resolver error before quarantining: a tagged error yields
// its cause, an untagged error yields "other".
func TestResolveEachPathReadsQuarantineCause(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want pkgmetrics.QuarantineCause
	}{
		{
			name: "tagged break error",
			err: withQuarantineCause(
				liberrors.New(context.Background(), "fallback failed"),
				pkgmetrics.QuarantineCauseBreak,
			),
			want: pkgmetrics.QuarantineCauseBreak,
		},
		{
			name: "untagged error",
			err:  stderrors.New("fallback failed"),
			want: pkgmetrics.QuarantineCauseOther,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			workDir := setupMidMergeFixture(t)

			metricsRecorder := &unsafeTestMetrics{}
			repo, ok := New(
				workDir,
				metricsRecorder,
				libtime.NewCurrentDateTime(),
				"",
				errResolver{err: tc.err},
			).(*git)
			if !ok {
				t.Fatal("New did not return *git")
			}

			resolved, quarantined := repo.resolveEachPath(ctx, []string{"a.md"}, nil, 1700000000)
			if len(resolved) != 0 || len(quarantined) != 1 {
				t.Fatalf(
					"resolveEachPath = (resolved=%v, quarantined=%v), want one quarantined path",
					resolved,
					quarantined,
				)
			}
			if got := metricsRecorder.quarantineCauseCount(); got != 1 {
				t.Fatalf("IncQuarantineCause must be called exactly once, got %d", got)
			}
			if got := metricsRecorder.quarantineCauseAt(0); got != tc.want {
				t.Fatalf("quarantine cause = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestResolveModifyDeleteTheirsDeleted pins the drain arm of resolveModifyDelete
// (spec 015 Desired Behavior 4) and its two fall-through edges:
//
//   - a theirs-deleted path OUTSIDE _conflicts/ is not this arm's business and
//     must fall through to the configured resolver (returns false);
//   - a theirs-deleted path under _conflicts/ is accepted by removing it from
//     the index and working tree (returns true);
//   - when that removal fails (the path is not in the index), the arm reports
//     false so the caller falls through to the resolver and the quarantine
//     fallback rather than wedging the pull.
//
// The integration-level drain and refusal shapes live in git_test.go; this test
// covers the branch edges a real merge cannot produce deterministically.
func TestResolveModifyDeleteTheirsDeleted(t *testing.T) {
	ctx := context.Background()
	workDir, err := os.MkdirTemp("", "git-resolve-modify-delete-*")
	if err != nil {
		t.Fatalf("mkdir workdir: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(workDir) })

	run := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = workDir
		out, e := cmd.CombinedOutput()
		if e != nil {
			t.Fatalf("%s %v: %s", "git", args, string(out))
		}
	}
	run("init", "-q", "-b", "main")
	run("config", "user.email", "test@example.com")
	run("config", "user.name", "Test")

	if mkErr := os.MkdirAll(filepath.Join(workDir, "_conflicts"), 0o750); mkErr != nil {
		t.Fatalf("mkdir _conflicts: %v", mkErr)
	}
	tracked := filepath.Join(workDir, "_conflicts", "tracked.md")
	if wErr := os.WriteFile(tracked, []byte("drained\n"), 0o644); wErr != nil {
		t.Fatalf("write tracked path: %v", wErr)
	}
	run("add", "--", "_conflicts/tracked.md")
	run("commit", "-q", "-m", "seed")

	repo, ok := New(
		workDir, &unsafeTestMetrics{}, libtime.NewCurrentDateTime(), "", fakeResolver{},
	).(*git)
	if !ok {
		t.Fatal("New did not return *git")
	}

	// Outside _conflicts/: not a drain, fall through to the resolver.
	if repo.resolveModifyDelete(ctx, "notes/plain.md", conflictKindTheirsDeleted) {
		t.Error("a theirs-deleted path outside _conflicts/ must not be resolved here")
	}

	// Under _conflicts/ with the path present: the deletion is accepted.
	if !repo.resolveModifyDelete(ctx, "_conflicts/tracked.md", conflictKindTheirsDeleted) {
		t.Error("a theirs-deleted path under _conflicts/ must be accepted")
	}
	if _, statErr := os.Stat(tracked); !os.IsNotExist(statErr) {
		t.Errorf("the accepted drain must remove the path, stat err = %v", statErr)
	}

	// Under _conflicts/ but absent from the index: git rm fails, so the arm
	// reports false and the caller keeps the ordinary fallback.
	if repo.resolveModifyDelete(ctx, "_conflicts/ghost.md", conflictKindTheirsDeleted) {
		t.Error("a failing git rm must fall through, not report resolution")
	}
}

// TestLinesSubMultiset pins the additive-only predicate: base is a sub-multiset of
// ours (every base line present at least as many times), ordering ignored, so a
// dropped duplicate line is not counted as present.
func TestLinesSubMultiset(t *testing.T) {
	cases := []struct {
		name string
		base string
		ours string
		want bool
	}{
		{"identical", "a\nb\n", "a\nb\n", true},
		{"additive", "a\nb\n", "a\nb\nc\n", true},
		{"reordered", "a\nb\nc\n", "c\na\nb\n", true},
		{"dropped line", "a\nb\nc\n", "a\nc\n", false},
		{"dropped duplicate", "a\na\nb\n", "a\nb\nc\nd\n", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := linesSubMultiset(tc.base, tc.ours); got != tc.want {
				t.Errorf("linesSubMultiset(%q, %q) = %v, want %v", tc.base, tc.ours, got, tc.want)
			}
		})
	}
}

// TestResolveModifyDeleteAdditiveSurvivingSide proves the additive modify/delete
// arm: a theirs-deleted path outside _conflicts/ whose merge-base version is a
// sub-multiset of the survivor is kept (returns true, survivor intact), while a
// lossy or duplicate-dropping edit falls through (returns false, quarantined by
// the caller).
func TestResolveModifyDeleteAdditiveSurvivingSide(t *testing.T) {
	cases := []struct {
		name    string
		base    string
		ours    string
		wantRes bool
		wantSur string
	}{
		{
			"additive",
			"line one\nline two\n",
			"line one\nline two\nline three\n",
			true,
			"line one\nline two\nline three\n",
		},
		{"lossy", "line one\nline two\nline three\n", "line one\nline three\n", false, ""},
		{"dropped duplicate", "a\na\nb\n", "a\nb\nc\nd\n", false, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			workDir, repo := setupModifyDeleteConflict(t, tc.base, tc.ours)
			if got := repo.resolveModifyDelete(context.Background(), "f.md", conflictKindTheirsDeleted); got != tc.wantRes {
				t.Fatalf("resolveModifyDelete = %v, want %v", got, tc.wantRes)
			}
			if tc.wantRes {
				content, rErr := os.ReadFile(filepath.Join(workDir, "f.md"))
				if rErr != nil {
					t.Fatalf("read survivor: %v", rErr)
				}
				if string(content) != tc.wantSur {
					t.Errorf("survivor = %q, want %q", string(content), tc.wantSur)
				}
			}
		})
	}
}

// setupModifyDeleteConflict builds a repo with a modify/delete conflict on f.md:
// theirs deletes the path, main modifies it to ours. Returns the work dir and the
// internal git handle.
func setupModifyDeleteConflict(t *testing.T, base, ours string) (string, *git) {
	t.Helper()
	workDir := t.TempDir()
	run := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = workDir
		if out, e := cmd.CombinedOutput(); e != nil {
			t.Fatalf("git %v: %s", args, string(out))
		}
	}
	run("init", "-q", "-b", "main")
	run("config", "user.email", "test@example.com")
	run("config", "user.name", "Test")
	if wErr := os.WriteFile(filepath.Join(workDir, "f.md"), []byte(base), 0o644); wErr != nil {
		t.Fatalf("write base: %v", wErr)
	}
	run("add", "--", "f.md")
	run("commit", "-q", "-m", "base")
	// theirs deletes the path.
	run("checkout", "-q", "-b", "theirs")
	run("rm", "-q", "--", "f.md")
	run("commit", "-q", "-m", "delete")
	// ours modifies it additively or lossily.
	run("checkout", "-q", "main")
	if wErr := os.WriteFile(filepath.Join(workDir, "f.md"), []byte(ours), 0o644); wErr != nil {
		t.Fatalf("write ours: %v", wErr)
	}
	run("commit", "-q", "-am", "modify")
	// Merge theirs: a modify/delete conflict (non-zero exit expected).
	mergeCmd := exec.Command("git", "merge", "theirs")
	mergeCmd.Dir = workDir
	_ = mergeCmd.Run()
	repo, ok := New(workDir, &unsafeTestMetrics{}, libtime.NewCurrentDateTime(), "", fakeResolver{}).(*git)
	if !ok {
		t.Fatal("New did not return *git")
	}
	return workDir, repo
}

// TestIsRetryablePushRejection pins the push-rejection classifier against the
// git output shapes it must tell apart: a lost push race is retryable, while an
// auth failure, a remote hook refusal, or a success is terminal.
func TestIsRetryablePushRejection(t *testing.T) {
	cases := []struct {
		name   string
		output string
		want   bool
	}{
		{
			name:   "fetch first",
			output: "To /tmp/remote.git\n ! [rejected]        main -> main (fetch first)\nerror: failed to push some refs\n",
			want:   true,
		},
		{
			name:   "non-fast-forward",
			output: "To /tmp/remote.git\n ! [rejected]        main -> main (non-fast-forward)\n",
			want:   true,
		},
		{
			name:   "protected branch hook declined",
			output: "remote: error: GH006: Protected branch update failed\n ! [remote rejected] main -> main (protected branch hook declined)\n",
			want:   false,
		},
		{
			name:   "auth failure",
			output: "fatal: Authentication failed for 'https://example.com/repo.git/'\n",
			want:   false,
		},
		{
			name:   "success",
			output: "Everything up-to-date\n",
			want:   false,
		},
		{
			name:   "rejected without a race reason",
			output: " ! [rejected]        main -> main (stale info)\n",
			want:   false,
		},
		{
			name: "receive-pack ref update race",
			output: "remote: error: cannot lock ref 'refs/heads/main': is at 44c3934 but expected f5f0052\n" +
				" ! [remote rejected] main -> main (incorrect old value provided)\n" +
				"error: failed to push some refs\n",
			want: true,
		},
		{
			name: "receive-pack ref update race without the cannot-lock line (git 2.52)",
			output: " ! [remote rejected] main -> main (incorrect old value provided)\n" +
				"error: failed to push some refs\n",
			want: true,
		},
		{
			name: "hook decline mentioning incorrect old value",
			output: "remote: incorrect old value provided\n" +
				" ! [remote rejected] main -> main (pre-receive hook declined)\n",
			want: false,
		},
	}
	for _, tc := range cases {
		if got := isRetryablePushRejection(tc.output); got != tc.want {
			t.Errorf("%s: isRetryablePushRejection() = %v, want %v", tc.name, got, tc.want)
		}
	}
}
