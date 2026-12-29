// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package git

import (
	"bytes"
	"context"
	"log/slog"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// pushTimingKey is the context key under which a pushTiming pointer travels
// from an operation's entry down to its push.
type pushTimingKey struct{}

// pushTiming carries the repository-lock wait of one operation. It is shared
// by pointer from the operation entry to every lock acquisition and push on
// that operation's context. measured makes the wait record once per operation,
// so a retry loop does not overwrite the first wait with a later one.
type pushTiming struct {
	mu       sync.Mutex
	lockWait time.Duration
	measured bool
	observed bool
}

// withPushTiming attaches a fresh pushTiming to ctx and returns both the new
// context and the timing pointer. Callers read the pointer back through
// pushTimingFromContext, so the second result is part of the pinned signature.
//
//nolint:unparam // signature pinned by the push-timing contract
func withPushTiming(ctx context.Context) (context.Context, *pushTiming) {
	timing := &pushTiming{}
	return context.WithValue(ctx, pushTimingKey{}, timing), timing
}

// pushTimingFromContext returns the pushTiming attached to ctx, or nil when
// none is attached.
func pushTimingFromContext(ctx context.Context) *pushTiming {
	timing, _ := ctx.Value(pushTimingKey{}).(*pushTiming)
	return timing
}

// recordLockWait stores d as the operation's lock wait when none has been
// recorded yet. A nil timing is a no-op.
func (t *pushTiming) recordLockWait(d time.Duration) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.measured {
		return
	}
	t.lockWait = d
	t.measured = true
}

// takeLockWait returns the recorded lock wait once per operation and whether
// this call is the one that should observe it. A retry loop calls runPushOnce
// per attempt; observing the same wait on every attempt would double-count the
// lock wait in the histogram. A nil timing observes 0 on every push, as before.
func (t *pushTiming) takeLockWait() (time.Duration, bool) {
	if t == nil {
		return 0, true
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.observed {
		return 0, false
	}
	t.observed = true
	return t.lockWait, true
}

// recordLockWaitForContext records d on the context's pushTiming when one is
// attached.
func recordLockWaitForContext(ctx context.Context, d time.Duration) {
	pushTimingFromContext(ctx).recordLockWait(d)
}

// filterLocaleEnv drops any inherited LC_ALL/LANG entries so the caller can
// pin the locale without a duplicate key shadowing it.
func filterLocaleEnv(env []string) []string {
	out := make([]string, 0, len(env))
	for _, entry := range env {
		if strings.HasPrefix(entry, "LC_ALL=") || strings.HasPrefix(entry, "LANG=") {
			continue
		}
		out = append(out, entry)
	}
	return out
}

// pushTrace2Env turns on git's trace2 perf output for the push subprocess so
// the transport regions and the pack-objects child are written to the push
// output the writer timestamps.
const pushTrace2Env = "GIT_TRACE2_PERF=1"

// filterTrace2Env drops any inherited GIT_TRACE2* entries so the push's own
// trace2 setting cannot be shadowed by a duplicate key from the environment.
func filterTrace2Env(env []string) []string {
	out := make([]string, 0, len(env))
	for _, entry := range env {
		if strings.HasPrefix(entry, "GIT_TRACE2") {
			continue
		}
		out = append(out, entry)
	}
	return out
}

// pushLine is one complete newline-terminated output line and when it arrived.
type pushLine struct {
	text string
	at   time.Time
}

// pushOutputWriter timestamps every complete output line and keeps the raw
// bytes so runPushOnce can return the combined output unchanged. The same
// writer is assigned to cmd.Stdout and cmd.Stderr, so os/exec serializes both
// pipes into it. git separates progress updates with '\r', so one recorded
// line may carry several progress segments and is timestamped when its newline
// (the completed `done.` update) arrives.
type pushOutputWriter struct {
	mu      sync.Mutex
	buf     bytes.Buffer
	partial []byte
	lines   []pushLine
	now     func() time.Time
}

// newPushOutputWriter returns a pushOutputWriter stamping lines with the
// injected clock, so the reply timing stays controllable in tests.
func newPushOutputWriter(now func() time.Time) *pushOutputWriter {
	return &pushOutputWriter{now: now}
}

// Write appends p to the raw output and records every complete line in p.
func (w *pushOutputWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.buf.Write(p)
	w.partial = append(w.partial, p...)
	for {
		idx := bytes.IndexByte(w.partial, '\n')
		if idx < 0 {
			break
		}
		line := string(w.partial[:idx])
		w.lines = append(w.lines, pushLine{text: line, at: w.now()})
		w.partial = w.partial[idx+1:]
	}
	return len(p), nil
}

// snapshot returns the combined raw output and the recorded lines.
func (w *pushOutputWriter) snapshot() ([]byte, []pushLine) {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := append([]byte(nil), w.buf.Bytes()...)
	lines := append([]pushLine(nil), w.lines...)
	return out, lines
}

// pushBytesSentPattern matches git's humanised `Writing objects:` pack size.
var pushBytesSentPattern = regexp.MustCompile(
	`Writing objects:.*?, ([0-9.]+) (bytes|KiB|MiB|GiB)`,
)

// parsePushBytesSent extracts the pushed pack size in bytes from a
// `Writing objects:` progress line. It returns false when no size is present.
func parsePushBytesSent(line string) (float64, bool) {
	matches := pushBytesSentPattern.FindAllStringSubmatch(line, -1)
	if len(matches) == 0 {
		return 0, false
	}
	// A recorded line may hold several '\r'-separated progress updates; the
	// completed one is the last match.
	match := matches[len(matches)-1]
	value, err := strconv.ParseFloat(match[1], 64)
	if err != nil {
		return 0, false
	}
	switch match[2] {
	case "bytes":
		return value, true
	case "KiB":
		return value * 1024, true
	case "MiB":
		return value * 1024 * 1024, true
	case "GiB":
		return value * 1024 * 1024 * 1024, true
	default:
		return 0, false
	}
}

// findWritingObjectsLine returns the index and parsed byte size of the last
// line carrying a parseable `Writing objects:` size.
func findWritingObjectsLine(lines []pushLine) (int, float64, bool) {
	idx := -1
	var size float64
	for i, line := range lines {
		if !strings.Contains(line.text, "Writing objects:") {
			continue
		}
		if parsed, ok := parsePushBytesSent(line.text); ok {
			idx = i
			size = parsed
		}
	}
	return idx, size, idx >= 0
}

// isPushReplySegment reports whether a progress segment is the ref-update
// answer line: `To <remote>`, a ref-status line containing `->`, or
// `Everything up-to-date`.
func isPushReplySegment(segment string) bool {
	trimmed := strings.TrimSpace(segment)
	if strings.HasPrefix(trimmed, "To ") {
		return true
	}
	if strings.Contains(trimmed, "->") {
		return true
	}
	return strings.Contains(trimmed, "Everything up-to-date")
}

// findReplyTimestamp returns the arrival time of the first ref-update answer
// line at or after start.
func findReplyTimestamp(lines []pushLine, start int) (time.Time, bool) {
	for i := start; i < len(lines); i++ {
		for _, segment := range strings.Split(lines[i].text, "\r") {
			if isPushReplySegment(segment) {
				return lines[i].at, true
			}
		}
	}
	return time.Time{}, false
}

// runPushOnce runs one `git push` invocation with --progress, records the
// four-part push metric and returns its combined output and raw command error.
// Every push path routes through this helper so the metric covers every push.
func (g *git) runPushOnce(ctx context.Context, args ...string) ([]byte, error) {
	cluster := g.cluster
	if cluster == "" {
		cluster = "unknown"
	}
	branch := "unknown"
	if b, err := g.servedBranch(ctx); err == nil && b != "" {
		branch = b
	}
	pushArgs := args
	if len(args) > 0 && args[0] == "push" {
		pushArgs = append([]string{args[0], "--progress"}, args[1:]...)
	}
	now := func() time.Time { return time.Time(g.currentDateTimeGetter.Now()) }
	writer := newPushOutputWriter(now)
	start := now()
	// #nosec G204 -- binary is hardcoded to "git"; args are internal subcommands, not user input
	cmd := exec.CommandContext(ctx, "git", pushArgs...)
	cmd.Dir = g.repoPath
	cmd.WaitDelay = gitWaitDelay
	configureProcessGroup(cmd)
	// LC_ALL=C pins git's progress and answer lines to English, which the
	// bytes-sent and reply parsers match. GIT_TRACE2_PERF=1 makes git emit its
	// trace2 perf regions (transport_push, get_refs_list, push_refs, the
	// pack-objects child, enumerate-objects) to the same stderr the push output
	// writer timestamps, so the per-line log shows where the push time went.
	cmd.Env = append(
		filterLocaleEnv(filterTrace2Env(g.childEnv())),
		"LC_ALL=C", "LANG=C", pushTrace2Env,
	)
	cmd.Stdout = writer
	cmd.Stderr = writer
	err := cmd.Run()
	gitRun := now().Sub(start)
	if err != nil {
		slog.WarnContext(ctx, "git-rest: push failed",
			"operation", "push", "result", "error", "error", err, "duration", gitRun)
	} else {
		slog.InfoContext(ctx, "git-rest: push succeeded",
			"operation", "push", "result", "ok", "duration", gitRun)
	}
	out, lines := writer.snapshot()
	logPushOutputLines(ctx, start, lines)

	lockWait, observeLockWait := pushTimingFromContext(ctx).takeLockWait()
	bytesSent, reply := recordPushParts(ctx, cluster, branch, lines)
	if observeLockWait {
		g.metrics.ObservePushLockWait(cluster, branch, lockWait.Seconds())
	}
	g.metrics.ObservePushGitRun(cluster, branch, gitRun.Seconds())
	g.metrics.ObservePushBytesSent(cluster, branch, bytesSent)
	g.metrics.ObservePushReply(cluster, branch, reply.Seconds())
	return out, err
}

// logPushOutputLines logs every captured push output line with its arrival
// offset from the push start, so one push shows how long each phase took:
// Enumerating objects, Counting objects, Compressing objects, Writing objects,
// the remote's processing (remote: lines) and the ref-update reply. stdout and
// stderr share the writer, so the remote: lines and the final reply are
// included. A line is timestamped when its newline arrives, so the offset of
// each `done.` line marks the end of that phase.
func logPushOutputLines(ctx context.Context, start time.Time, lines []pushLine) {
	for _, line := range lines {
		slog.InfoContext(
			ctx,
			"git-rest: push output",
			"offset_ms", line.at.Sub(start).Milliseconds(),
			"line", line.text,
		)
	}
}

// recordPushParts parses the pushed pack size and the reply interval from the
// push output, logs a WARN when either is unavailable, and returns both. The
// reply is clamped to zero when the timestamps are out of order.
func recordPushParts(
	ctx context.Context,
	cluster, branch string,
	lines []pushLine,
) (float64, time.Duration) {
	writingIdx, bytesSent, bytesOK := findWritingObjectsLine(lines)
	if !bytesOK {
		// A ref deletion pushes no pack: git prints only the deletion line, so
		// observing 0 for both parts is the expected outcome, not a WARN.
		for _, line := range lines {
			if strings.Contains(line.text, "[deleted]") {
				return 0, 0
			}
		}
		slog.WarnContext(
			ctx,
			"git-rest: push output missing Writing objects pack size; observing 0",
			"cluster", cluster,
			"branch", branch,
		)
		return 0, 0
	}
	var reply time.Duration
	replyAt, replyOK := findReplyTimestamp(lines, writingIdx+1)
	if !replyOK {
		slog.WarnContext(
			ctx,
			"git-rest: push output missing ref-update answer; observing reply 0",
			"cluster", cluster,
			"branch", branch,
		)
		return bytesSent, 0
	}
	reply = replyAt.Sub(lines[writingIdx].at)
	if reply < 0 {
		reply = 0
	}
	return bytesSent, reply
}
