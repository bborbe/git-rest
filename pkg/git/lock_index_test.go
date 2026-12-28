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
	"strings"
	"time"

	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/git-rest/pkg/git"
)

const largeLiveFolderSize = 40496

// ginkgoTestT is the subset of *testing.T and GinkgoT() the lock index
// fixtures need, so both stdlib tests and Ginkgo specs can share them.
type ginkgoTestT interface {
	Helper()
	Fatalf(format string, args ...any)
	TempDir() string
	Cleanup(func())
}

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
func runFastImport(t ginkgoTestT, repoPath string, stream []byte) {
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
func newLargeLiveFolderFixture(
	t ginkgoTestT,
) (repoPath string, baseHead string, folder string) {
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
	t ginkgoTestT,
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
func newSmallIndexRepo(
	t ginkgoTestT,
	files map[string]string,
) (repoPath, head string) {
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
func writeIndexFiles(t ginkgoTestT, repoPath string, files map[string]string) {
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
	t ginkgoTestT,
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
func commitOrphanIndexHead(
	t ginkgoTestT,
	repoPath string,
	files map[string]string,
) string {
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

// assertRebuiltLogDurationUnder checks the lock index rebuilt log line carries
// a duration= value under limit.
func assertRebuiltLogDurationUnder(logs string, limit time.Duration) {
	GinkgoHelper()
	for _, line := range strings.Split(logs, "\n") {
		if !strings.Contains(line, "git-rest: lock index rebuilt") {
			continue
		}
		idx := strings.Index(line, "duration=")
		Expect(idx).To(BeNumerically(">=", 0), "rebuilt log line has no duration=: %s", line)
		fields := strings.Fields(line[idx+len("duration="):])
		Expect(fields).NotTo(BeEmpty(), "rebuilt log line has empty duration: %s", line)
		parsed, err := time.ParseDuration(fields[0])
		Expect(err).NotTo(HaveOccurred(), "parse rebuilt duration %q", fields[0])
		Expect(parsed).To(BeNumerically("<", limit), "rebuilt duration want under %s", limit)
		return
	}
	Fail("missing lock index rebuilt log line:\n" + logs)
}

// assertSecondCommitLocks checks the index after addSecondFixtureCommit.
func assertSecondCommitLocks(locks map[string]git.LockFields, folder string) {
	GinkgoHelper()
	Expect(locks[folder+"/locked-add.md"].LockID).To(Equal("lock-added"))
	Expect(locks[folder+"/locked-change.md"].LockID).To(Equal("lock-change-2"))
	_, ok := locks[folder+"/locked-clear.md"]
	Expect(ok).To(BeFalse(), "locked-clear still present after lock fields removed")
	_, ok = locks[folder+"/deleted.md"]
	Expect(ok).To(BeFalse(), "deleted file still present in index")
}

// newIndexHandleAtHead returns a handle whose index has been checked at head.
func newIndexHandleAtHead(
	ctx context.Context,
	t ginkgoTestT,
	repoPath, head string,
) *git.LockIndexTestHandle {
	t.Helper()
	reads := 0
	handle := git.NewLockIndexTestHandle(repoPath, &reads)
	if _, err := handle.Check(ctx, head, "25 Tasks"); err != nil {
		t.Fatalf("initial check: %v", err)
	}
	return handle
}

// assertFolderEntryUnchanged checks the folder entry still matches wantHead
// and wantLocks.
func assertFolderEntryUnchanged(
	handle *git.LockIndexTestHandle,
	wantHead string,
	wantLocks map[string]git.LockFields,
) {
	GinkgoHelper()
	gotHead, gotLocks := handle.FolderEntryForTest("25 Tasks")
	Expect(gotHead).To(Equal(wantHead))
	Expect(gotLocks).To(Equal(wantLocks))
}

var _ = Describe("LockIndex", func() {
	Context("first check full read and incremental read of only changed files", func() {
		It("reads every file once then only the changed files", func() {
			logs := captureSlog(GinkgoT())
			repoPath, baseHead, folder := newLargeLiveFolderFixture(GinkgoT())
			start := time.Now()
			reads := 0
			handle := git.NewLockIndexTestHandle(repoPath, &reads)
			ctx := context.Background()

			firstStart := time.Now()
			locks, err := handle.Check(ctx, baseHead, folder)
			firstDuration := time.Since(firstStart)
			Expect(err).NotTo(HaveOccurred(), "first check")
			Expect(reads).To(Equal(largeLiveFolderSize))
			Expect(handle.FullReads()).To(Equal(1))
			GinkgoWriter.Printf(
				"lock index check: files_read=%d duration=%s",
				reads,
				firstDuration,
			)
			assertRebuiltLogDurationUnder(logs.String(), 30*time.Second)
			Expect(locks[folder+"/locked-change.md"].LockID).To(Equal("lock-change"))
			Expect(locks[folder+"/locked-clear.md"].LockID).To(Equal("lock-clear"))
			Expect(locks).To(HaveLen(2))

			newHead := addSecondFixtureCommit(GinkgoT(), repoPath, baseHead, folder)
			before := reads
			incrementalStart := time.Now()
			locks, err = handle.Check(ctx, newHead, folder)
			incrementalDuration := time.Since(incrementalStart)
			Expect(err).NotTo(HaveOccurred(), "incremental check")
			delta := reads - before
			Expect(delta).To(BeNumerically("<=", 4))
			Expect(handle.FullReads()).To(Equal(1))
			GinkgoWriter.Printf(
				"lock index check: files_read=%d duration=%s",
				delta,
				incrementalDuration,
			)
			assertSecondCommitLocks(locks, folder)
			head, stored := handle.FolderEntryForTest(folder)
			Expect(head).To(Equal(newHead))
			Expect(stored).To(HaveLen(2))
			total := time.Since(start)
			Expect(total).To(BeNumerically("<", 30*time.Second),
				"first check %s, incremental check %s",
				firstDuration, incrementalDuration)
		})
	})

	Context("old head gone", func() {
		It("rebuilds the folder index", func() {
			repoPath, head := newSmallIndexRepo(GinkgoT(), map[string]string{
				"25 Tasks/a.md": lockedTaskContent("lock-a", "task/a"),
				"25 Tasks/b.md": "---\ntitle: B\n---\nbody\n",
			})
			reads := 0
			handle := git.NewLockIndexTestHandle(repoPath, &reads)
			ctx := context.Background()
			_, err := handle.Check(ctx, head, "25 Tasks")
			Expect(err).NotTo(HaveOccurred(), "initial check")
			Expect(handle.FullReads()).To(Equal(1))
			Expect(reads).To(Equal(2))

			orphan := commitOrphanIndexHead(GinkgoT(), repoPath, map[string]string{
				"25 Tasks/a.md": "---\ntitle: A\n---\nbody\n",
				"25 Tasks/c.md": lockedTaskContent("lock-c", "task/c"),
			})
			before := reads
			locks, err := handle.Check(ctx, orphan, "25 Tasks")
			Expect(err).NotTo(HaveOccurred(), "orphan check")
			Expect(handle.FullReads()).To(Equal(2))
			Expect(reads - before).To(Equal(2))
			_, ok := locks["25 Tasks/a.md"]
			Expect(ok).To(BeFalse(), "old lock survived orphan rebuild")
			Expect(locks["25 Tasks/c.md"].LockID).To(Equal("lock-c"))

			handle.SetFolderHeadForTest("25 Tasks", "0123456789abcdef0123456789abcdef01234567")
			before = reads
			_, err = handle.Check(ctx, orphan, "25 Tasks")
			Expect(err).NotTo(HaveOccurred(), "unknown head check")
			Expect(handle.FullReads()).To(Equal(3))
			Expect(reads - before).To(Equal(2))

			handle.SetFolderHeadForTest("25 Tasks", "")
			before = reads
			_, err = handle.Check(ctx, orphan, "25 Tasks")
			Expect(err).NotTo(HaveOccurred(), "empty head check")
			Expect(handle.FullReads()).To(Equal(4))
			Expect(reads - before).To(Equal(2))
		})
	})

	Context("lock pushed by another instance", func() {
		It("sees the lock pushed by another instance", func() {
			bare, _, clientB := newLockFixtureWithFiles(GinkgoT(), map[string]string{
				"25 Tasks/third.md": "---\ntitle: Third\n---\nbody\n",
			})
			root := filepath.Dir(bare)
			cloneA := filepath.Join(root, "clone-a")
			mustGit(GinkgoT(), root, "clone", bare, cloneA)
			configureClaimIdentity(GinkgoT(), cloneA)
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
			_, err := clientB.TakeLock(
				ctx,
				"25 Tasks/other.md",
				lockTestRequest("prime-lock", "task/prime"),
			)
			Expect(err).NotTo(HaveOccurred(), "prime B")
			_, err = clientA.TakeLock(
				ctx,
				"25 Tasks/task.md",
				lockTestRequest("a-lock", "pr/o/r/1"),
			)
			Expect(err).NotTo(HaveOccurred(), "take on A")
			_, err = clientB.TakeLock(
				ctx,
				"25 Tasks/third.md",
				lockTestRequest("b-lock", "pr/o/r/1"),
			)
			var held *git.LockHeldError
			Expect(errors.As(err, &held)).To(BeTrue(), "expected LockHeldError, got %v", err)
			Expect(held.LockID).To(Equal("a-lock"))
		})
	})

	Context("deleted locked file between incremental checks", func() {
		It("removes a deleted locked file from the index", func() {
			ctx := context.Background()
			repoPath, head := newSmallIndexRepo(GinkgoT(), map[string]string{
				"25 Tasks/a.md": lockedTaskContent("lock-a", "task/a"),
			})
			handle := newIndexHandleAtHead(ctx, GinkgoT(), repoPath, head)
			locks, err := handle.Check(ctx, head, "25 Tasks")
			Expect(err).NotTo(HaveOccurred(), "first check")
			Expect(locks["25 Tasks/a.md"].LockID).To(Equal("lock-a"))

			newHead := commitIndexChanges(GinkgoT(), repoPath, nil, []string{"25 Tasks/a.md"})
			locks, err = handle.Check(ctx, newHead, "25 Tasks")
			Expect(err).NotTo(HaveOccurred(), "incremental check after delete")
			_, still := locks["25 Tasks/a.md"]
			Expect(still).To(BeFalse(), "deleted locked file still present in index")
			storedHead, stored := handle.FolderEntryForTest("25 Tasks")
			Expect(storedHead).To(Equal(newHead))
			Expect(stored).To(BeEmpty())
			Expect(handle.FullReads()).To(Equal(1))
		})
	})

	Context("read error leaves head unchanged", func() {
		var ctx context.Context
		var repoPath, head, newHead string

		BeforeEach(func() {
			ctx = context.Background()
			repoPath, head = newSmallIndexRepo(GinkgoT(), map[string]string{
				"25 Tasks/a.md": lockedTaskContent("lock-a", "task/a"),
			})
			newHead = commitIndexChanges(GinkgoT(), repoPath, map[string]string{
				"25 Tasks/a.md": lockedTaskContent("lock-a-2", "task/a"),
			}, nil)
		})

		It("keeps the folder entry unchanged when readFile fails", func() {
			handle := newIndexHandleAtHead(ctx, GinkgoT(), repoPath, head)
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
			Expect(
				errors.Is(err, sentinel),
			).To(BeTrue(), "expected wrapped read error, got %v", err)
			assertFolderEntryUnchanged(handle, wantHead, wantLocks)
		})

		It("keeps the folder entry unchanged when readFiles fails", func() {
			handle := newIndexHandleAtHead(ctx, GinkgoT(), repoPath, head)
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
			Expect(errors.Is(err, sentinel)).To(
				BeTrue(),
				"expected wrapped batch read error, got %v",
				err,
			)
			assertFolderEntryUnchanged(handle, wantHead, wantLocks)
		})

		It("keeps the folder entry unchanged when listFolder fails", func() {
			handle := newIndexHandleAtHead(ctx, GinkgoT(), repoPath, head)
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
			Expect(errors.Is(err, sentinel)).To(
				BeTrue(),
				"expected wrapped list error, got %v",
				err,
			)
			assertFolderEntryUnchanged(handle, wantHead, wantLocks)
		})

		It("keeps the folder entry unchanged when changedPaths fails", func() {
			handle := newIndexHandleAtHead(ctx, GinkgoT(), repoPath, head)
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
			Expect(errors.Is(err, sentinel)).To(
				BeTrue(),
				"expected wrapped diff error, got %v",
				err,
			)
			assertFolderEntryUnchanged(handle, wantHead, wantLocks)
		})
	})

	Context("readFolderFiles errors", func() {
		const head = "0123456789abcdef0123456789abcdef01234567"
		const target = "25 Tasks/task.md"
		const oid = "0123456789abcdef0123456789abcdef01234567"
		var ctx context.Context

		BeforeEach(func() {
			ctx = context.Background()
		})

		It("omits a path whose line is missing from the batch output", func() {
			out := []byte(
				head + ":" + target + " missing\n" +
					oid + " blob 5\nhello\n",
			)
			files, err := git.ParseCatFileBatchOutputForTest(
				ctx,
				head,
				[]string{target, "25 Tasks/present.md"},
				out,
			)
			Expect(err).NotTo(HaveOccurred(), "parse")
			_, ok := files[target]
			Expect(ok).To(BeFalse(), "missing path present in result")
			Expect(string(files["25 Tasks/present.md"])).To(Equal("hello"))
		})

		DescribeTable("malformed responses return an error naming the path",
			func(out string) {
				_, err := git.ParseCatFileBatchOutputForTest(
					ctx,
					head,
					[]string{target},
					[]byte(out),
				)
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring(target))
			},
			Entry("non-blob object", oid+" tree 0\n\n"),
			Entry("malformed header", "not a valid header\n"),
			Entry("short read", oid+" blob 100\nshort\n"),
		)

		It("returns a wrapped error when cat-file --batch exits non-zero", func() {
			realGit, err := exec.LookPath("git")
			Expect(err).NotTo(HaveOccurred(), "resolve real git")
			repoPath, repoHead := newSmallIndexRepo(GinkgoT(), map[string]string{
				"25 Tasks/task.md": "hello",
			})
			binDir := GinkgoT().TempDir()
			script := "#!/bin/sh\n" +
				"if [ \"$1\" = \"cat-file\" ] && [ \"$2\" = \"--batch\" ]; then\n" +
				"  cat >/dev/null\n" +
				"  echo 'fatal: injected cat-file failure' >&2\n" +
				"  exit 1\n" +
				"fi\n" +
				"exec " + shellQuote(realGit) + " \"$@\"\n"
			Expect(
				os.WriteFile(filepath.Join(binDir, "git"), []byte(script), 0o700),
			).To(Succeed(), "write fake git")
			GinkgoT().Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
			_, err = git.ReadFolderFilesForTest(ctx, repoPath, repoHead, []string{target})
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("cat-file batch read folder files"))
			Expect(err.Error()).To(ContainSubstring("fatal: injected cat-file failure"))
		})

		It("reads present and absent paths from a real repo in one batch", func() {
			repoPath, repoHead := newSmallIndexRepo(GinkgoT(), map[string]string{
				"25 Tasks/present.md": "hello",
			})
			files, err := git.ReadFolderFilesForTest(ctx, repoPath, repoHead, []string{
				"25 Tasks/present.md",
				"25 Tasks/absent.md",
			})
			Expect(err).NotTo(HaveOccurred(), "batch read")
			Expect(string(files["25 Tasks/present.md"])).To(Equal("hello"))
			_, ok := files["25 Tasks/absent.md"]
			Expect(ok).To(BeFalse(), "absent path present in result")
			files, err = git.ReadFolderFilesForTest(ctx, repoPath, repoHead, []string{"25 Tasks"})
			Expect(err).NotTo(HaveOccurred())
			Expect(files).NotTo(HaveKey("25 Tasks"))
		})
	})

	Context("sibling tolerance", func() {
		const broken = "---\ntitle: [unclosed\n---\nbody\n"
		var ctx context.Context

		BeforeEach(func() {
			ctx = context.Background()
		})

		It("tolerates broken pages without locks", func() {
			_, _, client := newLockFixtureWithFiles(GinkgoT(), map[string]string{
				"25 Tasks/broken1.md": broken,
				"25 Tasks/broken2.md": broken,
				"25 Tasks/broken3.md": broken,
			})
			_, err := client.TakeLock(
				ctx,
				"25 Tasks/task.md",
				lockTestRequest("lock-1"),
			)
			Expect(err).NotTo(HaveOccurred(), "TakeLock with broken siblings without locks")
		})

		It("blocks on a broken page with a readable live lock", func() {
			sibling := "---\ntitle: [unclosed\n" +
				"lock_id: \"sibling-lock\"\n" +
				"lock_valid_until: \"2099-01-01T00:00:00Z\"\n" +
				"lock_keys: [\"pr/o/r/1\"]\n---\nbody\n"
			_, _, client := newLockFixtureWithFiles(GinkgoT(), map[string]string{
				"25 Tasks/broken.md": sibling,
			})
			_, err := client.TakeLock(
				ctx,
				"25 Tasks/task.md",
				lockTestRequest("lock-1", "pr/o/r/1"),
			)
			var held *git.LockHeldError
			Expect(errors.As(err, &held)).To(BeTrue(), "expected LockHeldError, got %v", err)
			Expect(held.LockID).To(Equal("sibling-lock"))
		})

		It("blocks only itself on a broken page with unreadable keys", func() {
			logs := captureSlog(GinkgoT())
			sibling := "---\ntitle: [unclosed\n" +
				"lock_id: \"sibling-lock\"\n" +
				"lock_valid_until: \"2099-01-01T00:00:00Z\"\n" +
				"lock_keys: [unclosed\n---\nbody\n"
			_, _, client := newLockFixtureWithFiles(GinkgoT(), map[string]string{
				"25 Tasks/broken.md": sibling,
			})
			_, err := client.TakeLock(
				ctx,
				"25 Tasks/task.md",
				lockTestRequest("lock-1"),
			)
			Expect(err).NotTo(HaveOccurred(), "take on another page blocked by unreadable sibling")
			Expect(logs.String()).To(ContainSubstring(
				"git-rest: sibling page with unreadable lock keys blocks only itself",
			))
			Expect(logs.String()).To(ContainSubstring("25 Tasks/broken.md"))
			_, err = client.TakeLock(
				ctx,
				"25 Tasks/broken.md",
				lockTestRequest("lock-2", "task/broken"),
			)
			Expect(errors.Is(err, git.ErrMissingFrontmatter)).To(
				BeTrue(),
				"take of broken page: expected ErrMissingFrontmatter, got %v",
				err,
			)
		})

		It("warns about skipped pages once per head", func() {
			logs := captureSlog(GinkgoT())
			_, _, client := newLockFixtureWithFiles(GinkgoT(), map[string]string{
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
				Expect(errors.As(err, new(*git.LockHeldError))).To(
					BeTrue(),
					"take %d: expected LockHeldError, got %v",
					i,
					err,
				)
			}
			Expect(
				strings.Count(logs.String(), "unreadable task pages without lock fields skipped"),
			).To(Equal(1), "expected 1 skip warning:\n%s", logs.String())
			Expect(logs.String()).To(ContainSubstring("count=3"))
		})
	})

	Context("ignores other folders", func() {
		var ctx context.Context

		BeforeEach(func() {
			ctx = context.Background()
		})

		It("scopes locks to the folder", func() {
			_, _, client := newLockFixtureWithFiles(GinkgoT(), map[string]string{
				"25 Tasks/locked.md": lockedTaskContent("lock-25", "pr/o/r/1"),
				"26 Other/task.md":   "---\ntitle: Other\n---\nbody\n",
			})
			_, err := client.TakeLock(
				ctx,
				"26 Other/task.md",
				lockTestRequest("take-other", "pr/o/r/1"),
			)
			Expect(err).NotTo(HaveOccurred(), "take in other folder blocked")
			_, err = client.TakeLock(
				ctx,
				"25 Tasks/task.md",
				lockTestRequest("take-same", "pr/o/r/1"),
			)
			var held *git.LockHeldError
			Expect(errors.As(err, &held)).To(
				BeTrue(),
				"expected LockHeldError in same folder, got %v",
				err,
			)
			Expect(held.LockID).To(Equal("lock-25"))
		})

		It("handles the root folder", func() {
			repoPath, head := newSmallIndexRepo(GinkgoT(), map[string]string{
				"a.md":     lockedTaskContent("root-lock", "task/root"),
				"b.md":     "---\ntitle: B\n---\nbody\n",
				"sub/c.md": lockedTaskContent("sub-lock", "task/sub"),
			})
			reads := 0
			handle := git.NewLockIndexTestHandle(repoPath, &reads)
			locks, err := handle.Check(ctx, head, ".")
			Expect(err).NotTo(HaveOccurred(), "root check")
			Expect(locks).To(HaveLen(1), "root check stored locks: %#v", locks)
			Expect(locks["a.md"].LockID).To(Equal("root-lock"))
		})

		It("reads non-ASCII filenames incrementally", func() {
			repoPath, head := newSmallIndexRepo(GinkgoT(), map[string]string{
				"25 Tasks/normal.md":   "---\ntitle: Normal\n---\nbody\n",
				"25 Tasks/übung-任务.md": "---\ntitle: Unicode\n---\nbody\n",
			})
			reads := 0
			handle := git.NewLockIndexTestHandle(repoPath, &reads)
			_, err := handle.Check(ctx, head, "25 Tasks")
			Expect(err).NotTo(HaveOccurred(), "first check")
			newHead := commitIndexChanges(GinkgoT(), repoPath, map[string]string{
				"25 Tasks/übung-任务.md": lockedTaskContent("unicode-lock", "task/unicode"),
			}, nil)
			before := reads
			locks, err := handle.Check(ctx, newHead, "25 Tasks")
			Expect(err).NotTo(HaveOccurred(), "incremental check")
			Expect(reads - before).To(Equal(1))
			Expect(locks["25 Tasks/übung-任务.md"].LockID).To(Equal("unicode-lock"))
			Expect(handle.FullReads()).To(Equal(1))
		})
	})
})
