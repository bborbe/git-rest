// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package git_test

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	libtime "github.com/bborbe/time"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"

	"github.com/bborbe/git-rest/pkg/git"
	"github.com/bborbe/git-rest/pkg/metrics"
)

const (
	pushMetricsTaskPath      = "25 Tasks/metrics-task.md"
	pushMetricsTaskPathTwo   = "25 Tasks/metrics-task-two.md"
	pushMetricsLockTaskPath  = "25 Tasks/task.md"
	pushMetricsSeedTask      = "---\ntitle: Metrics Task\nstatus: in_progress\nphase: execution\n---\n# Task\n\nbody\n"
	pushMetricsHookSleep     = 200 * time.Millisecond
	pushMetricsLockHoldSleep = 300 * time.Millisecond
)

// pushMetricsFixture is a bare remote, a clone and a metrics-backed client.
type pushMetricsFixture struct {
	bare   string
	branch string
	client git.Git
}

// newPushMetricsFixture seeds a bare origin with a task file and returns a
// clone with a lock-enabled, metrics-backed client. hookSleep > 0 installs a
// pre-receive hook that sleeps that long before accepting the push.
func newPushMetricsFixture(
	t *testing.T,
	cluster string,
	hookSleep time.Duration,
	options ...git.GitOption,
) *pushMetricsFixture {
	t.Helper()
	root := t.TempDir()
	bare := filepath.Join(root, "origin.git")
	mustGit(t, root, "init", "--bare", bare)
	seed := filepath.Join(root, "seed")
	mustGit(t, root, "init", seed)
	configureClaimIdentity(t, seed)
	mustGit(t, seed, "checkout", "-b", "main")
	if err := os.MkdirAll(filepath.Join(seed, "25 Tasks"), 0750); err != nil {
		t.Fatalf("mkdir tasks: %v", err)
	}
	if err := os.WriteFile(
		filepath.Join(seed, "25 Tasks", "task.md"),
		[]byte(pushMetricsSeedTask),
		0600,
	); err != nil {
		t.Fatalf("write seed task: %v", err)
	}
	mustGit(t, seed, "add", "-A")
	mustGit(t, seed, "commit", "-m", "init")
	mustGit(t, seed, "remote", "add", "origin", bare)
	mustGit(t, seed, "push", "origin", "main")
	mustGit(t, bare, "symbolic-ref", "HEAD", "refs/heads/main")

	clone := filepath.Join(root, "clone")
	mustGit(t, root, "clone", bare, clone)
	configureClaimIdentity(t, clone)
	if hookSleep > 0 {
		installSleepPushHook(t, bare, hookSleep)
	}
	branch := strings.TrimSpace(mustGit(t, clone, "symbolic-ref", "--short", "HEAD"))
	allOptions := make([]git.GitOption, 0, 2+len(options))
	allOptions = append(allOptions, git.WithLockEnabled(true), git.WithCluster(cluster))
	allOptions = append(allOptions, options...)
	client := git.New(
		clone,
		metrics.NewMetrics(),
		libtime.NewCurrentDateTime(),
		"",
		git.NewMarkerResolver(clone),
		allOptions...,
	)
	return &pushMetricsFixture{
		bare:   bare,
		branch: branch,
		client: client,
	}
}

// installSleepPushHook installs a pre-receive hook that sleeps d before
// accepting the push, paired with core.hooksPath hooks.
func installSleepPushHook(t *testing.T, bare string, d time.Duration) {
	t.Helper()
	hooksDir := filepath.Join(bare, "hooks")
	if err := os.MkdirAll(hooksDir, 0o750); err != nil {
		t.Fatalf("mkdir hooks: %v", err)
	}
	hook := "#!/bin/sh\nsleep " + fmt.Sprintf("%.2f", d.Seconds()) + "\nexit 0\n"
	if err := os.WriteFile(filepath.Join(hooksDir, "pre-receive"), []byte(hook), 0o755); err != nil {
		t.Fatalf("write pre-receive hook: %v", err)
	}
	mustGit(t, bare, "config", "core.hooksPath", "hooks")
}

// pushMetricsBigContent builds a task file with a frontmatter block and a body
// of pseudo-random printable text large enough that the compressed pack stays
// above 1 KiB, so git prints the KiB form of the Writing objects line.
func pushMetricsBigContent(seed uint64) []byte {
	var b strings.Builder
	b.WriteString(
		"---\ntitle: Big Task\nstatus: in_progress\nphase: execution\n---\n# Big Task\n\n",
	)
	const alphabet = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	state := seed + 0x9e3779b97f4a7c15
	for i := 0; i < 4096; i++ {
		state ^= state << 13
		state ^= state >> 7
		state ^= state << 17
		b.WriteByte(alphabet[state%uint64(len(alphabet))])
		if i%80 == 79 {
			b.WriteByte('\n')
		}
	}
	return []byte(b.String())
}

// metricLabels returns m's label pairs as a map.
func metricLabels(m *dto.Metric) map[string]string {
	labels := make(map[string]string, len(m.GetLabel()))
	for _, l := range m.GetLabel() {
		labels[l.GetName()] = l.GetValue()
	}
	return labels
}

// metricMatchesLabels reports whether m carries exactly the given cluster and
// branch label values.
func metricMatchesLabels(m *dto.Metric, cluster, branch string) bool {
	labels := metricLabels(m)
	return labels["cluster"] == cluster && labels["branch"] == branch
}

// gatherHistogramSum returns the sample sum of the named histogram series.
func gatherHistogramSum(t *testing.T, name, cluster, branch string) (float64, bool) {
	t.Helper()
	mfs, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatalf("gather metrics: %v", err)
	}
	for _, mf := range mfs {
		if mf.GetName() != name {
			continue
		}
		for _, m := range mf.GetMetric() {
			if metricMatchesLabels(m, cluster, branch) {
				return m.GetHistogram().GetSampleSum(), true
			}
		}
	}
	return 0, false
}

// gatherCounterValue returns the value of the named counter series.
func gatherCounterValue(
	t *testing.T, name, cluster, branch, result string,
) (float64, bool) {
	t.Helper()
	mfs, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatalf("gather metrics: %v", err)
	}
	for _, mf := range mfs {
		if mf.GetName() != name {
			continue
		}
		for _, m := range mf.GetMetric() {
			if !metricMatchesLabels(m, cluster, branch) {
				continue
			}
			for _, l := range m.GetLabel() {
				if l.GetName() == "result" && l.GetValue() == result {
					return m.GetCounter().GetValue(), true
				}
			}
		}
	}
	return 0, false
}

// pushMetricSums holds the four push-metric sums for one cluster/branch.
type pushMetricSums struct {
	lockWait  float64
	gitRun    float64
	bytesSent float64
	reply     float64
}

// pushMetricSumsFor gathers the four push-metric sums, failing when any series
// is absent.
func pushMetricSumsFor(t *testing.T, cluster, branch string) pushMetricSums {
	t.Helper()
	return pushMetricSums{
		lockWait:  mustHistogram(t, "git_rest_push_lock_wait_seconds", cluster, branch),
		gitRun:    mustHistogram(t, "git_rest_push_git_run_seconds", cluster, branch),
		bytesSent: mustHistogram(t, "git_rest_push_bytes_sent", cluster, branch),
		reply:     mustHistogram(t, "git_rest_push_reply_seconds", cluster, branch),
	}
}

// mustHistogram gathers one histogram series and fails when it is absent.
func mustHistogram(t *testing.T, name, cluster, branch string) float64 {
	t.Helper()
	value, ok := gatherHistogramSum(t, name, cluster, branch)
	if !ok {
		t.Fatalf("metric %s{cluster=%q,branch=%q} not found", name, cluster, branch)
	}
	return value
}

// TestLockPushMetricsParseBytesSent table-tests the Writing objects size parser.
func TestLockPushMetricsParseBytesSent(t *testing.T) {
	cases := []struct {
		name string
		line string
		want float64
	}{
		{
			name: "bytes",
			line: "Writing objects: 100% (3/3), 285 bytes, done.",
			want: 285,
		},
		{
			name: "KiB",
			line: "Writing objects: 100% (3/3), 5.87 KiB | 5.88 MiB/s, done.",
			want: 5.87 * 1024,
		},
		{
			name: "MiB",
			line: "Writing objects: 100% (3/3), 1.23 MiB | 1.00 MiB/s, done.",
			want: 1.23 * 1024 * 1024,
		},
		{
			name: "GiB",
			line: "Writing objects: 100% (3/3), 2.0 GiB | 1.00 GiB/s, done.",
			want: 2.0 * 1024 * 1024 * 1024,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := git.ParsePushBytesSentForTest(tc.line)
			if !ok {
				t.Fatalf("parse %q: not parsed", tc.line)
			}
			if math.Abs(got-tc.want) > tc.want*1e-9+1e-6 {
				t.Fatalf("parse %q = %v, want %v", tc.line, got, tc.want)
			}
		})
	}
	if _, ok := git.ParsePushBytesSentForTest("Writing objects: 100% (1/1), done."); ok {
		t.Fatal("line without a size parsed as present")
	}
}

// TestLockPushMetricsFourPartSeries covers AC10: one push records four separate
// non-zero series and lock-wait plus git-run matches the observed duration.
func TestLockPushMetricsFourPartSeries(t *testing.T) {
	const cluster = "cluster-a"
	f := newPushMetricsFixture(t, cluster, pushMetricsHookSleep)
	content := pushMetricsBigContent(1)

	release := git.HoldRepoLockForTest(f.client)
	done := make(chan error, 1)
	t0 := time.Now()
	go func() {
		done <- f.client.WriteFile(context.Background(), pushMetricsTaskPath, content)
	}()
	if !waitFor(t, 5*time.Second, func() bool {
		ordinary, _ := git.RepoMutexWaitersForTest(f.client)
		return ordinary >= 1
	}) {
		release()
		t.Fatal("WriteFile did not queue on the repository mutex")
	}
	time.AfterFunc(pushMetricsLockHoldSleep, release)
	if err := <-done; err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	elapsed := time.Since(t0)

	sums := pushMetricSumsFor(t, cluster, f.branch)
	t.Logf(
		"push metrics: lock_wait_s=%.6f git_run_s=%.6f bytes_sent=%.0f reply_s=%.6f",
		sums.lockWait, sums.gitRun, sums.bytesSent, sums.reply,
	)
	if sums.lockWait <= 0 || sums.gitRun <= 0 || sums.reply <= 0 {
		t.Fatalf("expected non-zero lock_wait/git_run/reply, got %+v", sums)
	}
	if sums.bytesSent <= 1024 {
		t.Fatalf("bytes_sent = %.0f, want > 1024 (KiB form)", sums.bytesSent)
	}
	totalPush := sums.lockWait + sums.gitRun
	t.Logf(
		"push total: lock_wait+git_run=%.6fs observed=%.6fs",
		totalPush, elapsed.Seconds(),
	)
	if math.Abs(totalPush-elapsed.Seconds()) > 0.5 {
		t.Fatalf(
			"lock_wait+git_run = %.3fs, observed total = %.3fs (diff > 0.5s)",
			totalPush,
			elapsed.Seconds(),
		)
	}
}

// TestLockPushMetricsLockWaitRisesOtherPartsUnchanged covers AC10's second
// part: holding the mutex raises the lock-wait sum while the other three stay
// in the baseline range.
func TestLockPushMetricsLockWaitRisesOtherPartsUnchanged(t *testing.T) {
	const cluster = "cluster-wait-rises"
	f := newPushMetricsFixture(t, cluster, pushMetricsHookSleep)

	if err := f.client.WriteFile(
		context.Background(),
		pushMetricsTaskPath,
		pushMetricsBigContent(2),
	); err != nil {
		t.Fatalf("baseline WriteFile: %v", err)
	}
	baseline := pushMetricSumsFor(t, cluster, f.branch)

	release := git.HoldRepoLockForTest(f.client)
	done := make(chan error, 1)
	go func() {
		done <- f.client.WriteFile(
			context.Background(),
			pushMetricsTaskPathTwo,
			pushMetricsBigContent(3),
		)
	}()
	if !waitFor(t, 5*time.Second, func() bool {
		ordinary, _ := git.RepoMutexWaitersForTest(f.client)
		return ordinary >= 1
	}) {
		release()
		t.Fatal("second WriteFile did not queue on the repository mutex")
	}
	time.AfterFunc(pushMetricsLockHoldSleep, release)
	if err := <-done; err != nil {
		t.Fatalf("second WriteFile: %v", err)
	}
	second := pushMetricSumsFor(t, cluster, f.branch)
	// The histogram sums are cumulative: subtract the baseline to get the
	// second push's own observation.
	secondPush := pushMetricSums{
		lockWait:  second.lockWait - baseline.lockWait,
		gitRun:    second.gitRun - baseline.gitRun,
		bytesSent: second.bytesSent - baseline.bytesSent,
		reply:     second.reply - baseline.reply,
	}
	t.Logf(
		"baseline=%+v second=%+v secondPush=%+v",
		baseline, second, secondPush,
	)

	if secondPush.lockWait < 0.15 || secondPush.lockWait > 1.5 {
		t.Fatalf(
			"lock_wait delta = %.3fs, want ~%.2fs",
			secondPush.lockWait,
			pushMetricsLockHoldSleep.Seconds(),
		)
	}
	tolerance := pushMetricsHookSleep.Seconds() + 0.05
	if delta := secondPush.gitRun - baseline.gitRun; delta > tolerance {
		t.Fatalf("git_run delta = %.3fs, want <= %.3fs", delta, tolerance)
	}
	if delta := secondPush.reply - baseline.reply; delta > tolerance {
		t.Fatalf("reply delta = %.3fs, want <= %.3fs", delta, tolerance)
	}
	if delta := math.Abs(secondPush.bytesSent - baseline.bytesSent); delta > 2*baseline.bytesSent {
		t.Fatalf(
			"bytes_sent delta = %.0f, want <= %.0f",
			delta,
			2*baseline.bytesSent,
		)
	}
}

// TestLockAttemptsCounter covers AC16: each of the five lock-attempt outcomes
// is counted with the configured cluster and the served branch.
func TestLockAttemptsCounter(t *testing.T) {
	const cluster = "cluster-attempts"
	ctx := context.Background()

	wonFixture := newPushMetricsFixture(t, cluster, 0)
	if _, err := wonFixture.client.TakeLock(
		ctx,
		pushMetricsLockTaskPath,
		lockTestRequest("lock-won"),
	); err != nil {
		t.Fatalf("winning TakeLock: %v", err)
	}
	_, heldErr := wonFixture.client.TakeLock(
		ctx,
		pushMetricsLockTaskPath,
		lockTestRequest("lock-held"),
	)
	var held *git.LockHeldError
	if !errors.As(heldErr, &held) {
		t.Fatalf("second TakeLock: expected *LockHeldError, got %v", heldErr)
	}

	rejectFixture := newPushMetricsFixture(
		t,
		cluster,
		0,
		git.WithLockBackoffForTest(func(int) time.Duration { return time.Millisecond }),
	)
	installRejectAllPushHook(t, rejectFixture.bare, filepath.Join(t.TempDir(), "rejected.log"))
	if _, err := rejectFixture.client.TakeLock(
		ctx,
		pushMetricsLockTaskPath,
		lockTestRequest("lock-rejected"),
	); !errors.Is(err, git.ErrLockConflict) {
		t.Fatalf("rejected TakeLock: expected ErrLockConflict, got %v", err)
	}

	runLostReplyTake(t, cluster)

	branch := wonFixture.branch
	for _, result := range []string{"won", "rejected", "held", "exhausted", "lost_reply"} {
		value, ok := gatherCounterValue(
			t, "git_rest_lock_attempts_total", cluster, branch, result,
		)
		if !ok || value <= 0 {
			t.Fatalf("result=%s value=%v found=%v, want > 0", result, value, ok)
		}
	}
	assertLockAttemptSeries(t, cluster, branch)
}

// runLostReplyTake drives the lost_reply outcome with a git shim that lets the
// push land and then reports a timeout.
func runLostReplyTake(t *testing.T, cluster string) {
	t.Helper()
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatalf("locate git: %v", err)
	}
	f := newPushMetricsFixture(t, cluster, 0)
	shimDir := t.TempDir()
	script := "#!/bin/sh\n" +
		"if [ \"$1\" = \"push\" ]; then\n" +
		"  " + shellQuote(realGit) + " \"$@\"\n" +
		"  echo \"fatal: the remote end hung up unexpectedly (timed out)\" >&2\n" +
		"  exit 128\n" +
		"fi\n" +
		"exec " + shellQuote(realGit) + " \"$@\"\n"
	if err := os.WriteFile(filepath.Join(shimDir, "git"), []byte(script), 0o755); err != nil {
		t.Fatalf("write git shim: %v", err)
	}
	t.Setenv("PATH", shimDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	result, takeErr := f.client.TakeLock(
		context.Background(),
		pushMetricsLockTaskPath,
		lockTestRequest("lock-lost-reply"),
	)
	if takeErr != nil {
		t.Fatalf("lost-reply TakeLock: %v", takeErr)
	}
	if result.LockID != "lock-lost-reply" {
		t.Fatalf("lost-reply TakeLock lock_id = %q, want lock-lost-reply", result.LockID)
	}
}

// assertLockAttemptSeries asserts the lock-attempt counter carries no empty
// labels and exposes exactly the five documented result values.
func assertLockAttemptSeries(t *testing.T, cluster, branch string) {
	t.Helper()
	got := map[string]bool{}
	foundClusterBranch := false
	for _, m := range lockAttemptMetrics(t) {
		labels := metricLabels(m)
		assertLockAttemptLabelsPresent(t, labels)
		got[labels["result"]] = true
		if labels["cluster"] == cluster && labels["branch"] == branch {
			foundClusterBranch = true
		}
	}
	if !foundClusterBranch {
		t.Fatalf("no lock-attempt series with cluster=%q branch=%q", cluster, branch)
	}
	assertLockAttemptResultSet(t, got)
}

// lockAttemptMetrics returns every gathered lock-attempt counter series.
func lockAttemptMetrics(t *testing.T) []*dto.Metric {
	t.Helper()
	mfs, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatalf("gather metrics: %v", err)
	}
	metrics := make([]*dto.Metric, 0)
	for _, mf := range mfs {
		if mf.GetName() == "git_rest_lock_attempts_total" {
			metrics = append(metrics, mf.GetMetric()...)
		}
	}
	return metrics
}

// assertLockAttemptLabelsPresent fails when a lock-attempt series carries an
// empty cluster, branch or result label.
func assertLockAttemptLabelsPresent(t *testing.T, labels map[string]string) {
	t.Helper()
	if labels["cluster"] == "" || labels["branch"] == "" || labels["result"] == "" {
		t.Fatalf("lock-attempt series has empty label: %v", labels)
	}
}

// assertLockAttemptResultSet fails unless got is exactly the five documented
// result values.
func assertLockAttemptResultSet(t *testing.T, got map[string]bool) {
	t.Helper()
	want := []string{"won", "rejected", "held", "exhausted", "lost_reply"}
	if len(got) != len(want) {
		t.Fatalf("result values = %v, want exactly %v", got, want)
	}
	for _, result := range want {
		if !got[result] {
			t.Fatalf("missing result value %q in %v", result, got)
		}
	}
}

// TestLockPushMetricsClaimRefPush asserts a claim-ref push records the four
// push-metric series with the configured cluster and served branch; it attaches
// no timing, so lock_wait is zero.
func TestLockPushMetricsClaimRefPush(t *testing.T) {
	const cluster = "cluster-claim"
	fixture := newClaimFixture(t)
	client := git.New(
		fixture.cloneA,
		metrics.NewMetrics(),
		libtime.NewCurrentDateTime(),
		"",
		nil,
		git.WithCluster(cluster),
	)
	branch := strings.TrimSpace(mustGit(t, fixture.cloneA, "symbolic-ref", "--short", "HEAD"))
	if _, err := client.PutClaimRef(
		context.Background(),
		"claims/metrics/push",
		git.ClaimRefRequest{Cluster: "c", TaskID: "t", LeaseUntil: claimLeaseUntil},
	); err != nil {
		t.Fatalf("PutClaimRef: %v", err)
	}
	sums := pushMetricSumsFor(t, cluster, branch)
	if sums.gitRun <= 0 || sums.bytesSent <= 0 {
		t.Fatalf("claim-ref push metrics = %+v, want git_run and bytes_sent > 0", sums)
	}
	if sums.lockWait != 0 {
		t.Fatalf("claim-ref lock_wait = %v, want 0 (no timing attached)", sums.lockWait)
	}
}
