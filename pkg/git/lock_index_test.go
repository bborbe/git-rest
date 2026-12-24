// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package git_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	libtime "github.com/bborbe/time"

	"github.com/bborbe/git-rest/pkg/git"
)

const largeLiveFolderSize = 40496

// fastImportFile is one file command in a git fast-import commit.
type fastImportFile struct {
	path    string
	content string
	delete  bool
}

// quoteFastImportPath wraps path in git's C-style double quotes without
// escaping printable non-ASCII bytes.
func quoteFastImportPath(path string) string {
	path = strings.ReplaceAll(path, `\`, `\\`)
	path = strings.ReplaceAll(path, `"`, `\"`)
	return `"` + path + `"`
}

// buildFastImportCommit renders a git fast-import commit stream.
func buildFastImportCommit(
	ref, from, message string,
	files []fastImportFile,
) []byte {
	var buf bytes.Buffer
	fmt.Fprintf(&buf, "commit %s\n", ref)
	fmt.Fprintf(&buf, "committer Index Test <index@example.com> 1700000000 +0000\n")
	fmt.Fprintf(&buf, "data %d\n%s\n", len(message), message)
	if from != "" {
		fmt.Fprintf(&buf, "from %s\n", from)
	}
	for _, file := range files {
		if file.delete {
			fmt.Fprintf(&buf, "D %s\n", quoteFastImportPath(file.path))
			continue
		}
		fmt.Fprintf(&buf, "M 100644 inline %s\n", quoteFastImportPath(file.path))
		fmt.Fprintf(&buf, "data %d\n", len(file.content))
		buf.WriteString(file.content)
		buf.WriteByte('\n')
	}
	return buf.Bytes()
}

// runFastImport pipes stream into git fast-import in repoPath.
func runFastImport(t *testing.T, repoPath string, stream []byte) {
	t.Helper()
	cmd := exec.Command("git", "fast-import", "--quiet")
	cmd.Dir = repoPath
	cmd.Stdin = bytes.NewReader(stream)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil {
		t.Fatalf("git fast-import: %v: %s", err, out.String())
	}
}

// lockedTaskContent renders a task file carrying a live lock.
func lockedTaskContent(id string, keys ...string) string {
	quotedKeys := make([]string, len(keys))
	for i, key := range keys {
		quotedKeys[i] = fmt.Sprintf("%q", key)
	}
	return "---\n" +
		"title: Locked\n" +
		"lock_id: " + fmt.Sprintf("%q", id) + "\n" +
		"lock_valid_until: " + fmt.Sprintf("%q", lockTestValidUntil) + "\n" +
		"lock_keys: [" + strings.Join(quotedKeys, ", ") + "]\n" +
		"---\nbody\n"
}

// newLargeLiveFolderFixture builds a bare repository whose single commit on
// main holds exactly 40,496 small *.md files in "25 Tasks". The working tree is
// never materialized.
func newLargeLiveFolderFixture(t *testing.T) (repoPath string, baseHead string, folder string) {
	t.Helper()
	root := t.TempDir()
	repoPath = filepath.Join(root, "repo.git")
	mustGit(t, root, "init", "--bare", repoPath)
	mustGit(t, repoPath, "config", "user.name", "Index Test")
	mustGit(t, repoPath, "config", "user.email", "index@example.com")
	folder = "25 Tasks"
	files := make([]fastImportFile, 0, largeLiveFolderSize)
	for i := 0; i < largeLiveFolderSize-5; i++ {
		files = append(files, fastImportFile{
			path:    fmt.Sprintf("%s/task-%05d.md", folder, i),
			content: fmt.Sprintf("---\ntitle: Task %d\n---\nbody\n", i),
		})
	}
	files = append(
		files,
		fastImportFile{
			path:    folder + "/locked-change.md",
			content: lockedTaskContent("lock-change", "task/change"),
		},
		fastImportFile{
			path:    folder + "/locked-clear.md",
			content: lockedTaskContent("lock-clear", "task/clear"),
		},
		fastImportFile{
			path:    folder + "/locked-add.md",
			content: "---\ntitle: Add Lock\n---\nbody\n",
		},
		fastImportFile{
			path:    folder + "/deleted.md",
			content: "---\ntitle: Deleted\n---\nbody\n",
		},
		fastImportFile{
			path:    folder + "/nofrontmatter.md",
			content: "plain body without frontmatter\n",
		},
	)
	runFastImport(
		t,
		repoPath,
		buildFastImportCommit("refs/heads/main", "", "init", files),
	)
	mustGit(t, repoPath, "symbolic-ref", "HEAD", "refs/heads/main")
	baseHead = strings.TrimSpace(mustGit(t, repoPath, "rev-parse", "refs/heads/main"))
	return repoPath, baseHead, folder
}

// addSecondFixtureCommit adds one commit on top of baseHead that changes
// exactly three files in folder (one adds a lock, one changes a lock, one
// removes lock fields) and deletes one file.
func addSecondFixtureCommit(
	t *testing.T,
	repoPath, baseHead, folder string,
) (newHead string) {
	t.Helper()
	files := []fastImportFile{
		{
			path:    folder + "/locked-add.md",
			content: lockedTaskContent("lock-added", "task/add"),
		},
		{
			path:    folder + "/locked-change.md",
			content: lockedTaskContent("lock-change-2", "task/change"),
		},
		{
			path:    folder + "/locked-clear.md",
			content: "---\ntitle: Cleared\n---\nbody\n",
		},
		{path: folder + "/deleted.md", delete: true},
	}
	runFastImport(
		t,
		repoPath,
		buildFastImportCommit("refs/heads/main", baseHead, "change", files),
	)
	return strings.TrimSpace(mustGit(t, repoPath, "rev-parse", "refs/heads/main"))
}

// newSmallIndexRepo builds a non-bare repository with one commit on main.
func newSmallIndexRepo(t *testing.T, files map[string]string) (repoPath, head string) {
	t.Helper()
	root := t.TempDir()
	repoPath = filepath.Join(root, "repo")
	mustGit(t, root, "init", repoPath)
	configureClaimIdentity(t, repoPath)
	mustGit(t, repoPath, "checkout", "-b", "main")
	writeIndexFiles(t, repoPath, files)
	mustGit(t, repoPath, "add", "-A")
	mustGit(t, repoPath, "commit", "-m", "init")
	return repoPath, strings.TrimSpace(mustGit(t, repoPath, "rev-parse", "HEAD"))
}

// writeIndexFiles writes files into repoPath, creating parent directories.
func writeIndexFiles(t *testing.T, repoPath string, files map[string]string) {
	t.Helper()
	for path, content := range files {
		fullPath := filepath.Join(repoPath, path)
		if err := os.MkdirAll(filepath.Dir(fullPath), 0o750); err != nil {
			t.Fatalf("mkdir %s: %v", path, err)
		}
		if err := os.WriteFile(fullPath, []byte(content), 0o600); err != nil {
			t.Fatalf("write %s: %v", path, err)
		}
	}
}

// commitIndexChanges commits changed and deleted working-tree files and
// returns the new head.
func commitIndexChanges(
	t *testing.T,
	repoPath string,
	changed map[string]string,
	deleted []string,
) string {
	t.Helper()
	writeIndexFiles(t, repoPath, changed)
	for _, path := range deleted {
		if err := os.Remove(filepath.Join(repoPath, path)); err != nil {
			t.Fatalf("remove %s: %v", path, err)
		}
	}
	mustGit(t, repoPath, "add", "-A")
	mustGit(t, repoPath, "commit", "-m", "change")
	return strings.TrimSpace(mustGit(t, repoPath, "rev-parse", "HEAD"))
}

// commitOrphanIndexHead creates an orphan commit holding files and returns its
// SHA.
func commitOrphanIndexHead(t *testing.T, repoPath string, files map[string]string) string {
	t.Helper()
	ordered := make([]fastImportFile, 0, len(files))
	for path, content := range files {
		ordered = append(ordered, fastImportFile{path: path, content: content})
	}
	runFastImport(
		t,
		repoPath,
		buildFastImportCommit("refs/heads/orphan", "", "orphan", ordered),
	)
	return strings.TrimSpace(mustGit(t, repoPath, "rev-parse", "refs/heads/orphan"))
}

func TestLockIndexFirstCheckFullReadAndIncrementalReadsOnlyChanged(t *testing.T) {
	start := time.Now()
	logs := captureSlog(t)
	repoPath, baseHead, folder := newLargeLiveFolderFixture(t)
	reads := 0
	handle := git.NewLockIndexTestHandle(repoPath, &reads)
	ctx := context.Background()

	checkStart := time.Now()
	locks, err := handle.Check(ctx, baseHead, folder)
	firstDuration := time.Since(checkStart)
	if err != nil {
		t.Fatalf("first check: %v", err)
	}
	if reads != largeLiveFolderSize {
		t.Fatalf("first check reads = %d, want %d", reads, largeLiveFolderSize)
	}
	if handle.FullReads() != 1 {
		t.Fatalf("first check full reads = %d, want 1", handle.FullReads())
	}
	t.Logf("lock index check: files_read=%d duration=%s", reads, firstDuration)
	rebuiltDuration := assertLockIndexRebuiltDuration(t, logs.String(), 30*time.Second)
	t.Logf("lock index rebuilt duration=%s", rebuiltDuration)
	if got := locks[folder+"/locked-change.md"].LockID; got != "lock-change" {
		t.Fatalf("locked-change lock id = %q, want lock-change", got)
	}
	if got := locks[folder+"/locked-clear.md"].LockID; got != "lock-clear" {
		t.Fatalf("locked-clear lock id = %q, want lock-clear", got)
	}
	if len(locks) != 2 {
		t.Fatalf("first check stored %d locks, want 2", len(locks))
	}

	newHead := addSecondFixtureCommit(t, repoPath, baseHead, folder)
	before := reads
	checkStart = time.Now()
	locks, err = handle.Check(ctx, newHead, folder)
	incrementalDuration := time.Since(checkStart)
	if err != nil {
		t.Fatalf("incremental check: %v", err)
	}
	delta := reads - before
	if delta > 4 {
		t.Fatalf("incremental check read %d files, want <= 4", delta)
	}
	if handle.FullReads() != 1 {
		t.Fatalf("incremental check full reads = %d, want 1", handle.FullReads())
	}
	t.Logf("lock index check: files_read=%d duration=%s", delta, incrementalDuration)
	assertSecondCommitLocks(t, locks, folder)
	head, stored := handle.FolderEntryForTest(folder)
	if head != newHead {
		t.Fatalf("folder head = %s, want %s", head, newHead)
	}
	if len(stored) != 2 {
		t.Fatalf("folder entry stored %d locks, want 2", len(stored))
	}
	if elapsed := time.Since(start); elapsed > 30*time.Second {
		t.Fatalf(
			"lock index test took %s, want <= 30s (first=%s incremental=%s)",
			elapsed,
			firstDuration,
			incrementalDuration,
		)
	}
}

// assertLockIndexRebuiltDuration finds the "git-rest: lock index rebuilt" log
// line and asserts it carries a duration= value under limit, returning it.
func assertLockIndexRebuiltDuration(
	t *testing.T,
	logs string,
	limit time.Duration,
) time.Duration {
	t.Helper()
	for _, line := range strings.Split(logs, "\n") {
		if !strings.Contains(line, "git-rest: lock index rebuilt") {
			continue
		}
		const marker = "duration="
		idx := strings.Index(line, marker)
		if idx < 0 {
			t.Fatalf("lock index rebuilt log line missing duration=: %s", line)
		}
		raw := line[idx+len(marker):]
		if end := strings.IndexAny(raw, " \t"); end >= 0 {
			raw = raw[:end]
		}
		raw = strings.Trim(raw, `"`)
		duration, err := time.ParseDuration(raw)
		if err != nil {
			t.Fatalf("parse rebuilt duration %q: %v", raw, err)
		}
		if duration >= limit {
			t.Fatalf("lock index rebuilt duration = %s, want < %s", duration, limit)
		}
		return duration
	}
	t.Fatalf("missing lock index rebuilt log line:\n%s", logs)
	return 0
}

// assertSecondCommitLocks checks the index after addSecondFixtureCommit.
func assertSecondCommitLocks(t *testing.T, locks map[string]git.LockFields, folder string) {
	t.Helper()
	if got := locks[folder+"/locked-add.md"].LockID; got != "lock-added" {
		t.Fatalf("locked-add lock id = %q, want lock-added", got)
	}
	if got := locks[folder+"/locked-change.md"].LockID; got != "lock-change-2" {
		t.Fatalf("locked-change lock id = %q, want lock-change-2", got)
	}
	if _, ok := locks[folder+"/locked-clear.md"]; ok {
		t.Fatalf("locked-clear still present after lock fields removed")
	}
	if _, ok := locks[folder+"/deleted.md"]; ok {
		t.Fatalf("deleted file still present in index")
	}
}

func TestLockIndexOldHeadGoneRebuilds(t *testing.T) {
	repoPath, head := newSmallIndexRepo(t, map[string]string{
		"25 Tasks/a.md": lockedTaskContent("lock-a", "task/a"),
		"25 Tasks/b.md": "---\ntitle: B\n---\nbody\n",
	})
	reads := 0
	handle := git.NewLockIndexTestHandle(repoPath, &reads)
	ctx := context.Background()
	if _, err := handle.Check(ctx, head, "25 Tasks"); err != nil {
		t.Fatalf("initial check: %v", err)
	}
	if handle.FullReads() != 1 || reads != 2 {
		t.Fatalf("initial check fullReads=%d reads=%d, want 1/2", handle.FullReads(), reads)
	}

	orphan := commitOrphanIndexHead(t, repoPath, map[string]string{
		"25 Tasks/a.md": "---\ntitle: A\n---\nbody\n",
		"25 Tasks/c.md": lockedTaskContent("lock-c", "task/c"),
	})
	before := reads
	locks, err := handle.Check(ctx, orphan, "25 Tasks")
	if err != nil {
		t.Fatalf("orphan check: %v", err)
	}
	if handle.FullReads() != 2 || reads-before != 2 {
		t.Fatalf("orphan check fullReads=%d reads=%d, want 2/2", handle.FullReads(), reads-before)
	}
	if _, ok := locks["25 Tasks/a.md"]; ok {
		t.Fatalf("old lock survived orphan rebuild")
	}
	if got := locks["25 Tasks/c.md"].LockID; got != "lock-c" {
		t.Fatalf("orphan lock id = %q, want lock-c", got)
	}

	handle.SetFolderHeadForTest("25 Tasks", "0123456789abcdef0123456789abcdef01234567")
	before = reads
	if _, err = handle.Check(ctx, orphan, "25 Tasks"); err != nil {
		t.Fatalf("unknown head check: %v", err)
	}
	if handle.FullReads() != 3 || reads-before != 2 {
		t.Fatalf(
			"unknown head check fullReads=%d reads=%d, want 3/2",
			handle.FullReads(),
			reads-before,
		)
	}

	handle.SetFolderHeadForTest("25 Tasks", "")
	before = reads
	if _, err = handle.Check(ctx, orphan, "25 Tasks"); err != nil {
		t.Fatalf("empty head check: %v", err)
	}
	if handle.FullReads() != 4 || reads-before != 2 {
		t.Fatalf(
			"empty head check fullReads=%d reads=%d, want 4/2",
			handle.FullReads(),
			reads-before,
		)
	}
}

func TestLockIndexSeesLockPushedByAnotherInstance(t *testing.T) {
	bare, _, clientB := newLockFixtureWithFiles(t, map[string]string{
		"25 Tasks/third.md": "---\ntitle: Third\n---\nbody\n",
	})
	root := filepath.Dir(bare)
	cloneA := filepath.Join(root, "clone-a")
	mustGit(t, root, "clone", bare, cloneA)
	configureClaimIdentity(t, cloneA)
	clientA := git.New(
		cloneA,
		&noopMetrics{},
		libtime.NewCurrentDateTime(),
		"",
		git.NewMarkerResolver(cloneA),
		git.WithLockEnabled(true),
		git.WithCluster("test"),
	)
	ctx := context.Background()
	if _, err := clientB.TakeLock(
		ctx,
		"25 Tasks/other.md",
		lockTestRequest("prime-lock", "task/prime"),
	); err != nil {
		t.Fatalf("prime B: %v", err)
	}
	if _, err := clientA.TakeLock(
		ctx,
		"25 Tasks/task.md",
		lockTestRequest("a-lock", "pr/o/r/1"),
	); err != nil {
		t.Fatalf("take on A: %v", err)
	}
	_, err := clientB.TakeLock(
		ctx,
		"25 Tasks/third.md",
		lockTestRequest("b-lock", "pr/o/r/1"),
	)
	var held *git.LockHeldError
	if !errors.As(err, &held) {
		t.Fatalf("expected LockHeldError, got %v", err)
	}
	if held.LockID != "a-lock" {
		t.Fatalf("blocking lock id = %q, want a-lock", held.LockID)
	}
}

func TestLockIndexReadErrorLeavesHeadUnchanged(t *testing.T) {
	repoPath, head := newSmallIndexRepo(t, map[string]string{
		"25 Tasks/a.md": lockedTaskContent("lock-a", "task/a"),
	})
	newHead := commitIndexChanges(t, repoPath, map[string]string{
		"25 Tasks/a.md": lockedTaskContent("lock-a-2", "task/a"),
	}, nil)
	ctx := context.Background()

	t.Run("readFile", func(t *testing.T) {
		testLockIndexReadErrorReadFile(ctx, t, repoPath, head, newHead)
	})
	t.Run("readFiles", func(t *testing.T) {
		testLockIndexReadErrorReadFiles(ctx, t, repoPath, head, newHead)
	})
	t.Run("listFolder", func(t *testing.T) {
		testLockIndexReadErrorListFolder(ctx, t, repoPath, head, newHead)
	})
	t.Run("changedPaths", func(t *testing.T) {
		testLockIndexReadErrorChangedPaths(ctx, t, repoPath, head, newHead)
	})
}

func testLockIndexReadErrorReadFile(
	ctx context.Context,
	t *testing.T,
	repoPath, head, newHead string,
) {
	t.Helper()
	reads := 0
	handle := git.NewLockIndexTestHandle(repoPath, &reads)
	if _, err := handle.Check(ctx, head, "25 Tasks"); err != nil {
		t.Fatalf("initial check: %v", err)
	}
	wantHead, wantLocks := handle.FolderEntryForTest("25 Tasks")
	sentinel := errors.New("injected read failure")
	handle.SetDepsForTest(
		func(context.Context, string, string) ([]byte, error) {
			return nil, sentinel
		},
		nil,
		nil,
		nil,
		nil,
	)
	_, err := handle.Check(ctx, newHead, "25 Tasks")
	if !errors.Is(err, sentinel) {
		t.Fatalf("expected wrapped read error, got %v", err)
	}
	assertFolderEntryUnchanged(t, handle, wantHead, wantLocks)
}

func testLockIndexReadErrorReadFiles(
	ctx context.Context,
	t *testing.T,
	repoPath, head, newHead string,
) {
	t.Helper()
	reads := 0
	handle := git.NewLockIndexTestHandle(repoPath, &reads)
	if _, err := handle.Check(ctx, head, "25 Tasks"); err != nil {
		t.Fatalf("initial check: %v", err)
	}
	handle.SetFolderHeadForTest("25 Tasks", "")
	wantHead, wantLocks := handle.FolderEntryForTest("25 Tasks")
	sentinel := errors.New("injected batch read failure")
	handle.SetDepsForTest(
		nil,
		func(context.Context, string, []string) (map[string][]byte, error) {
			return nil, sentinel
		},
		nil,
		nil,
		nil,
	)
	_, err := handle.Check(ctx, newHead, "25 Tasks")
	if !errors.Is(err, sentinel) {
		t.Fatalf("expected wrapped batch read error, got %v", err)
	}
	assertFolderEntryUnchanged(t, handle, wantHead, wantLocks)
}

func testLockIndexReadErrorListFolder(
	ctx context.Context,
	t *testing.T,
	repoPath, head, newHead string,
) {
	t.Helper()
	reads := 0
	handle := git.NewLockIndexTestHandle(repoPath, &reads)
	if _, err := handle.Check(ctx, head, "25 Tasks"); err != nil {
		t.Fatalf("initial check: %v", err)
	}
	handle.SetFolderHeadForTest("25 Tasks", "")
	wantHead, wantLocks := handle.FolderEntryForTest("25 Tasks")
	sentinel := errors.New("injected list failure")
	handle.SetDepsForTest(
		nil,
		nil,
		func(context.Context, string, string) ([]string, error) {
			return nil, sentinel
		},
		nil,
		nil,
	)
	_, err := handle.Check(ctx, newHead, "25 Tasks")
	if !errors.Is(err, sentinel) {
		t.Fatalf("expected wrapped list error, got %v", err)
	}
	assertFolderEntryUnchanged(t, handle, wantHead, wantLocks)
}

func testLockIndexReadErrorChangedPaths(
	ctx context.Context,
	t *testing.T,
	repoPath, head, newHead string,
) {
	t.Helper()
	reads := 0
	handle := git.NewLockIndexTestHandle(repoPath, &reads)
	if _, err := handle.Check(ctx, head, "25 Tasks"); err != nil {
		t.Fatalf("initial check: %v", err)
	}
	wantHead, wantLocks := handle.FolderEntryForTest("25 Tasks")
	sentinel := errors.New("injected diff failure")
	handle.SetDepsForTest(
		nil,
		nil,
		nil,
		func(context.Context, string, string) ([]string, error) {
			return nil, sentinel
		},
		nil,
	)
	_, err := handle.Check(ctx, newHead, "25 Tasks")
	if !errors.Is(err, sentinel) {
		t.Fatalf("expected wrapped diff error, got %v", err)
	}
	assertFolderEntryUnchanged(t, handle, wantHead, wantLocks)
}

// installFakeGit prepends a directory holding a fake git script to PATH for the
// duration of the test.
func installFakeGit(t *testing.T, script string) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "git")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+script), 0o755); err != nil {
		t.Fatalf("write fake git: %v", err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func TestLockIndexReadFolderFilesErrors(t *testing.T) {
	ctx := context.Background()
	t.Run("missing line omits path", func(t *testing.T) {
		testLockIndexBatchMissingLine(ctx, t)
	})
	t.Run("missing path omitted by folder read", func(t *testing.T) {
		testLockIndexBatchMissingFolderPath(ctx, t)
	})
	t.Run("non-blob object", func(t *testing.T) {
		testLockIndexBatchNonBlob(ctx, t)
	})
	t.Run("malformed header", func(t *testing.T) {
		testLockIndexBatchMalformedHeader(ctx, t)
	})
	t.Run("short read", func(t *testing.T) {
		testLockIndexBatchShortRead(ctx, t)
	})
	t.Run("non-zero exit", func(t *testing.T) {
		testLockIndexBatchNonZeroExit(ctx, t)
	})
}

func testLockIndexBatchMissingLine(ctx context.Context, t *testing.T) {
	t.Helper()
	out := []byte(
		"0123456789abcdef0123456789abcdef01234567 blob 5\nhello\n" +
			"head:25 Tasks/missing.md missing\n",
	)
	contents, err := git.ParseCatFileBatchForTest(ctx, []string{
		"25 Tasks/present.md",
		"25 Tasks/missing.md",
	}, out)
	if err != nil {
		t.Fatalf("parse batch: %v", err)
	}
	if _, ok := contents["25 Tasks/missing.md"]; ok {
		t.Fatalf("missing path present in result")
	}
	if got := string(contents["25 Tasks/present.md"]); got != "hello" {
		t.Fatalf("present content = %q, want hello", got)
	}
}

func testLockIndexBatchMissingFolderPath(ctx context.Context, t *testing.T) {
	t.Helper()
	repoPath, head := newSmallIndexRepo(t, map[string]string{
		"25 Tasks/present.md": "---\ntitle: Present\n---\nbody\n",
	})
	contents, err := git.ReadFolderFilesForTest(ctx, repoPath, head, []string{
		"25 Tasks/present.md",
		"25 Tasks/missing.md",
	})
	if err != nil {
		t.Fatalf("read folder files: %v", err)
	}
	if _, ok := contents["25 Tasks/missing.md"]; ok {
		t.Fatalf("missing path present in result")
	}
	if got := string(contents["25 Tasks/present.md"]); !strings.Contains(
		got,
		"title: Present",
	) {
		t.Fatalf("present content = %q", got)
	}
}

func testLockIndexBatchNonBlob(ctx context.Context, t *testing.T) {
	t.Helper()
	repoPath, head := newSmallIndexRepo(t, map[string]string{
		"25 Tasks/sub/x.md": "---\ntitle: X\n---\nbody\n",
	})
	_, err := git.ReadFolderFilesForTest(ctx, repoPath, head, []string{"25 Tasks/sub"})
	if err == nil {
		t.Fatalf("expected non-blob error")
	}
	if !strings.Contains(err.Error(), "25 Tasks/sub") {
		t.Fatalf("error does not name path: %v", err)
	}
}

func testLockIndexBatchMalformedHeader(ctx context.Context, t *testing.T) {
	t.Helper()
	_, err := git.ParseCatFileBatchForTest(
		ctx,
		[]string{"25 Tasks/a.md"},
		[]byte("garbage\n"),
	)
	if err == nil || !strings.Contains(err.Error(), "25 Tasks/a.md") {
		t.Fatalf("expected malformed header error naming path, got %v", err)
	}
}

func testLockIndexBatchShortRead(ctx context.Context, t *testing.T) {
	t.Helper()
	_, err := git.ParseCatFileBatchForTest(
		ctx,
		[]string{"25 Tasks/a.md"},
		[]byte("0123456789abcdef blob 10\nshort\n"),
	)
	if err == nil || !strings.Contains(err.Error(), "25 Tasks/a.md") {
		t.Fatalf("expected short read error naming path, got %v", err)
	}
}

func testLockIndexBatchNonZeroExit(ctx context.Context, t *testing.T) {
	t.Helper()
	installFakeGit(t,
		"case \"$1\" in\n"+
			"ls-tree) printf '100644 blob "+
			"0123456789abcdef0123456789abcdef01234567\\ta.md\\000' ;;\n"+
			"cat-file) cat >/dev/null; echo 'fatal: broken' >&2; exit 1 ;;\n"+
			"esac\n",
	)
	_, err := git.ReadFolderFilesForTest(
		ctx,
		t.TempDir(),
		"head",
		[]string{"a.md"},
	)
	if err == nil {
		t.Fatalf("expected non-zero exit error")
	}
}

// assertFolderEntryUnchanged checks the folder entry still matches wantHead
// and wantLocks.
func assertFolderEntryUnchanged(
	t *testing.T,
	handle *git.LockIndexTestHandle,
	wantHead string,
	wantLocks map[string]git.LockFields,
) {
	t.Helper()
	gotHead, gotLocks := handle.FolderEntryForTest("25 Tasks")
	if gotHead != wantHead {
		t.Fatalf("head = %q, want %q", gotHead, wantHead)
	}
	if !reflect.DeepEqual(gotLocks, wantLocks) {
		t.Fatalf("locks = %#v, want %#v", gotLocks, wantLocks)
	}
}

func TestLockIndexSiblingTolerance(t *testing.T) {
	broken := "---\ntitle: [unclosed\n---\nbody\n"
	ctx := context.Background()
	t.Run("broken pages without locks", func(t *testing.T) {
		testLockIndexBrokenPagesWithoutLocks(ctx, t, broken)
	})
	t.Run("broken page with readable live lock", func(t *testing.T) {
		testLockIndexBrokenPageLiveLock(ctx, t)
	})
	t.Run("broken page with unreadable keys", func(t *testing.T) {
		testLockIndexBrokenPageUnreadableKeys(ctx, t)
	})
	t.Run("skip warning once per head", func(t *testing.T) {
		testLockIndexSkipWarningOncePerHead(ctx, t, broken)
	})
}

func testLockIndexBrokenPagesWithoutLocks(ctx context.Context, t *testing.T, broken string) {
	t.Helper()
	_, _, client := newLockFixtureWithFiles(t, map[string]string{
		"25 Tasks/broken1.md": broken,
		"25 Tasks/broken2.md": broken,
		"25 Tasks/broken3.md": broken,
	})
	if _, err := client.TakeLock(
		ctx,
		"25 Tasks/task.md",
		lockTestRequest("lock-1"),
	); err != nil {
		t.Fatalf("TakeLock with broken siblings without locks: %v", err)
	}
}

func testLockIndexBrokenPageLiveLock(ctx context.Context, t *testing.T) {
	t.Helper()
	sibling := "---\ntitle: [unclosed\n" +
		"lock_id: \"sibling-lock\"\n" +
		"lock_valid_until: \"2099-01-01T00:00:00Z\"\n" +
		"lock_keys: [\"pr/o/r/1\"]\n---\nbody\n"
	_, _, client := newLockFixtureWithFiles(t, map[string]string{
		"25 Tasks/broken.md": sibling,
	})
	_, err := client.TakeLock(
		ctx,
		"25 Tasks/task.md",
		lockTestRequest("lock-1", "pr/o/r/1"),
	)
	var held *git.LockHeldError
	if !errors.As(err, &held) {
		t.Fatalf("expected LockHeldError, got %v", err)
	}
	if held.LockID != "sibling-lock" {
		t.Fatalf("blocking lock id = %q, want sibling-lock", held.LockID)
	}
}

func testLockIndexBrokenPageUnreadableKeys(ctx context.Context, t *testing.T) {
	t.Helper()
	logs := captureSlog(t)
	sibling := "---\ntitle: [unclosed\n" +
		"lock_id: \"sibling-lock\"\n" +
		"lock_valid_until: \"2099-01-01T00:00:00Z\"\n" +
		"lock_keys: [unclosed\n---\nbody\n"
	_, _, client := newLockFixtureWithFiles(t, map[string]string{
		"25 Tasks/broken.md": sibling,
	})
	if _, err := client.TakeLock(
		ctx,
		"25 Tasks/task.md",
		lockTestRequest("lock-1"),
	); err != nil {
		t.Fatalf("take on another page blocked by unreadable sibling: %v", err)
	}
	if !strings.Contains(
		logs.String(),
		"git-rest: sibling page with unreadable lock keys blocks only itself",
	) {
		t.Fatalf("missing unreadable-keys warning:\n%s", logs.String())
	}
	if !strings.Contains(logs.String(), "25 Tasks/broken.md") {
		t.Fatalf("warning does not name sibling path:\n%s", logs.String())
	}
	_, err := client.TakeLock(
		ctx,
		"25 Tasks/broken.md",
		lockTestRequest("lock-2", "task/broken"),
	)
	if !errors.Is(err, git.ErrMissingFrontmatter) {
		t.Fatalf("take of broken page: expected ErrMissingFrontmatter, got %v", err)
	}
}

func testLockIndexSkipWarningOncePerHead(ctx context.Context, t *testing.T, broken string) {
	t.Helper()
	logs := captureSlog(t)
	_, _, client := newLockFixtureWithFiles(t, map[string]string{
		"25 Tasks/broken1.md": broken,
		"25 Tasks/broken2.md": broken,
		"25 Tasks/broken3.md": broken,
		"25 Tasks/locked.md":  lockedTaskContent("lock-live", "pr/o/r/1"),
	})
	for i := 0; i < 2; i++ {
		_, err := client.TakeLock(
			ctx,
			"25 Tasks/task.md",
			lockTestRequest("lock-1", "pr/o/r/1"),
		)
		if !errors.As(err, new(*git.LockHeldError)) {
			t.Fatalf("take %d: expected LockHeldError, got %v", i, err)
		}
	}
	if got := strings.Count(
		logs.String(),
		"unreadable task pages without lock fields skipped",
	); got != 1 {
		t.Fatalf("expected 1 skip warning, got %d:\n%s", got, logs.String())
	}
	if !strings.Contains(logs.String(), "count=3") {
		t.Fatalf("skip warning missing count=3:\n%s", logs.String())
	}
}

func TestLockIndexIgnoresOtherFolders(t *testing.T) {
	ctx := context.Background()
	t.Run("other folder and same folder", func(t *testing.T) {
		testLockIndexOtherFolderAndSameFolder(ctx, t)
	})
	t.Run("root folder", func(t *testing.T) {
		testLockIndexRootFolder(ctx, t)
	})
	t.Run("non-ASCII filename incremental", func(t *testing.T) {
		testLockIndexNonASCIIIncremental(ctx, t)
	})
}

func testLockIndexOtherFolderAndSameFolder(ctx context.Context, t *testing.T) {
	t.Helper()
	_, _, client := newLockFixtureWithFiles(t, map[string]string{
		"25 Tasks/locked.md": lockedTaskContent("lock-25", "pr/o/r/1"),
		"26 Other/task.md":   "---\ntitle: Other\n---\nbody\n",
	})
	if _, err := client.TakeLock(
		ctx,
		"26 Other/task.md",
		lockTestRequest("take-other", "pr/o/r/1"),
	); err != nil {
		t.Fatalf("take in other folder blocked: %v", err)
	}
	_, err := client.TakeLock(
		ctx,
		"25 Tasks/task.md",
		lockTestRequest("take-same", "pr/o/r/1"),
	)
	var held *git.LockHeldError
	if !errors.As(err, &held) {
		t.Fatalf("expected LockHeldError in same folder, got %v", err)
	}
	if held.LockID != "lock-25" {
		t.Fatalf("blocking lock id = %q, want lock-25", held.LockID)
	}
}

func testLockIndexRootFolder(ctx context.Context, t *testing.T) {
	t.Helper()
	repoPath, head := newSmallIndexRepo(t, map[string]string{
		"a.md":     lockedTaskContent("root-lock", "task/root"),
		"b.md":     "---\ntitle: B\n---\nbody\n",
		"sub/c.md": lockedTaskContent("sub-lock", "task/sub"),
	})
	reads := 0
	handle := git.NewLockIndexTestHandle(repoPath, &reads)
	locks, err := handle.Check(ctx, head, ".")
	if err != nil {
		t.Fatalf("root check: %v", err)
	}
	if len(locks) != 1 {
		t.Fatalf("root check stored %d locks, want 1: %#v", len(locks), locks)
	}
	if got := locks["a.md"].LockID; got != "root-lock" {
		t.Fatalf("root lock id = %q, want root-lock", got)
	}
}

func testLockIndexNonASCIIIncremental(ctx context.Context, t *testing.T) {
	t.Helper()
	repoPath, head := newSmallIndexRepo(t, map[string]string{
		"25 Tasks/normal.md":   "---\ntitle: Normal\n---\nbody\n",
		"25 Tasks/übung-任务.md": "---\ntitle: Unicode\n---\nbody\n",
	})
	reads := 0
	handle := git.NewLockIndexTestHandle(repoPath, &reads)
	if _, err := handle.Check(ctx, head, "25 Tasks"); err != nil {
		t.Fatalf("first check: %v", err)
	}
	newHead := commitIndexChanges(t, repoPath, map[string]string{
		"25 Tasks/übung-任务.md": lockedTaskContent("unicode-lock", "task/unicode"),
	}, nil)
	before := reads
	locks, err := handle.Check(ctx, newHead, "25 Tasks")
	if err != nil {
		t.Fatalf("incremental check: %v", err)
	}
	if reads-before != 1 {
		t.Fatalf("incremental check read %d files, want 1", reads-before)
	}
	if got := locks["25 Tasks/übung-任务.md"].LockID; got != "unicode-lock" {
		t.Fatalf("non-ASCII lock id = %q, want unicode-lock", got)
	}
	if handle.FullReads() != 1 {
		t.Fatalf("non-ASCII incremental check full reads = %d, want 1", handle.FullReads())
	}
}
