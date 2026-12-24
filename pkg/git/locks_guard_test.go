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

	"github.com/bborbe/git-rest/pkg/git"
)

const (
	guardTaskPath     = "25 Tasks/task.md"
	guardBaseContent  = "---\ntitle: Task One\nstatus: in_progress\nphase: execution\n---\n# Task\n\nbody\n"
	guardLockFields   = "lock_cluster: \"nuke\"\nlock_job: \"job-1\"\nlock_id: \"lock-1\"\nlock_valid_until: \"2099-01-01T00:00:00Z\"\nlock_keys: [\"task/test\"]\n"
	guardLockedTask   = "---\ntitle: Task One\nstatus: in_progress\nphase: execution\n" + guardLockFields + "---\n# Task\n\nbody\n"
	guardLockedTitle  = "---\ntitle: Task One\nstatus: in_progress\nphase: execution\nlock_cluster: \"nuke\"\nlock_job: \"job-1\"\nlock_id: \"lock-1\"\nlock_valid_until: \"2099-01-01T00:00:00Z\"\nlock_keys: [\"task/test\"]\n---\n# Task\n\nbody changed\n"
	guardOtherLockID  = "---\ntitle: Task One\nstatus: in_progress\nphase: execution\nlock_cluster: \"nuke\"\nlock_job: \"job-1\"\nlock_id: \"lock-2\"\nlock_valid_until: \"2099-01-01T00:00:00Z\"\nlock_keys: [\"task/test\"]\n---\n# Task\n\nbody\n"
	guardRemoteLocked = "---\ntitle: Task One\nstatus: in_progress\nphase: execution\nlock_cluster: \"nuke\"\nlock_job: \"job-1\"\nlock_id: \"lock-1\"\nlock_valid_until: \"2099-01-01T00:00:00Z\"\nlock_keys: [\"task/test\"]\n---\n# Task\n\nbody after write\n"
)

func readGuardTask(t *testing.T, clone string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(clone, guardTaskPath))
	if err != nil {
		t.Fatalf("read task: %v", err)
	}
	return data
}

func lockedGuardFixture(t *testing.T) (string, string, git.Git) {
	t.Helper()
	return newLockFixtureWithFiles(t, map[string]string{
		guardTaskPath: guardLockedTask,
	})
}

func TestLockGuardRefusesLockFieldChanges(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		name     string
		fixture  func(t *testing.T) (string, string, git.Git)
		incoming string
		wantDisk string
	}{
		{
			name: "set lock fields on an unlocked file",
			fixture: func(t *testing.T) (string, string, git.Git) {
				return newLockFixture(t)
			},
			incoming: guardLockedTask,
			wantDisk: guardBaseContent,
		},
		{
			name: "change lock_id on a locked file",
			fixture: func(t *testing.T) (string, string, git.Git) {
				return lockedGuardFixture(t)
			},
			incoming: guardOtherLockID,
			wantDisk: guardLockedTask,
		},
		{
			name: "remove lock fields from a locked file",
			fixture: func(t *testing.T) (string, string, git.Git) {
				return lockedGuardFixture(t)
			},
			incoming: guardBaseContent,
			wantDisk: guardLockedTask,
		},
		{
			name: "set an unknown lock_* field on an unlocked file",
			fixture: func(t *testing.T) (string, string, git.Git) {
				return newLockFixture(t)
			},
			incoming: "---\ntitle: Task One\nstatus: in_progress\nphase: execution\nlock_extra: \"x\"\n---\n# Task\n\nbody\n",
			wantDisk: guardBaseContent,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			bare, clone, client := test.fixture(t)
			headBefore := remoteHead(t, bare)
			err := client.WriteFile(ctx, guardTaskPath, []byte(test.incoming))
			if !errors.Is(err, git.ErrLockFieldsReadonly) {
				t.Fatalf("expected ErrLockFieldsReadonly, got %v", err)
			}
			if got := string(readGuardTask(t, clone)); got != test.wantDisk {
				t.Fatalf("disk file changed:\ngot:\n%s\nwant:\n%s", got, test.wantDisk)
			}
			if got := remoteHead(t, bare); got != headBefore {
				t.Fatalf("remote head changed: got %s want %s", got, headBefore)
			}
		})
	}
}

func TestLockGuardRefusesLockChangeRelativeToRemoteAfterTake(t *testing.T) {
	ctx := context.Background()
	_, clone, client := newLockFixture(t)
	if _, err := client.TakeLock(ctx, guardTaskPath, lockTestRequest("lock-1")); err != nil {
		t.Fatalf("TakeLock: %v", err)
	}
	diskBefore := readGuardTask(t, clone)
	if strings.Contains(string(diskBefore), "lock_") {
		t.Fatalf("disk unexpectedly pulled lock fields:\n%s", diskBefore)
	}
	if err := client.WriteFile(ctx, guardTaskPath, []byte(guardOtherLockID)); !errors.Is(
		err,
		git.ErrLockFieldsReadonly,
	) {
		t.Fatalf("expected ErrLockFieldsReadonly, got %v", err)
	}
	if got := readGuardTask(t, clone); string(got) != string(diskBefore) {
		t.Fatalf("disk file changed:\ngot:\n%s\nwant:\n%s", got, diskBefore)
	}
}

func TestLockGuardAcceptsLockFieldsEqualToDisk(t *testing.T) {
	ctx := context.Background()
	_, clone, client := lockedGuardFixture(t)
	if err := client.WriteFile(ctx, guardTaskPath, []byte(guardLockedTitle)); err != nil {
		t.Fatalf("WriteFile with unchanged disk lock fields: %v", err)
	}
	got := string(readGuardTask(t, clone))
	if !strings.Contains(got, "lock_id: \"lock-1\"") {
		t.Fatalf("lock fields lost:\n%s", got)
	}
	if !strings.Contains(got, "body changed") {
		t.Fatalf("body change missing:\n%s", got)
	}
}

func TestLockGuardAcceptsNonLockFieldChangeKeepingDiskLockFields(t *testing.T) {
	ctx := context.Background()
	_, clone, client := lockedGuardFixture(t)
	incoming := strings.Replace(guardLockedTask, "title: Task One", "title: Changed", 1)
	if err := client.WriteFile(ctx, guardTaskPath, []byte(incoming)); err != nil {
		t.Fatalf("WriteFile with non-lock change: %v", err)
	}
	got := string(readGuardTask(t, clone))
	if !strings.Contains(got, "title: Changed") {
		t.Fatalf("title change missing:\n%s", got)
	}
	if !strings.Contains(got, "lock_id: \"lock-1\"") {
		t.Fatalf("lock fields lost:\n%s", got)
	}
}

func TestLockGuardAcceptsRemoteHeadLockFieldsAfterTake(t *testing.T) {
	ctx := context.Background()
	_, clone, client := newLockFixture(t)
	if _, err := client.TakeLock(ctx, guardTaskPath, lockTestRequest("lock-1")); err != nil {
		t.Fatalf("TakeLock: %v", err)
	}
	if disk := readGuardTask(t, clone); strings.Contains(string(disk), "lock_") {
		t.Fatalf("disk unexpectedly pulled lock fields:\n%s", disk)
	}
	if err := client.WriteFile(ctx, guardTaskPath, []byte(guardRemoteLocked)); err != nil {
		t.Fatalf("WriteFile with remote head lock fields after take: %v", err)
	}
	got := string(readGuardTask(t, clone))
	if !strings.Contains(got, "lock_id: \"lock-1\"") {
		t.Fatalf("remote lock fields lost after write:\n%s", got)
	}
	if !strings.Contains(got, "body after write") {
		t.Fatalf("body change missing after write:\n%s", got)
	}
}

func TestLockGuardAcceptsRemoteHeadClearedLockFieldsAfterRelease(t *testing.T) {
	ctx := context.Background()
	_, clone, client := newLockFixture(t)
	if _, err := client.TakeLock(ctx, guardTaskPath, lockTestRequest("lock-1")); err != nil {
		t.Fatalf("TakeLock: %v", err)
	}
	if err := client.Pull(ctx); err != nil {
		t.Fatalf("Pull: %v", err)
	}
	if disk := readGuardTask(t, clone); !strings.Contains(string(disk), "lock_") {
		t.Fatalf("expected disk to carry lock fields after pull:\n%s", disk)
	}
	if _, err := client.ReleaseLock(ctx, guardTaskPath, "lock-1"); err != nil {
		t.Fatalf("ReleaseLock: %v", err)
	}
	if disk := readGuardTask(t, clone); !strings.Contains(string(disk), "lock_") {
		t.Fatalf("expected disk to keep pre-release lock fields:\n%s", disk)
	}
	incoming := "---\ntitle: Task One\nstatus: in_progress\nphase: execution\n---\n# Task\n\nbody after release\n"
	if err := client.WriteFile(ctx, guardTaskPath, []byte(incoming)); err != nil {
		t.Fatalf("WriteFile with remote cleared lock fields after release: %v", err)
	}
	got := string(readGuardTask(t, clone))
	if strings.Contains(got, "lock_") {
		t.Fatalf("lock fields reappeared after write:\n%s", got)
	}
	if !strings.Contains(got, "body after release") {
		t.Fatalf("body change missing after write:\n%s", got)
	}
}

func TestLockGuardDisabledAllowsLockFieldChange(t *testing.T) {
	ctx := context.Background()
	_, clone, client := newLockFixtureWithFiles(
		t,
		nil,
		git.WithLockEnabled(false),
	)
	if err := client.WriteFile(ctx, guardTaskPath, []byte(guardLockedTask)); err != nil {
		t.Fatalf("WriteFile with lock guard disabled: %v", err)
	}
	got := string(readGuardTask(t, clone))
	if !strings.Contains(got, "lock_id: \"lock-1\"") {
		t.Fatalf("lock fields not written with guard disabled:\n%s", got)
	}
}
