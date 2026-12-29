// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package git_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	libtime "github.com/bborbe/time"

	"github.com/bborbe/git-rest/mocks"
	"github.com/bborbe/git-rest/pkg/git"
)

// lockReleaseRaceFixture builds the divergence of a remote lock release and a
// local ordinary update: the seed commit carries base, the work clone commits
// ours on top of it, and the other clone pushes theirs to origin/main. Dates
// set GIT_AUTHOR_DATE and GIT_COMMITTER_DATE (RFC3339) so the merge-parent
// timestamp rule is deterministic.
func lockReleaseRaceFixture(
	t *testing.T,
	base, ours, theirs, taskRel, oursDate, theirsDate string,
) (bare, work string) {
	t.Helper()
	root := t.TempDir()
	bare = filepath.Join(root, "origin.git")
	mustGit(t, root, "init", "--bare", "--initial-branch=main", bare)

	seed := filepath.Join(root, "seed")
	mustGit(t, root, "init", "-q", "-b", "main", seed)
	mustGit(t, seed, "config", "user.email", "test@example.com")
	mustGit(t, seed, "config", "user.name", "Test")
	if err := os.MkdirAll(filepath.Dir(filepath.Join(seed, taskRel)), 0o750); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(seed, taskRel), []byte(base), 0o600); err != nil {
		t.Fatalf("write base: %v", err)
	}
	mustGit(t, seed, "add", "--", taskRel)
	mustGit(t, seed, "commit", "-q", "-m", "create")
	mustGit(t, seed, "remote", "add", "origin", bare)
	mustGit(t, seed, "push", "origin", "main")
	mustGit(t, bare, "symbolic-ref", "HEAD", "refs/heads/main")

	work = filepath.Join(root, "work")
	other := filepath.Join(root, "other")
	mustGit(t, root, "clone", bare, work)
	mustGit(t, root, "clone", bare, other)
	for _, dir := range []string{work, other} {
		mustGit(t, dir, "config", "user.email", "test@example.com")
		mustGit(t, dir, "config", "user.name", "Test")
	}

	if err := os.WriteFile(filepath.Join(work, taskRel), []byte(ours), 0o600); err != nil {
		t.Fatalf("write ours: %v", err)
	}
	mustGitDate(t, work, oursDate, "add", "--", taskRel)
	mustGitDate(t, work, oursDate, "commit", "-q", "-m", "git-rest: update "+taskRel)

	if err := os.WriteFile(filepath.Join(other, taskRel), []byte(theirs), 0o600); err != nil {
		t.Fatalf("write theirs: %v", err)
	}
	mustGitDate(t, other, theirsDate, "add", "--", taskRel)
	mustGitDate(t, other, theirsDate, "commit", "-q", "-m", "git-rest: release "+taskRel)
	mustGit(t, other, "push", "origin", "main")
	return bare, work
}

// mustGitDate runs git in dir with GIT_AUTHOR_DATE and GIT_COMMITTER_DATE set.
func mustGitDate(t *testing.T, dir, date string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(
		os.Environ(),
		"GIT_AUTHOR_DATE="+date,
		"GIT_COMMITTER_DATE="+date,
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s: %v: %s", args, dir, err, out)
	}
}

// pullWithRealResolver drives Pull through the real YAML resolver with the
// lock path enabled.
func pullWithRealResolver(t *testing.T, work string) error {
	t.Helper()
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
	return client.Pull(context.Background())
}

// assertNoQuarantine fails when the pushed merge left a copy under _conflicts/.
func assertNoQuarantine(t *testing.T, bare string) {
	t.Helper()
	tree := mustGit(t, bare, "ls-tree", "-r", "--name-only", "refs/heads/main")
	if strings.Contains(tree, "_conflicts/") {
		t.Fatalf("quarantine copy left on origin/main:\n%s", tree)
	}
}

// TestLockReleaseConflictResolves replays the c02c2668231 conflict
// (2026-12-28): the merge base carries the lock block, the remote release
// removes it, and the local update keeps it while changing last_result_status
// and adding previous_assignee and current_job. Pre-fix the scalar resolver
// declines on the ours-only lock_* keys that the base carries; post-fix the
// region merges and the remote lock state (none) is applied verbatim.
func TestLockReleaseConflictResolves(t *testing.T) {
	const taskRel = "tasks/Release bborbe-attention-controller 9d893ca.md"
	base := "---\nassignee: github-releaser-agent\nphase: ai_review\nstatus: in_progress\n" +
		"lock_cluster: \"nukeprod\"\n" +
		"lock_job: \"github-releaser-agent-bb8b8f67-20261228132337\"\n" +
		"lock_id: \"c19c3cdf-7775-45c6-a19f-85d71f3083f7\"\n" +
		"lock_valid_until: \"2026-12-28T13:55:37Z\"\n" +
		"lock_keys: [\"task/bb8b8f67-d35d-5021-a3a5-6c3b9b5b5009\"]\n" +
		"last_result_status: done\n---\n# Release\n"
	theirs := "---\nassignee: github-releaser-agent\nphase: ai_review\nstatus: in_progress\n" +
		"last_result_status: done\n---\n# Release\n"
	ours := "---\nassignee: \"\"\nphase: ai_review\nstatus: in_progress\n" +
		"lock_cluster: \"nukeprod\"\n" +
		"lock_job: \"github-releaser-agent-bb8b8f67-20261228132337\"\n" +
		"lock_id: \"c19c3cdf-7775-45c6-a19f-85d71f3083f7\"\n" +
		"lock_valid_until: \"2026-12-28T13:55:37Z\"\n" +
		"lock_keys: [\"task/bb8b8f67-d35d-5021-a3a5-6c3b9b5b5009\"]\n" +
		"last_result_status: needs_input\n" +
		"previous_assignee: github-releaser-agent\n" +
		"current_job: \"\"\n---\n# Release\n"

	bare, work := lockReleaseRaceFixture(
		t, base, ours, theirs, taskRel,
		"2026-12-28T13:45:25Z", "2026-12-28T13:45:02Z",
	)
	if err := pullWithRealResolver(t, work); err != nil {
		t.Fatalf("Pull: %v", err)
	}
	assertNoQuarantine(t, bare)
	remote := mustGit(t, bare, "show", "refs/heads/main:"+taskRel)
	if strings.Contains(remote, "lock_") {
		t.Fatalf("released lock fields survived the merge:\n%s", remote)
	}
	if !strings.Contains(remote, "last_result_status: needs_input") {
		t.Fatalf("newer local last_result_status lost:\n%s", remote)
	}
	if !strings.Contains(remote, "current_job: \"\"") {
		t.Fatalf("local current_job lost:\n%s", remote)
	}
}

// TestLockReleaseEmptySideConflictResolves replays the 23ab2b39dfb conflict
// (2026-12-28): the merge base carries the lock block only, the remote release
// removes the whole block (empty theirs side), and the local update adds
// current_job. Pre-fix parseScalarSide declines on the empty side; post-fix
// the region merges, keeps the addition and applies the remote lock state.
func TestLockReleaseEmptySideConflictResolves(t *testing.T) {
	const taskRel = "tasks/PR Review github - bborbe-trading - 9 - e0881b45 - fix.md"
	base := "---\nassignee: pr-reviewer-agent\nphase: done\nstatus: completed\n" +
		"last_result_status: done\n" +
		"lock_cluster: \"nukeprod\"\n" +
		"lock_job: \"pr-reviewer-agent-39062abb-20261228155735\"\n" +
		"lock_id: \"589a6f63-736f-443c-af8b-052e8330995b\"\n" +
		"lock_valid_until: \"2026-12-28T16:29:35Z\"\n" +
		"lock_keys: [\"task/39062abb-4079-5246-b955-75658d3cae30\", \"pr/o/r/9\"]\n" +
		"---\n# PR Review\n"
	theirs := "---\nassignee: pr-reviewer-agent\nphase: done\nstatus: completed\n" +
		"last_result_status: done\n" +
		"---\n# PR Review\n"
	ours := "---\nassignee: pr-reviewer-agent\nphase: done\nstatus: completed\n" +
		"last_result_status: done\n" +
		"lock_cluster: \"nukeprod\"\n" +
		"lock_job: \"pr-reviewer-agent-39062abb-20261228155735\"\n" +
		"lock_id: \"589a6f63-736f-443c-af8b-052e8330995b\"\n" +
		"lock_valid_until: \"2026-12-28T16:29:35Z\"\n" +
		"lock_keys: [\"task/39062abb-4079-5246-b955-75658d3cae30\", \"pr/o/r/9\"]\n" +
		"current_job: \"\"\n---\n# PR Review\n"

	bare, work := lockReleaseRaceFixture(
		t, base, ours, theirs, taskRel,
		"2026-12-28T16:03:30Z", "2026-12-28T16:03:10Z",
	)
	if err := pullWithRealResolver(t, work); err != nil {
		t.Fatalf("Pull: %v", err)
	}
	assertNoQuarantine(t, bare)
	remote := mustGit(t, bare, "show", "refs/heads/main:"+taskRel)
	if strings.Contains(remote, "lock_") {
		t.Fatalf("released lock fields survived the merge:\n%s", remote)
	}
	if !strings.Contains(remote, "current_job: \"\"") {
		t.Fatalf("local current_job lost:\n%s", remote)
	}
}

// TestLiveRemoteLockSurvivesReleaseConflict proves a lock still valid on the
// remote side is never dropped: the remote took the lock while the local clone
// updated the field below it, and the merge must keep the remote lock fields
// verbatim.
func TestLiveRemoteLockSurvivesReleaseConflict(t *testing.T) {
	const taskRel = "tasks/PR Review github - bborbe-trading - 9 - e0881b45 - fix.md"
	base := "---\ntitle: PR Review\nlast_result_status: done\n---\n# PR Review\n"
	theirs := "---\ntitle: PR Review\n" +
		"lock_cluster: \"nukeprod\"\n" +
		"lock_job: \"pr-reviewer-agent-39062abb-20261228155735\"\n" +
		"lock_id: \"589a6f63-736f-443c-af8b-052e8330995b\"\n" +
		"lock_valid_until: \"2026-12-28T16:29:35Z\"\n" +
		"lock_keys: [\"task/39062abb-4079-5246-b955-75658d3cae30\", \"pr/o/r/9\"]\n" +
		"last_result_status: done\n---\n# PR Review\n"
	ours := "---\ntitle: PR Review\nlast_result_status: needs_input\n---\n# PR Review\n"

	bare, work := lockReleaseRaceFixture(
		t, base, ours, theirs, taskRel,
		"2026-12-28T15:55:00Z", "2026-12-28T15:50:00Z",
	)
	if err := pullWithRealResolver(t, work); err != nil {
		t.Fatalf("Pull: %v", err)
	}
	assertNoQuarantine(t, bare)
	remote := mustGit(t, bare, "show", "refs/heads/main:"+taskRel)
	fields, _, parseErr := git.ParseLockFieldsForTest([]byte(remote))
	if parseErr != nil {
		t.Fatalf("parse remote task: %v\n%s", parseErr, remote)
	}
	if fields.LockID != "589a6f63-736f-443c-af8b-052e8330995b" {
		t.Fatalf("live lock_id dropped by merge: %q\n%s", fields.LockID, remote)
	}
	if !strings.Contains(remote, `lock_cluster: "nukeprod"`) ||
		!strings.Contains(
			remote,
			`lock_keys: ["task/39062abb-4079-5246-b955-75658d3cae30", "pr/o/r/9"]`,
		) {
		t.Fatalf("remote lock fields not kept verbatim:\n%s", remote)
	}
	if !strings.Contains(remote, "last_result_status: needs_input") {
		t.Fatalf("local last_result_status lost:\n%s", remote)
	}
}

// TestLockReleaseWithDeletedNonLockKeyStillDeclines proves the lock relaxation
// does not weaken the deleted-key rule: when the remote release also deleted a
// non-lock field the merge base carries and the local side still carries it,
// the merge must still decline into quarantine rather than resurrect it.
func TestLockReleaseWithDeletedNonLockKeyStillDeclines(t *testing.T) {
	const taskRel = "tasks/Release bborbe-attention-controller 9d893ca.md"
	base := "---\ntitle: Release\nprevious_assignee: github-releaser-agent\n" +
		"lock_cluster: \"nukeprod\"\n" +
		"lock_job: \"github-releaser-agent-bb8b8f67-20261228132337\"\n" +
		"lock_id: \"c19c3cdf-7775-45c6-a19f-85d71f3083f7\"\n" +
		"lock_valid_until: \"2026-12-28T13:55:37Z\"\n" +
		"lock_keys: [\"task/bb8b8f67-d35d-5021-a3a5-6c3b9b5b5009\"]\n" +
		"last_result_status: done\n---\n# Release\n"
	theirs := "---\ntitle: Release\nlast_result_status: done\n---\n# Release\n"
	ours := "---\ntitle: Release\nprevious_assignee: github-releaser-agent\n" +
		"lock_cluster: \"nukeprod\"\n" +
		"lock_job: \"github-releaser-agent-bb8b8f67-20261228132337\"\n" +
		"lock_id: \"c19c3cdf-7775-45c6-a19f-85d71f3083f7\"\n" +
		"lock_valid_until: \"2026-12-28T13:55:37Z\"\n" +
		"lock_keys: [\"task/bb8b8f67-d35d-5021-a3a5-6c3b9b5b5009\"]\n" +
		"last_result_status: needs_input\n---\n# Release\n"

	bare, work := lockReleaseRaceFixture(
		t, base, ours, theirs, taskRel,
		"2026-12-28T13:45:25Z", "2026-12-28T13:45:02Z",
	)
	if err := pullWithRealResolver(t, work); err != nil {
		t.Fatalf("Pull: %v", err)
	}
	tree := mustGit(t, bare, "ls-tree", "-r", "--name-only", "refs/heads/main")
	if !strings.Contains(tree, "_conflicts/") {
		t.Fatalf("deleted non-lock key was resurrected instead of declining:\n%s", tree)
	}
}

// setupConflictedMergeRepo leaves dir in a real conflicted merge: main carries
// ours, branch theirs carries theirs, both diverged from base.
func setupConflictedMergeRepo(
	t *testing.T, base, ours, theirs, relPath string,
) string {
	t.Helper()
	dir := t.TempDir()
	mustGit(t, dir, "init", "-q", "-b", "main")
	mustGit(t, dir, "config", "user.email", "test@example.com")
	mustGit(t, dir, "config", "user.name", "Test")
	abs := filepath.Join(dir, relPath)
	if err := os.MkdirAll(filepath.Dir(abs), 0o750); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	write := func(content string) {
		if err := os.WriteFile(abs, []byte(content), 0o600); err != nil {
			t.Fatalf("write %s: %v", relPath, err)
		}
	}
	write(base)
	mustGit(t, dir, "add", "--", relPath)
	mustGit(t, dir, "commit", "-q", "-m", "base")
	mustGit(t, dir, "checkout", "-q", "-b", "theirs")
	write(theirs)
	mustGit(t, dir, "add", "--", relPath)
	mustGit(t, dir, "commit", "-q", "-m", "theirs")
	mustGit(t, dir, "checkout", "-q", "main")
	write(ours)
	mustGit(t, dir, "add", "--", relPath)
	mustGit(t, dir, "commit", "-q", "-m", "ours")
	cmd := exec.Command("git", "merge", "--no-edit", "theirs")
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err == nil {
		t.Fatalf("expected a merge conflict, merge succeeded: %s", out)
	}
	return dir
}

// deleteStage3Blob removes the stage-3 (remote) blob object so the resolver's
// remote read fails.
func deleteStage3Blob(t *testing.T, dir, relPath string) {
	t.Helper()
	out := mustGit(t, dir, "ls-files", "--stage", "--", relPath)
	sha := ""
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 3 && fields[2] == "3" {
			sha = fields[1]
		}
	}
	if sha == "" {
		t.Fatalf("no stage 3 entry for %s:\n%s", relPath, out)
	}
	objPath := filepath.Join(dir, ".git", "objects", sha[:2], sha[2:])
	if err := os.Remove(objPath); err != nil {
		t.Fatalf("remove stage-3 blob %s: %v", sha, err)
	}
}

// TestLockConflictUnreadableRemoteFailsClosed proves the fail-closed rule holds
// after the scalar resolver strips the lock entries from the region: with the
// remote read failing and the conflict carrying lock fields, Resolve returns
// ErrConflictResolutionFailed and leaves the file untouched.
func TestLockConflictUnreadableRemoteFailsClosed(t *testing.T) {
	const taskRel = "tasks/Release bborbe-attention-controller 9d893ca.md"
	base := "---\ntitle: Release\nstatus: in_progress\n" +
		"lock_cluster: \"nukeprod\"\n" +
		"lock_id: \"c19c3cdf-7775-45c6-a19f-85d71f3083f7\"\n" +
		"lock_valid_until: \"2026-12-28T13:55:37Z\"\n" +
		"lock_keys: [\"task/bb8b8f67-d35d-5021-a3a5-6c3b9b5b5009\"]\n" +
		"last_result_status: done\n---\n# Release\n"
	theirs := "---\ntitle: Release\nstatus: in_progress\n" +
		"last_result_status: done\n---\n# Release\n"
	ours := "---\ntitle: Release\nstatus: in_progress\n" +
		"lock_cluster: \"nukeprod\"\n" +
		"lock_id: \"c19c3cdf-7775-45c6-a19f-85d71f3083f7\"\n" +
		"lock_valid_until: \"2026-12-28T13:55:37Z\"\n" +
		"lock_keys: [\"task/bb8b8f67-d35d-5021-a3a5-6c3b9b5b5009\"]\n" +
		"last_result_status: needs_input\n---\n# Release\n"

	dir := setupConflictedMergeRepo(t, base, ours, theirs, taskRel)
	deleteStage3Blob(t, dir, taskRel)
	before, err := os.ReadFile(filepath.Join(dir, taskRel))
	if err != nil {
		t.Fatalf("read conflicted file: %v", err)
	}
	resolver := git.NewYAMLMergeResolver(
		dir,
		&mocks.FakeMetrics{},
		git.WithRemoteLockFields(true),
	)
	resolveErr := resolver.Resolve(context.Background(), []string{taskRel})
	if !errors.Is(resolveErr, git.ErrConflictResolutionFailed) {
		t.Fatalf(
			"Resolve with unreadable remote and lock conflict: got %v, want ErrConflictResolutionFailed",
			resolveErr,
		)
	}
	after, err := os.ReadFile(filepath.Join(dir, taskRel))
	if err != nil {
		t.Fatalf("re-read conflicted file: %v", err)
	}
	if string(after) != string(before) {
		t.Fatalf("file changed after failed resolve:\nbefore:\n%s\nafter:\n%s", before, after)
	}
}

// TestLockFreeConflictUnreadableRemoteBehavesAsBefore proves a conflict with no
// lock field keeps the old behaviour when the remote read fails: the merged
// page is returned unchanged and Resolve succeeds.
func TestLockFreeConflictUnreadableRemoteBehavesAsBefore(t *testing.T) {
	const taskRel = "tasks/PR Review github - bborbe-trading - 9 - e0881b45 - fix.md"
	base := "---\ntitle: PR Review\nlast_result_status: running\n---\n# PR Review\n"
	theirs := "---\ntitle: PR Review\nlast_result_status: done\n---\n# PR Review\n"
	ours := "---\ntitle: PR Review\nlast_result_status: needs_input\n---\n# PR Review\n"

	dir := setupConflictedMergeRepo(t, base, ours, theirs, taskRel)
	deleteStage3Blob(t, dir, taskRel)
	resolver := git.NewYAMLMergeResolver(
		dir,
		&mocks.FakeMetrics{},
		git.WithRemoteLockFields(true),
	)
	if err := resolver.Resolve(context.Background(), []string{taskRel}); err != nil {
		t.Fatalf("Resolve lock-free conflict with unreadable remote: %v", err)
	}
	after, err := os.ReadFile(filepath.Join(dir, taskRel))
	if err != nil {
		t.Fatalf("read resolved file: %v", err)
	}
	if strings.Contains(string(after), "<<<<<<<") {
		t.Fatalf("resolved file still carries conflict markers:\n%s", after)
	}
	if !strings.Contains(string(after), "last_result_status: needs_input") {
		t.Fatalf("resolved file lost the newer field:\n%s", after)
	}
}

// TestQuarantineRestoreRemoteOnlyLockFailsClosed proves the quarantine restore
// fails closed when only the remote side carries the lock and the stage-3 read
// fails: HEAD's lock-less page must not be restored and committed.
func TestQuarantineRestoreRemoteOnlyLockFailsClosed(t *testing.T) {
	const taskRel = "tasks/Release bborbe-attention-controller 9d893ca.md"
	base := "---\ntitle: Release\nlast_result_status: running\n---\n# Release\n"
	ours := "---\ntitle: Release\nlast_result_status: needs_input\n---\n# Release\n"
	theirs := "---\ntitle: Release\n" +
		"lock_cluster: \"nukeprod\"\n" +
		"lock_id: \"c19c3cdf-7775-45c6-a19f-85d71f3083f7\"\n" +
		"lock_valid_until: \"2026-12-28T13:55:37Z\"\n" +
		"lock_keys: [\"task/bb8b8f67-d35d-5021-a3a5-6c3b9b5b5009\"]\n" +
		"last_result_status: done\n---\n# Release\n"

	dir := setupConflictedMergeRepo(t, base, ours, theirs, taskRel)
	deleteStage3Blob(t, dir, taskRel)
	g := git.New(
		dir,
		&noopMetrics{},
		libtime.NewCurrentDateTime(),
		"",
		git.NewMarkerResolver(dir),
		git.WithLockEnabled(true),
	)
	_, _, err := git.QuarantinedRestoredContentForTest(context.Background(), g, taskRel)
	if !errors.Is(err, git.ErrConflictResolutionFailed) {
		t.Fatalf(
			"quarantine restore with remote-only lock and unreadable stage 3: got %v, want ErrConflictResolutionFailed",
			err,
		)
	}
}

// TestQuarantineRestoreLockFreeUnreadableRemoteBehavesAsBefore proves a
// conflict with no lock field on any side keeps the old behaviour when the
// stage-3 read fails: no error and no restored lock.
func TestQuarantineRestoreLockFreeUnreadableRemoteBehavesAsBefore(t *testing.T) {
	const taskRel = "tasks/PR Review github - bborbe-trading - 9 - e0881b45 - fix.md"
	base := "---\ntitle: PR Review\nlast_result_status: running\n---\n# PR Review\n"
	ours := "---\ntitle: PR Review\nlast_result_status: needs_input\n---\n# PR Review\n"
	theirs := "---\ntitle: PR Review\nlast_result_status: done\n---\n# PR Review\n"

	dir := setupConflictedMergeRepo(t, base, ours, theirs, taskRel)
	deleteStage3Blob(t, dir, taskRel)
	g := git.New(
		dir,
		&noopMetrics{},
		libtime.NewCurrentDateTime(),
		"",
		git.NewMarkerResolver(dir),
		git.WithLockEnabled(true),
	)
	_, hasRestored, err := git.QuarantinedRestoredContentForTest(context.Background(), g, taskRel)
	if err != nil {
		t.Fatalf("quarantine restore lock-free conflict with unreadable stage 3: %v", err)
	}
	if hasRestored {
		t.Fatalf("lock-free page reported a restored lock")
	}
}
