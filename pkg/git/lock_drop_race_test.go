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
	"testing"

	libtime "github.com/bborbe/time"

	"github.com/bborbe/git-rest/mocks"
	"github.com/bborbe/git-rest/pkg/git"
)

// TestLockGuardRefusesStaleDiskWriteAfterTake reproduces the race in which the
// controller's spawn-notification ordinary write reaches git-rest while the
// working tree still holds the pre-lock copy of the task file: the remote head
// carries the lock fields the take just committed and the incoming write omits
// them. The guard must treat the remote head as authoritative and refuse the
// write instead of accepting it against the stale disk copy.
func TestLockGuardRefusesStaleDiskWriteAfterTake(t *testing.T) {
	bare, clone, client := newLockFixture(t)
	ctx := context.Background()
	if _, err := client.TakeLock(
		ctx,
		"25 Tasks/task.md",
		lockTestRequest("lock-1", "task/test", "pr/o/r/1"),
	); err != nil {
		t.Fatalf("TakeLock: %v", err)
	}
	if disk := string(readGuardTask(t, clone)); strings.Contains(disk, "lock_") {
		t.Fatalf("precondition: disk copy should be the pre-lock version, got:\n%s", disk)
	}
	incoming := "---\ntitle: Task One\nstatus: in_progress\nphase: execution\n" +
		"claude_session_id: 11111111-1111-1111-1111-111111111111\n" +
		"current_job: pr-reviewer-agent-1\n" +
		"job_started_at: \"2026-12-26T17:03:06Z\"\n---\n# Task\n\nbody\n"
	err := client.WriteFile(ctx, "25 Tasks/task.md", []byte(incoming))
	if !errors.Is(err, git.ErrLockFieldsReadonly) {
		t.Fatalf(
			"WriteFile dropping the remote lock fields: got %v, want ErrLockFieldsReadonly",
			err,
		)
	}
	remote := mustGit(t, bare, "show", "refs/heads/main:25 Tasks/task.md")
	if !strings.Contains(remote, `lock_id: "lock-1"`) {
		t.Fatalf("remote lock lost after refused write:\n%s", remote)
	}
}

// TestLockTakeRefusedWhileSiblingHoldsSharedKey proves the take-time invariant:
// while one task holds a live lock on a shared key (here the PR key), a second
// task's take on the same key is refused with LockHeldError naming the holder.
func TestLockTakeRefusedWhileSiblingHoldsSharedKey(t *testing.T) {
	_, _, client := newLockFixture(t)
	ctx := context.Background()
	if _, err := client.TakeLock(
		ctx,
		"25 Tasks/task.md",
		lockTestRequest("lock-1", "task/test", "pr/o/r/1"),
	); err != nil {
		t.Fatalf("first TakeLock: %v", err)
	}
	_, err := client.TakeLock(
		ctx,
		"25 Tasks/other.md",
		lockTestRequest("lock-2", "task/other", "pr/o/r/1"),
	)
	var held *git.LockHeldError
	if !errors.As(err, &held) {
		t.Fatalf("second TakeLock on shared key: got %v, want LockHeldError", err)
	}
	if held.LockID != "lock-1" {
		t.Fatalf("blocking lock id = %q, want lock-1", held.LockID)
	}
}

// lockDropRaceFixture builds the exact divergence seen in production: a local
// ordinary write (the spawn-notification frontmatter update) is committed on
// the pre-lock head in work, while the executor's lock take lands on the remote
// from another clone. Pull on work then merges the diverged history and the
// conflict sits inside the frontmatter as a partial region that carries the
// flow-sequence lock_keys field.
func lockDropRaceFixture(t *testing.T) (bare, work, taskRel string) {
	t.Helper()
	root := t.TempDir()
	bare = filepath.Join(root, "origin.git")
	mustGit(t, root, "init", "--bare", "--initial-branch=main", bare)

	seed := filepath.Join(root, "seed")
	mustGit(t, root, "init", "-q", "-b", "main", seed)
	mustGit(t, seed, "config", "user.email", "test@example.com")
	mustGit(t, seed, "config", "user.name", "Test")
	if err := os.MkdirAll(filepath.Join(seed, "25 Tasks"), 0o750); err != nil {
		t.Fatalf("mkdir tasks: %v", err)
	}
	taskRel = "25 Tasks/task.md"
	base := "---\ntitle: PR Review\nstatus: in_progress\nphase: planning\n---\n" +
		"# PR Review\n\nhttps://github.com/bborbe/vault-cli/pull/489\n"
	if err := os.WriteFile(filepath.Join(seed, taskRel), []byte(base), 0o600); err != nil {
		t.Fatalf("write task: %v", err)
	}
	mustGit(t, seed, "add", "-A")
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

	update := "---\ntitle: PR Review\nstatus: in_progress\nphase: planning\n" +
		"claude_session_id: 11111111-1111-1111-1111-111111111111\n" +
		"current_job: pr-reviewer-agent-9d08f5ea-20261226170259\n" +
		"job_started_at: \"2026-12-26T17:03:06Z\"\n---\n" +
		"# PR Review\n\nhttps://github.com/bborbe/vault-cli/pull/489\n"
	if err := os.WriteFile(filepath.Join(work, taskRel), []byte(update), 0o600); err != nil {
		t.Fatalf("write update: %v", err)
	}
	mustGit(t, work, "add", "--", taskRel)
	mustGit(t, work, "commit", "-q", "-m", "git-rest: update "+taskRel)

	otherClient := git.New(
		other,
		&noopMetrics{},
		libtime.NewCurrentDateTime(),
		"",
		git.NewMarkerResolver(other),
		git.WithLockEnabled(true),
	)
	if _, err := otherClient.TakeLock(
		context.Background(),
		taskRel,
		lockTestRequest("lock-1", "task/test", "pr/o/r/1"),
	); err != nil {
		t.Fatalf("TakeLock: %v", err)
	}
	return bare, work, taskRel
}

func assertRemoteLockSurvived(t *testing.T, bare, taskRel string) {
	t.Helper()
	remote := mustGit(t, bare, "show", "refs/heads/main:"+taskRel)
	fields, _, parseErr := git.ParseLockFieldsForTest([]byte(remote))
	if parseErr != nil {
		t.Fatalf("parse remote task: %v\n%s", parseErr, remote)
	}
	if fields.LockID != "lock-1" {
		t.Fatalf("lock_id after merge = %q, want lock-1\n%s", fields.LockID, remote)
	}
	if len(fields.LockKeys) != 2 ||
		fields.LockKeys[0] != "task/test" || fields.LockKeys[1] != "pr/o/r/1" {
		t.Fatalf(
			"lock_keys after merge = %v, want [task/test pr/o/r/1]\n%s",
			fields.LockKeys,
			remote,
		)
	}
	if !strings.Contains(remote, "claude_session_id: 11111111-1111-1111-1111-111111111111") {
		t.Fatalf("ordinary write fields lost after merge:\n%s", remote)
	}
}

// TestLockSurvivesConflictedOrdinaryWriteMerge drives the real YAML resolver
// through the full Pull conflict: the resolver must resolve the frontmatter
// region and keep the remote lock fields verbatim instead of declining into
// quarantine and restoring HEAD's lock-less version.
func TestLockSurvivesConflictedOrdinaryWriteMerge(t *testing.T) {
	ctx := context.Background()
	bare, work, taskRel := lockDropRaceFixture(t)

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
	if err := client.Pull(ctx); err != nil {
		t.Fatalf("Pull: %v", err)
	}
	assertRemoteLockSurvived(t, bare, taskRel)
}

// TestLockSurvivesQuarantinedOrdinaryWriteMerge is the quarantine fallback: when
// the configured resolver declines the conflict outright, the quarantine path
// must still keep the remote lock fields verbatim on the restored task file.
func TestLockSurvivesQuarantinedOrdinaryWriteMerge(t *testing.T) {
	ctx := context.Background()
	bare, work, taskRel := lockDropRaceFixture(t)

	declining := &mocks.FakeConflictResolver{}
	declining.ResolveReturns(errors.New("resolver declined"))
	client := git.New(
		work,
		&noopMetrics{},
		libtime.NewCurrentDateTime(),
		"",
		declining,
		git.WithLockEnabled(true),
	)
	if err := client.Pull(ctx); err != nil {
		t.Fatalf("Pull: %v", err)
	}
	assertRemoteLockSurvived(t, bare, taskRel)
}
