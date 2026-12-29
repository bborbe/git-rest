// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package git_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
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
	t ginkgoTestT,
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
func installSleepPushHook(t ginkgoTestT, bare string, d time.Duration) {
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
func gatherHistogramSum(t ginkgoTestT, name, cluster, branch string) (float64, bool) {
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
	t ginkgoTestT, name, cluster, branch, result string,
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
func pushMetricSumsFor(t ginkgoTestT, cluster, branch string) pushMetricSums {
	t.Helper()
	return pushMetricSums{
		lockWait:  mustHistogram(t, "git_rest_push_lock_wait_seconds", cluster, branch),
		gitRun:    mustHistogram(t, "git_rest_push_git_run_seconds", cluster, branch),
		bytesSent: mustHistogram(t, "git_rest_push_bytes_sent", cluster, branch),
		reply:     mustHistogram(t, "git_rest_push_reply_seconds", cluster, branch),
	}
}

// mustHistogram gathers one histogram series and fails when it is absent.
func mustHistogram(t ginkgoTestT, name, cluster, branch string) float64 {
	t.Helper()
	value, ok := gatherHistogramSum(t, name, cluster, branch)
	if !ok {
		t.Fatalf("metric %s{cluster=%q,branch=%q} not found", name, cluster, branch)
	}
	return value
}

// pushMetricsRejectAllPushHook installs a pre-receive hook that rejects every
// push and logs each pushed ref to logPath.
func pushMetricsRejectAllPushHook(t ginkgoTestT, bare, logPath string) {
	t.Helper()
	hooksDir := filepath.Join(bare, "hooks")
	if err := os.MkdirAll(hooksDir, 0o750); err != nil {
		t.Fatalf("mkdir hooks: %v", err)
	}
	hook := "#!/bin/sh\n" +
		"while read old new ref; do\n" +
		"  echo \"$new\" >> " + shellQuote(logPath) + "\n" +
		"done\n" +
		"exit 1\n"
	if err := os.WriteFile(filepath.Join(hooksDir, "pre-receive"), []byte(hook), 0o755); err != nil {
		t.Fatalf("write pre-receive: %v", err)
	}
	mustGit(t, bare, "config", "core.hooksPath", "hooks")
}

// newPushMetricsClaimFixture builds a bare origin plus two independent clones
// and clients, matching the claim-ref fixture layout.
func newPushMetricsClaimFixture(t ginkgoTestT) *claimFixture {
	t.Helper()
	root := t.TempDir()
	bare := filepath.Join(root, "origin.git")
	mustGit(t, root, "init", "--bare", bare)

	seed := filepath.Join(root, "seed")
	mustGit(t, root, "init", seed)
	configureClaimIdentity(t, seed)
	mustGit(t, seed, "checkout", "-b", "main")
	if err := os.WriteFile(filepath.Join(seed, "README.md"), []byte("seed\n"), 0600); err != nil {
		t.Fatalf("write seed file: %v", err)
	}
	mustGit(t, seed, "add", "README.md")
	mustGit(t, seed, "commit", "-m", "seed")
	mustGit(t, seed, "remote", "add", "origin", bare)
	mustGit(t, seed, "push", "origin", "main")
	mustGit(t, bare, "symbolic-ref", "HEAD", "refs/heads/main")

	cloneA := filepath.Join(root, "clone-a")
	cloneB := filepath.Join(root, "clone-b")
	mustGit(t, root, "clone", bare, cloneA)
	mustGit(t, root, "clone", bare, cloneB)
	configureClaimIdentity(t, cloneA)
	configureClaimIdentity(t, cloneB)

	return &claimFixture{
		bare:    bare,
		cloneA:  cloneA,
		cloneB:  cloneB,
		clientA: newClaimClient(cloneA),
		clientB: newClaimClient(cloneB),
	}
}

var _ = Describe("Push metrics", func() {
	Describe("ParsePushBytesSent", func() {
		DescribeTable("parses the Writing objects size",
			func(line string, want float64) {
				got, ok := git.ParsePushBytesSentForTest(line)
				Expect(ok).To(BeTrue(), "parse %q: not parsed", line)
				Expect(math.Abs(got-want)).To(
					BeNumerically("<=", want*1e-9+1e-6),
					"parse %q = %v, want %v",
					line, got, want,
				)
			},
			Entry("bytes", "Writing objects: 100% (3/3), 285 bytes, done.", 285.0),
			Entry("KiB", "Writing objects: 100% (3/3), 5.87 KiB | 5.88 MiB/s, done.", 5.87*1024),
			Entry(
				"MiB",
				"Writing objects: 100% (3/3), 1.23 MiB | 1.00 MiB/s, done.",
				1.23*1024*1024,
			),
			Entry(
				"GiB",
				"Writing objects: 100% (3/3), 2.0 GiB | 1.00 GiB/s, done.",
				2.0*1024*1024*1024,
			),
		)

		It("rejects a line without a size", func() {
			_, ok := git.ParsePushBytesSentForTest("Writing objects: 100% (1/1), done.")
			Expect(ok).To(BeFalse(), "line without a size parsed as present")
		})
	})

	It("records four separate non-zero series for one push (AC10)", func() {
		const cluster = "cluster-a"
		t := GinkgoT()
		f := newPushMetricsFixture(t, cluster, pushMetricsHookSleep)
		content := pushMetricsBigContent(1)

		release := git.HoldRepoLockForTest(f.client)
		released := false
		releaseOnce := func() {
			if !released {
				released = true
				release()
			}
		}
		DeferCleanup(releaseOnce)
		done := make(chan error, 1)
		t0 := time.Now()
		go func() {
			done <- f.client.WriteFile(context.Background(), pushMetricsTaskPath, content)
		}()
		Eventually(func() int {
			ordinary, _ := git.RepoMutexWaitersForTest(f.client)
			return ordinary
		}, 5*time.Second, 10*time.Millisecond).Should(
			BeNumerically(">=", 1),
			"WriteFile did not queue on the repository mutex",
		)
		time.AfterFunc(pushMetricsLockHoldSleep, releaseOnce)
		Expect(<-done).NotTo(HaveOccurred(), "WriteFile")
		elapsed := time.Since(t0)

		sums := pushMetricSumsFor(t, cluster, f.branch)
		GinkgoWriter.Printf(
			"push metrics: lock_wait_s=%.6f git_run_s=%.6f bytes_sent=%.0f reply_s=%.6f\n",
			sums.lockWait, sums.gitRun, sums.bytesSent, sums.reply,
		)
		Expect(sums.lockWait).To(
			BeNumerically(">", 0),
			"expected non-zero lock_wait/git_run/reply, got %+v", sums,
		)
		Expect(sums.gitRun).To(
			BeNumerically(">", 0),
			"expected non-zero lock_wait/git_run/reply, got %+v", sums,
		)
		Expect(sums.reply).To(
			BeNumerically(">", 0),
			"expected non-zero lock_wait/git_run/reply, got %+v", sums,
		)
		Expect(sums.bytesSent).To(
			BeNumerically(">", 1024),
			"bytes_sent = %.0f, want > 1024 (KiB form)", sums.bytesSent,
		)
		totalPush := sums.lockWait + sums.gitRun
		GinkgoWriter.Printf(
			"push total: lock_wait+git_run=%.6fs observed=%.6fs\n",
			totalPush, elapsed.Seconds(),
		)
		Expect(math.Abs(totalPush-elapsed.Seconds())).To(
			BeNumerically("<=", 0.5),
			"lock_wait+git_run = %.3fs, observed total = %.3fs (diff > 0.5s)",
			totalPush,
			elapsed.Seconds(),
		)
	})

	It("raises lock-wait while the other parts stay unchanged (AC10)", func() {
		const cluster = "cluster-wait-rises"
		t := GinkgoT()
		f := newPushMetricsFixture(t, cluster, pushMetricsHookSleep)

		Expect(f.client.WriteFile(
			context.Background(),
			pushMetricsTaskPath,
			pushMetricsBigContent(2),
		)).To(Succeed(), "baseline WriteFile")
		baseline := pushMetricSumsFor(t, cluster, f.branch)

		release := git.HoldRepoLockForTest(f.client)
		released := false
		releaseOnce := func() {
			if !released {
				released = true
				release()
			}
		}
		DeferCleanup(releaseOnce)
		done := make(chan error, 1)
		go func() {
			done <- f.client.WriteFile(
				context.Background(),
				pushMetricsTaskPathTwo,
				pushMetricsBigContent(3),
			)
		}()
		Eventually(func() int {
			ordinary, _ := git.RepoMutexWaitersForTest(f.client)
			return ordinary
		}, 5*time.Second, 10*time.Millisecond).Should(
			BeNumerically(">=", 1),
			"second WriteFile did not queue on the repository mutex",
		)
		time.AfterFunc(pushMetricsLockHoldSleep, releaseOnce)
		Expect(<-done).NotTo(HaveOccurred(), "second WriteFile")
		second := pushMetricSumsFor(t, cluster, f.branch)
		// The histogram sums are cumulative: subtract the baseline to get the
		// second push's own observation.
		secondPush := pushMetricSums{
			lockWait:  second.lockWait - baseline.lockWait,
			gitRun:    second.gitRun - baseline.gitRun,
			bytesSent: second.bytesSent - baseline.bytesSent,
			reply:     second.reply - baseline.reply,
		}
		GinkgoWriter.Printf(
			"baseline=%+v second=%+v secondPush=%+v\n",
			baseline, second, secondPush,
		)

		Expect(secondPush.lockWait).To(
			And(
				BeNumerically(">=", 0.15),
				BeNumerically("<=", 1.5),
			),
			"lock_wait delta = %.3fs, want ~%.2fs",
			secondPush.lockWait,
			pushMetricsLockHoldSleep.Seconds(),
		)
		// "Unchanged" means the second push does not rise above the first push's
		// own observation by more than one hook sleep: only lock-wait grows.
		tolerance := pushMetricsHookSleep.Seconds() + 0.05
		Expect(secondPush.gitRun).To(
			BeNumerically("<=", baseline.gitRun+tolerance),
			"git_run delta = %.3fs, want <= baseline %.3fs + %.3fs",
			secondPush.gitRun,
			baseline.gitRun,
			tolerance,
		)
		Expect(secondPush.reply).To(
			BeNumerically("<=", baseline.reply+tolerance),
			"reply delta = %.3fs, want <= baseline %.3fs + %.3fs",
			secondPush.reply,
			baseline.reply,
			tolerance,
		)
		Expect(math.Abs(secondPush.bytesSent-baseline.bytesSent)).To(
			BeNumerically("<=", 2*baseline.bytesSent),
			"bytes_sent delta = %.0f, want within 2x baseline %.0f",
			secondPush.bytesSent,
			baseline.bytesSent,
		)
	})

	It("records claim-ref push metrics with the configured cluster and served branch", func() {
		const cluster = "cluster-claim"
		t := GinkgoT()
		fixture := newPushMetricsClaimFixture(t)
		client := git.New(
			fixture.cloneA,
			metrics.NewMetrics(),
			libtime.NewCurrentDateTime(),
			"",
			nil,
			git.WithCluster(cluster),
		)
		branch := strings.TrimSpace(mustGit(t, fixture.cloneA, "symbolic-ref", "--short", "HEAD"))
		_, err := client.PutClaimRef(
			context.Background(),
			"claims/metrics/push",
			git.ClaimRefRequest{Cluster: "c", TaskID: "t", LeaseUntil: claimLeaseUntil},
		)
		Expect(err).NotTo(HaveOccurred(), "PutClaimRef")
		sums := pushMetricSumsFor(t, cluster, branch)
		Expect(sums.gitRun > 0 && sums.bytesSent > 0).To(
			BeTrue(),
			"claim-ref push metrics = %+v, want git_run and bytes_sent > 0", sums,
		)
		Expect(sums.lockWait).To(
			BeNumerically("==", 0),
			"claim-ref lock_wait = %v, want 0 (no timing attached)", sums.lockWait,
		)
	})

	It("logs every push output line with its offset from the push start", func() {
		const cluster = "cluster-push-output-lines"
		t := GinkgoT()
		var buf bytes.Buffer
		previous := slog.Default()
		slog.SetDefault(
			slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo})),
		)
		DeferCleanup(func() { slog.SetDefault(previous) })

		f := newPushMetricsFixture(t, cluster, 0)
		Expect(f.client.WriteFile(
			context.Background(),
			pushMetricsTaskPath,
			pushMetricsBigContent(3),
		)).To(Succeed(), "WriteFile")

		out := buf.String()
		Expect(out).To(ContainSubstring(`msg="git-rest: push output"`))
		Expect(out).To(MatchRegexp(`offset_ms=\d+`))
		Expect(out).To(ContainSubstring("Enumerating objects"))
		Expect(out).To(ContainSubstring("Writing objects"))
		Expect(out).To(ContainSubstring("To "))
	})

	It("logs git's trace2 perf regions from the push subprocess", func() {
		const cluster = "cluster-push-trace2"
		t := GinkgoT()
		var buf bytes.Buffer
		previous := slog.Default()
		slog.SetDefault(
			slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo})),
		)
		DeferCleanup(func() { slog.SetDefault(previous) })

		f := newPushMetricsFixture(t, cluster, 0)
		Expect(f.client.WriteFile(
			context.Background(),
			pushMetricsTaskPath,
			pushMetricsBigContent(4),
		)).To(Succeed(), "WriteFile")

		out := buf.String()
		Expect(out).To(ContainSubstring("cmd_name"))
		Expect(out).To(ContainSubstring("region_enter"))
		Expect(out).To(ContainSubstring("label:get_refs_list"))
		Expect(out).To(ContainSubstring("label:push_refs"))
	})
})

var _ = Describe("Lock attempt counter", func() {
	It(
		"counts each of the five lock-attempt outcomes with the configured cluster and served branch (AC16)",
		func() {
			const cluster = "cluster-attempts"
			ctx := context.Background()
			t := GinkgoT()

			wonFixture := newPushMetricsFixture(t, cluster, 0)
			_, err := wonFixture.client.TakeLock(
				ctx,
				pushMetricsLockTaskPath,
				lockTestRequest("lock-won"),
			)
			Expect(err).NotTo(HaveOccurred(), "winning TakeLock")
			_, heldErr := wonFixture.client.TakeLock(
				ctx,
				pushMetricsLockTaskPath,
				lockTestRequest("lock-held"),
			)
			var held *git.LockHeldError
			Expect(errors.As(heldErr, &held)).To(
				BeTrue(),
				"second TakeLock: expected *LockHeldError, got %v", heldErr,
			)

			rejectFixture := newPushMetricsFixture(
				t,
				cluster,
				0,
				git.WithLockBackoffForTest(func(int) time.Duration { return time.Millisecond }),
			)
			pushMetricsRejectAllPushHook(
				t,
				rejectFixture.bare,
				filepath.Join(t.TempDir(), "rejected.log"),
			)
			_, err = rejectFixture.client.TakeLock(
				ctx,
				pushMetricsLockTaskPath,
				lockTestRequest("lock-rejected"),
			)
			Expect(errors.Is(err, git.ErrLockConflict)).To(
				BeTrue(),
				"rejected TakeLock: expected ErrLockConflict, got %v", err,
			)

			runLostReplyTake(t, cluster)

			branch := wonFixture.branch
			for _, result := range []string{"won", "rejected", "held", "exhausted", "lost_reply"} {
				value, ok := gatherCounterValue(
					t, "git_rest_lock_attempts_total", cluster, branch, result,
				)
				Expect(ok).To(BeTrue(), "result=%s not found", result)
				Expect(value).To(
					BeNumerically(">", 0),
					"result=%s value=%v found=%v, want > 0", result, value, ok,
				)
			}
			assertLockAttemptSeries(t, cluster, branch)
		},
	)
})

// runLostReplyTake drives the lost_reply outcome with a git shim that lets the
// push land and then reports a timeout.
func runLostReplyTake(t FullGinkgoTInterface, cluster string) {
	t.Helper()
	realGit, err := exec.LookPath("git")
	Expect(err).NotTo(HaveOccurred(), "locate git")
	f := newPushMetricsFixture(t, cluster, 0)
	shimDir := t.TempDir()
	script := "#!/bin/sh\n" +
		"if [ \"$1\" = \"push\" ]; then\n" +
		"  " + shellQuote(realGit) + " \"$@\"\n" +
		"  echo \"fatal: the remote end hung up unexpectedly (timed out)\" >&2\n" +
		"  exit 128\n" +
		"fi\n" +
		"exec " + shellQuote(realGit) + " \"$@\"\n"
	Expect(
		os.WriteFile(filepath.Join(shimDir, "git"), []byte(script), 0o755),
	).To(Succeed(), "write git shim")
	t.Setenv("PATH", shimDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	result, takeErr := f.client.TakeLock(
		context.Background(),
		pushMetricsLockTaskPath,
		lockTestRequest("lock-lost-reply"),
	)
	Expect(takeErr).NotTo(HaveOccurred(), "lost-reply TakeLock")
	Expect(result.LockID).To(
		Equal("lock-lost-reply"),
		"lost-reply TakeLock lock_id = %q, want lock-lost-reply", result.LockID,
	)
}

// assertLockAttemptSeries asserts the lock-attempt counter carries no empty
// labels and exposes exactly the five documented result values.
func assertLockAttemptSeries(t ginkgoTestT, cluster, branch string) {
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
func lockAttemptMetrics(t ginkgoTestT) []*dto.Metric {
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
func assertLockAttemptLabelsPresent(t ginkgoTestT, labels map[string]string) {
	t.Helper()
	if labels["cluster"] == "" || labels["branch"] == "" || labels["result"] == "" {
		t.Fatalf("lock-attempt series has empty label: %v", labels)
	}
}

// assertLockAttemptResultSet fails unless got is exactly the five documented
// result values.
func assertLockAttemptResultSet(t ginkgoTestT, got map[string]bool) {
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
