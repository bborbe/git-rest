// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package git_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/bborbe/git-rest/pkg/git"
)

// TestLockCostMeasurement measures the files read and duration of the first
// (full) lock-index check and one incremental check on the 40,496-file live
// folder fixture. The second commit changes three files and deletes one, so
// k = 4 changed files; the incremental check must read at most k files (plus
// at most one for the requested file) and never the full folder.
func TestLockCostMeasurement(t *testing.T) {
	repoPath, baseHead, folder := newLargeLiveFolderFixture(t)
	reads := 0
	handle := git.NewLockIndexTestHandle(repoPath, &reads)
	ctx := context.Background()

	fullReads, fullDuration := measureLockIndexCheck(ctx, t, handle, baseHead, folder, &reads)
	if fullReads != largeLiveFolderSize {
		t.Fatalf("full check files read = %d, want %d", fullReads, largeLiveFolderSize)
	}

	newHead := addSecondFixtureCommit(t, repoPath, baseHead, folder)
	incrementalReads, incrementalDuration := measureLockIndexCheck(
		ctx,
		t,
		handle,
		newHead,
		folder,
		&reads,
	)
	// addSecondFixtureCommit changes exactly 3 files and deletes 1: k = 4.
	const changedFiles = 4
	if incrementalReads > changedFiles+1 {
		t.Fatalf(
			"incremental check files read = %d, want <= %d (k=%d plus at most one)",
			incrementalReads,
			changedFiles+1,
			changedFiles,
		)
	}
	if incrementalReads >= largeLiveFolderSize {
		t.Fatalf(
			"incremental check read the full folder: %d files",
			incrementalReads,
		)
	}
	fmt.Printf(
		"lock cost: full_read files=%d duration=%s; incremental files=%d duration=%s\n",
		fullReads,
		fullDuration,
		incrementalReads,
		incrementalDuration,
	)
}

// measureLockIndexCheck runs one index check and returns the number of files
// it read and its duration.
func measureLockIndexCheck(
	ctx context.Context,
	t *testing.T,
	handle *git.LockIndexTestHandle,
	head, folder string,
	reads *int,
) (int, time.Duration) {
	t.Helper()
	before := *reads
	start := time.Now()
	if _, err := handle.Check(ctx, head, folder); err != nil {
		t.Fatalf("lock index check at %s: %v", head, err)
	}
	return *reads - before, time.Since(start)
}
