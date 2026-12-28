// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package git_test

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	libtime "github.com/bborbe/time"

	"github.com/bborbe/git-rest/pkg/git"
)

// installBlockingPreReceive installs a pre-receive hook on the bare origin that
// sleeps past a 10 s pull context and rejects updates to refs/heads/main, while
// allowing any other ref (notably refs/heads/rescue/*) immediately.
func installBlockingPreReceive(t *testing.T, bare string) {
	t.Helper()
	hooksDir := filepath.Join(bare, "hooks")
	if err := os.MkdirAll(hooksDir, 0750); err != nil {
		t.Fatalf("mkdir hooks: %v", err)
	}
	// The loop bounds the block at 15 s (75 * 0.2 s), long enough to outlast the
	// whole 10 s pull context. It also stops as soon as the pushing client is
	// gone: killing the local git push leaves receive-pack (and this hook)
	// orphaned, holding the caller's stderr pipe open until the sleep ends. The
	// ancestor poll keeps the cut-flush timing observable without weakening the
	// 15 s bound.
	script := "#!/bin/sh\n" +
		"input=$(cat)\n" +
		"case \"$input\" in\n" +
		"  *refs/heads/main*)\n" +
		"    gp=$(ps -o ppid= -p \"$PPID\" 2>/dev/null | tr -d ' ')\n" +
		"    gpp=$(ps -o ppid= -p \"$gp\" 2>/dev/null | tr -d ' ')\n" +
		"    i=0\n" +
		"    while [ \"$i\" -lt 75 ]; do\n" +
		"      if [ -n \"$gpp\" ] && ! ps -p \"$gpp\" >/dev/null 2>&1; then\n" +
		"        exit 1\n" +
		"      fi\n" +
		"      sleep 0.2\n" +
		"      i=$((i+1))\n" +
		"    done\n" +
		"    echo \"remote rejected: refs/heads/main is locked\" >&2\n" +
		"    exit 1\n" +
		"    ;;\n" +
		"esac\n" +
		"exit 0\n"
	if err := os.WriteFile(filepath.Join(hooksDir, "pre-receive"), []byte(script), 0750); err != nil {
		t.Fatalf("write pre-receive hook: %v", err)
	}
	// Point the bare remote at its OWN hooks directory. A global core.hooksPath
	// (set on this host to ~/.git-hooks) otherwise overrides $GIT_DIR/hooks, the
	// hook never runs, and the push succeeds instead of stalling — the same guard
	// installPreReceiveRejection and the coalesce fixtures already carry.
	mustGit(t, bare, "config", "core.hooksPath", "hooks")
}

// installFirstPushRejection installs a pre-receive hook that rejects the FIRST
// push to refs/heads/main after stalling past the flush deadline and accepts
// every later push. The flush's push is the one that is cut; the pull's own
// delivery push in the same cycle succeeds, so Pull returns without error on a
// correct build. The sentinel is created by the hook itself.
func installFirstPushRejection(t *testing.T, bare string) {
	t.Helper()
	hooksDir := filepath.Join(bare, "hooks")
	if err := os.MkdirAll(hooksDir, 0o750); err != nil {
		t.Fatalf("mkdir hooks: %v", err)
	}
	sentinel := shellQuote(filepath.Join(bare, "first-push-rejected"))
	script := "#!/bin/sh\n" +
		"input=$(cat)\n" +
		"case \"$input\" in\n" +
		"  *refs/heads/main*)\n" +
		"    if [ -f " + sentinel + " ]; then exit 0; fi\n" +
		"    : > " + sentinel + "\n" +
		"    gp=$(ps -o ppid= -p \"$PPID\" 2>/dev/null | tr -d ' ')\n" +
		"    gpp=$(ps -o ppid= -p \"$gp\" 2>/dev/null | tr -d ' ')\n" +
		"    i=0\n" +
		"    while [ \"$i\" -lt 75 ]; do\n" +
		"      if [ -n \"$gpp\" ] && ! ps -p \"$gpp\" >/dev/null 2>&1; then\n" +
		"        exit 1\n" +
		"      fi\n" +
		"      sleep 0.2\n" +
		"      i=$((i+1))\n" +
		"    done\n" +
		"    echo \"remote rejected: first push\" >&2\n" +
		"    exit 1\n" +
		"    ;;\n" +
		"esac\n" +
		"exit 0\n"
	if err := os.WriteFile(filepath.Join(hooksDir, "pre-receive"), []byte(script), 0o750); err != nil {
		t.Fatalf("write pre-receive hook: %v", err)
	}
	mustGit(t, bare, "config", "core.hooksPath", "hooks")
}

// captureSlogLogsAtDebug is captureSlogLogs with a handler that emits Debug.
func captureSlogLogsAtDebug() (*bytes.Buffer, func()) {
	buf := &bytes.Buffer{}
	prev := slog.Default()
	slog.SetDefault(
		slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug})),
	)
	return buf, func() { slog.SetDefault(prev) }
}

// budgetLinePattern captures the three pre-formatted key=value pairs of the
// per-cycle budget line.
var budgetLinePattern = regexp.MustCompile(
	`git-rest: pull budget pull_start=([^\s"]+) pull_deadline=([^\s"]+) flush_timeout=([^\s"]+)`,
)

// TestFlushBudgetLine proves Pull logs exactly one budget line per cycle, and
// that the flush budget it reports is the configured flush timeout — its own
// budget, independent of the pull deadline — rather than a third of the pull
// budget.
func TestFlushBudgetLine(t *testing.T) {
	client, _, _ := newCoalesceFixture(t, git.CoalesceConfig{
		Enabled:  true,
		Delay:    time.Hour,
		MaxDelay: time.Hour,
	})

	buf, restore := captureSlogLogs()
	defer restore()

	ctx, cancel := context.WithTimeout(context.Background(), 9*time.Second)
	defer cancel()
	if err := client.Pull(ctx); err != nil {
		t.Fatalf("pull: %v", err)
	}

	if got := strings.Count(buf.String(), "git-rest: pull budget"); got != 1 {
		t.Fatalf("want exactly 1 budget line, got %d in %q", got, buf.String())
	}
	match := budgetLinePattern.FindStringSubmatch(buf.String())
	if match == nil {
		t.Fatalf("budget line not found in %q", buf.String())
	}
	pullStart, err := time.Parse(time.RFC3339Nano, match[1])
	if err != nil {
		t.Fatalf("parse pull_start %q: %v", match[1], err)
	}
	pullDeadline, err := time.Parse(time.RFC3339Nano, match[2])
	if err != nil {
		t.Fatalf("parse pull_deadline %q: %v", match[2], err)
	}
	flushTimeout, err := time.ParseDuration(match[3])
	if err != nil {
		t.Fatalf("parse flush_timeout %q: %v", match[3], err)
	}
	if flushTimeout <= pullDeadline.Sub(pullStart) {
		t.Fatalf(
			"flush timeout %v is not longer than the pull budget %v — the flush must not be bound by the pull deadline",
			flushTimeout,
			pullDeadline.Sub(pullStart),
		)
	}

	debugBuf, debugRestore := captureSlogLogsAtDebug()
	defer debugRestore()
	if err := client.Pull(context.Background()); err != nil {
		t.Fatalf("pull without deadline: %v", err)
	}
	if !strings.Contains(debugBuf.String(), "pull_deadline=none") {
		t.Fatalf("want pull_deadline=none in %q", debugBuf.String())
	}
}

// installSlowAcceptPreReceive installs a pre-receive hook on the bare origin
// that sleeps delay and then accepts the push, so the flush's push takes
// longer than a short pull context while still succeeding on its own budget.
func installSlowAcceptPreReceive(t *testing.T, bare string, delay time.Duration) {
	t.Helper()
	hooksDir := filepath.Join(bare, "hooks")
	if err := os.MkdirAll(hooksDir, 0o750); err != nil {
		t.Fatalf("mkdir hooks: %v", err)
	}
	seconds := delay.Seconds()
	script := "#!/bin/sh\n" +
		"sleep " + strconv.FormatFloat(seconds, 'f', 3, 64) + "\n" +
		"exit 0\n"
	if err := os.WriteFile(filepath.Join(hooksDir, "pre-receive"), []byte(script), 0o750); err != nil {
		t.Fatalf("write pre-receive hook: %v", err)
	}
	mustGit(t, bare, "config", "core.hooksPath", "hooks")
}

// TestFlushSurvivesPullDeadline proves the pre-pull flush is not bound by the
// pull deadline: a pull whose context expires while the flush's push is still
// in flight returns at its deadline, and the flush keeps running on its own
// budget and lands the commit.
func TestFlushSurvivesPullDeadline(t *testing.T) {
	client, _, _, bare := newCoalesceFixtureWithMetricsAndOptions(t, git.CoalesceConfig{
		Enabled:  true,
		Delay:    time.Hour,
		MaxDelay: time.Hour,
	})
	ctx := context.Background()
	if err := client.WriteFile(ctx, "notes/x.md", []byte("L")); err != nil {
		t.Fatalf("write: %v", err)
	}
	installSlowAcceptPreReceive(t, bare, 2*time.Second)

	buf, restore := captureSlogLogs()
	defer restore()

	pullCtx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	started := time.Now()
	if err := client.Pull(pullCtx); err != nil {
		t.Fatalf("pull: %v, logs:\n%s", err, buf.String())
	}
	if elapsed := time.Since(started); elapsed > 1500*time.Millisecond {
		t.Fatalf("pull blocked on the flush for %v; want it to return at its deadline", elapsed)
	}
	if !strings.Contains(
		buf.String(),
		"git-rest: pull skipped: flush still running at pull deadline",
	) {
		t.Fatalf("want pull-skipped log, logs:\n%s", buf.String())
	}

	landed := waitFor(t, 15*time.Second, func() bool {
		return strings.Contains(
			mustGit(t, bare, "log", "--format=%s", "main"),
			"git-rest: update notes/x.md",
		)
	})
	if !landed {
		t.Fatalf("flush did not land after the pull deadline, logs:\n%s", buf.String())
	}
	git.WaitBackgroundFlushForTest(client)
	if strings.Contains(buf.String(), "git-rest: flush deadline exceeded") {
		t.Fatalf("flush was cut at its own deadline, logs:\n%s", buf.String())
	}
}

// TestFlushPendingRespectsDeadlineDuringBackgroundFlush proves a caller with its
// own deadline (the SIGTERM shutdown flush) is not blocked past that deadline
// while a background flush holds the repository mutex.
func TestFlushPendingRespectsDeadlineDuringBackgroundFlush(t *testing.T) {
	client, _, _, bare := newCoalesceFixtureWithMetricsAndOptions(t, git.CoalesceConfig{
		Enabled:  true,
		Delay:    time.Hour,
		MaxDelay: time.Hour,
	})
	ctx := context.Background()
	if err := client.WriteFile(ctx, "notes/x.md", []byte("L")); err != nil {
		t.Fatalf("write: %v", err)
	}
	installSlowAcceptPreReceive(t, bare, 2*time.Second)

	pullCtx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if err := client.Pull(pullCtx); err != nil {
		t.Fatalf("pull: %v", err)
	}

	flushCtx, flushCancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer flushCancel()
	started := time.Now()
	if err := client.FlushPending(flushCtx); err == nil {
		t.Fatal(
			"want FlushPending to fail at its deadline while the background flush holds the mutex",
		)
	}
	if elapsed := time.Since(started); elapsed > 1500*time.Millisecond {
		t.Fatalf("FlushPending blocked for %v past its 200ms deadline", elapsed)
	}

	landed := waitFor(t, 15*time.Second, func() bool {
		return strings.Contains(
			mustGit(t, bare, "log", "--format=%s", "main"),
			"git-rest: update notes/x.md",
		)
	})
	if !landed {
		t.Fatal("background flush did not land after FlushPending returned")
	}
	git.WaitBackgroundFlushForTest(client)
}

// TestWriteFileRespectsDeadlineDuringBackgroundFlush proves the background flush
// releases the repository mutex before its push: a write whose context has a
// 200 ms deadline acquires the mutex, stages the file and enqueues it
// immediately while the flush push is parked in the slow hook. It no longer
// blocks behind the flush push, and the new write stays pending for the next
// flush.
func TestWriteFileRespectsDeadlineDuringBackgroundFlush(t *testing.T) {
	client, fake, _, bare := newCoalesceFixtureWithMetricsAndOptions(t, git.CoalesceConfig{
		Enabled:  true,
		Delay:    time.Hour,
		MaxDelay: time.Hour,
	})
	ctx := context.Background()
	if err := client.WriteFile(ctx, "notes/x.md", []byte("L")); err != nil {
		t.Fatalf("write: %v", err)
	}
	installSlowAcceptPreReceive(t, bare, 2*time.Second)

	pullCtx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if err := client.Pull(pullCtx); err != nil {
		t.Fatalf("pull: %v", err)
	}

	writeCtx, writeCancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer writeCancel()
	started := time.Now()
	if err := client.WriteFile(writeCtx, "notes/y.md", []byte("M")); err != nil {
		t.Fatalf(
			"WriteFile while the background flush push is parked: %v; want it to stage and enqueue",
			err,
		)
	}
	if elapsed := time.Since(started); elapsed > 1500*time.Millisecond {
		t.Fatalf("WriteFile blocked for %v behind the parked background flush push", elapsed)
	}

	landed := waitFor(t, 15*time.Second, func() bool {
		return strings.Contains(
			mustGit(t, bare, "log", "--format=%s", "main"),
			"git-rest: update notes/x.md",
		)
	})
	if !landed {
		t.Fatal("background flush did not land after WriteFile returned")
	}
	git.WaitBackgroundFlushForTest(client)
	if got := lockPriorityPendingCount(fake); got != 1 {
		t.Fatalf("pending count after background flush = %d, want 1 (notes/y.md)", got)
	}
}

// TestFlushDeadlineCut proves a flush that cannot finish is cut at its own
// deadline, retains its commit and clears the pending set, and does not fail
// the pull: the pull delivers the retained commit in the same cycle.
func TestFlushDeadlineCut(t *testing.T) {
	client, fake, work, bare := newCoalesceFixtureWithMetricsAndOptions(t, git.CoalesceConfig{
		Enabled:  true,
		Delay:    time.Hour,
		MaxDelay: time.Hour,
	}, git.WithFlushTimeout(libtime.Duration(1*time.Second)))
	ctx := context.Background()
	if err := client.WriteFile(ctx, "tasks/x.md", []byte("L")); err != nil {
		t.Fatalf("write: %v", err)
	}
	installFirstPushRejection(t, bare)

	buf, restore := captureSlogLogs()
	defer restore()

	pullCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	started := time.Now()
	err := client.Pull(pullCtx)
	elapsed := time.Since(started)

	if err != nil {
		t.Fatalf("pull after cut flush: %v, logs:\n%s", err, buf.String())
	}
	if got := strings.TrimSpace(
		mustGit(t, work, "log", "-1", "--format=%s"),
	); got != "git-rest: create tasks/x.md" {
		t.Fatalf("want retained commit at HEAD, got %q, logs:\n%s", got, buf.String())
	}
	if status := strings.TrimSpace(
		mustGit(t, work, "status", "--porcelain"),
	); status != "" {
		t.Fatalf("want clean work tree, got %q, logs:\n%s", status, buf.String())
	}
	if got := strings.TrimSpace(
		mustGit(t, work, "rev-list", "--count", "origin/main..HEAD"),
	); got != "0" {
		t.Fatalf("want retained commit delivered, ahead=%q, logs:\n%s", got, buf.String())
	}
	subjects := originGitRestSubjects(t, bare, "main", "tasks/x.md")
	if len(subjects) != 1 || subjects[0] != "git-rest: create tasks/x.md" {
		t.Fatalf("want one create commit on origin, got %v, logs:\n%s", subjects, buf.String())
	}
	pendingCalls := fake.SetWritePendingCallCount()
	if pendingCalls == 0 {
		t.Fatal("want SetWritePending to have been called")
	}
	if got := fake.SetWritePendingArgsForCall(pendingCalls - 1); got != 0 {
		t.Fatalf("want pending count 0 after cut flush, got %d", got)
	}
	flushCalls := fake.IncWriteFlushCallCount()
	if flushCalls == 0 {
		t.Fatal("want IncWriteFlush to have been called")
	}
	if got := fake.IncWriteFlushArgsForCall(flushCalls - 1); got != "error" {
		t.Fatalf("want last flush outcome error, got %q", got)
	}
	if !strings.Contains(buf.String(), "git-rest: flush deadline exceeded") {
		t.Fatalf("want cut-off log in %q", buf.String())
	}
	// 8s, not the 6s this test carried before the retained-commit change: the
	// cut baseline is the 3.3s flush third plus the 2s gitWaitDelay drain, and the
	// pull now also delivers the retained commit in the same cycle — a push the
	// pre-fix flow never spent. The bound still discriminates: an uncut flush
	// runs into the 10s pull context (measured 13.5s with the drain), and the
	// hook stalls the first push for up to 15s. Keep it below 10s.
	if elapsed >= 8*time.Second {
		t.Fatalf("flush was not bounded: pull took %v", elapsed)
	}
}

// TestFlushHealthyRemoteUnchanged proves a flush that fits the budget still
// lands before the merge, exactly once, with no cut-off log.
func TestFlushHealthyRemoteUnchanged(t *testing.T) {
	client, _, bare := newCoalesceFixture(t, git.CoalesceConfig{
		Enabled:  true,
		Delay:    time.Hour,
		MaxDelay: time.Hour,
	})
	ctx := context.Background()

	buf, restore := captureSlogLogs()
	defer restore()

	if err := client.WriteFile(ctx, "tasks/x.md", []byte("H")); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := client.Pull(ctx); err != nil {
		t.Fatalf("pull: %v", err)
	}

	subjects := originGitRestSubjects(t, bare, "main", "tasks/x.md")
	if len(subjects) != 1 {
		t.Fatalf("want exactly 1 commit, got %d: %v", len(subjects), subjects)
	}
	pattern := regexp.MustCompile(`^git-rest: (create|update) tasks/x\.md$`)
	if !pattern.MatchString(subjects[0]) {
		t.Fatalf("unexpected subject %q", subjects[0])
	}
	if got := strings.Count(buf.String(), "git-rest: flush deadline exceeded"); got != 0 {
		t.Fatalf("want no cut-off log, got %d in %q", got, buf.String())
	}
	if !strings.Contains(buf.String(), "git-rest: flushed pending writes") {
		t.Fatalf("want flush log in %q", buf.String())
	}
}

// TestFlushCoalescingOff proves the off-switch leaves the pull path untouched.
func TestFlushCoalescingOff(t *testing.T) {
	client, _, bare := newCoalesceFixture(t, git.CoalesceConfig{Enabled: false})
	ctx := context.Background()

	buf, restore := captureSlogLogs()
	defer restore()

	// tasks/ paths require frontmatter on overwrite; the content differs so each
	// write produces a commit.
	for _, content := range []string{
		"---\nid: a\n---\nA",
		"---\nid: b\n---\nB",
	} {
		if err := client.WriteFile(ctx, "tasks/x.md", []byte(content)); err != nil {
			t.Fatalf("write %q: %v", content, err)
		}
	}
	if err := client.Pull(ctx); err != nil {
		t.Fatalf("pull: %v", err)
	}

	if got := strings.Count(buf.String(), "git-rest: flushed pending writes"); got != 0 {
		t.Fatalf("want no flush log, got %d in %q", got, buf.String())
	}
	if got := strings.Count(buf.String(), "git-rest: flush deadline exceeded"); got != 0 {
		t.Fatalf("want no cut-off log, got %d in %q", got, buf.String())
	}
	subjects := originGitRestSubjects(t, bare, "main", "tasks/x.md")
	if len(subjects) != 2 {
		t.Fatalf("want 2 commits, got %d: %v", len(subjects), subjects)
	}
}
