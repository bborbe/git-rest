// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package git_test

import (
	"context"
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
