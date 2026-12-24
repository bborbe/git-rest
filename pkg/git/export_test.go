// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package git

import (
	"context"
	stderrors "errors"
	"time"

	libtime "github.com/bborbe/time"

	"github.com/bborbe/git-rest/pkg/metrics"
)

// NormalizeTaskPhaseForTest exposes normalizeTaskPhase to the external test
// package. Test builds only.
var NormalizeTaskPhaseForTest = normalizeTaskPhase

// CleanupStaleLocksForCycle exposes the per-cycle lock walk with an injectable
// liveness probe, so external tests can drive the undetermined branch without
// package-level mutable state. Test builds only.
func CleanupStaleLocksForCycle(
	repoPath string,
	probe func(context.Context, string) (bool, bool),
) func(context.Context) error {
	g := &git{repoPath: repoPath}
	return func(ctx context.Context) error {
		return g.cleanupStaleLocks(ctx, probe)
	}
}

// LockHeldByProcess exposes the liveness probe for direct tests. Test builds only.
var LockHeldByProcess = lockHeldByProcess

// LockHeldByLsof exposes the lsof backend for direct tests. Test builds only.
var LockHeldByLsof = lockHeldByLsof

// ParseLsofPIDList exposes the lsof -t output parser for direct tests.
// Test builds only.
var ParseLsofPIDList = parseLsofPIDList

// RetryPushForTest exposes retryPush so external tests can drive the
// push-retry merge path directly. Forcing a real non-fast-forward rejection
// deterministically is a race, so the path is exercised here instead.
func RetryPushForTest(ctx context.Context, g Git, upstream string, nextAttempt int) error {
	impl, ok := g.(*git)
	if !ok {
		panic("RetryPushForTest: Git is not a *git")
	}
	return impl.retryPush(ctx, upstream, nextAttempt)
}

// PushBackoffForTest exposes pushBackoff so external tests can assert the
// exponential delay sequence and its jitter bounds. Test builds only.
func PushBackoffForTest(attempt int) time.Duration {
	return pushBackoff(attempt)
}

// SleepPushBackoffForTest exposes sleepPushBackoff so external tests can prove
// the waiter is wired to the attempt it is given. Test builds only.
func SleepPushBackoffForTest(ctx context.Context, attempt int) error {
	return sleepPushBackoff(ctx, attempt)
}

// WithLockBackoffForTest overrides the lock-path retry backoff. Test builds only.
func WithLockBackoffForTest(fn func(attempt int) time.Duration) GitOption {
	return func(opts *GitOptions) {
		opts.lockBackoff = fn
	}
}

// NewGitWithClaimOrigin returns a Git whose claim-ref listing talks to origin
// instead of the git binary. Test builds only.
func NewGitWithClaimOrigin(origin ClaimOrigin) Git {
	return &git{origin: origin}
}

// NewGitWithClaimMirrorForTest returns a Git backed by repoPath whose
// origin-contacting operations go to origin. Test builds only.
func NewGitWithClaimMirrorForTest(repoPath string, origin ClaimOrigin) Git {
	return &git{
		repoPath:              repoPath,
		origin:                origin,
		metrics:               metrics.NewMetrics(),
		currentDateTimeGetter: libtime.NewCurrentDateTime(),
	}
}

// SetClaimMirrorFreshAtForTest sets the recorded last-claims-fetch time.
// Test builds only.
func SetClaimMirrorFreshAtForTest(g Git, at time.Time) {
	impl, ok := g.(*git)
	if !ok {
		panic("SetClaimMirrorFreshAtForTest: Git is not a *git")
	}
	impl.claimMirrorMu.Lock()
	impl.claimMirrorFreshAt = at
	impl.claimMirrorMu.Unlock()
}

// LastKnownRemoteHeadForTest exposes lastKnownRemoteHead to the external test
// package. Test builds only.
func LastKnownRemoteHeadForTest(ctx context.Context, g Git) (string, error) {
	impl, ok := g.(*git)
	if !ok {
		panic("LastKnownRemoteHeadForTest: Git is not a *git")
	}
	return impl.lastKnownRemoteHead(ctx)
}

// ClaimPushTimeoutForTest returns the effective claim-push timeout budget a Git
// was constructed with, including the default when no option was passed. Test
// builds only.
func ClaimPushTimeoutForTest(g Git) libtime.Duration {
	impl, ok := g.(*git)
	if !ok {
		panic("ClaimPushTimeoutForTest: Git is not a *git")
	}
	return impl.claimPushTimeoutOrDefault()
}

// ClaimMirrorFreshAtForTest returns the recorded last-claims-fetch time.
// Test builds only.
func ClaimMirrorFreshAtForTest(g Git) time.Time {
	impl, ok := g.(*git)
	if !ok {
		panic("ClaimMirrorFreshAtForTest: Git is not a *git")
	}
	impl.claimMirrorMu.RLock()
	defer impl.claimMirrorMu.RUnlock()
	return impl.claimMirrorFreshAt
}

// NewYAMLMergeResolverWithSideTimes exposes a resolver whose merge-parent
// committer timestamps are stubbed, so external tests can choose the newer side
// deterministically. Test builds only.
func NewYAMLMergeResolverWithSideTimes(
	repoPath string,
	m metrics.Metrics,
	ours, theirs int64,
) ConflictResolver {
	return &yamlMergeResolver{
		repoPath: repoPath,
		metrics:  m,
		sideTimes: func(context.Context) (int64, int64, error) {
			return ours, theirs, nil
		},
		baseContent: gitBaseContent(repoPath),
	}
}

// NewYAMLMergeResolverWithBase exposes a resolver whose merge-base content is
// stubbed, so external tests can drive the union rule without a real index
// stage 1. baseOK=false makes the base read fail. The merge-parent timestamps
// are stubbed to fail as well, so a test that accidentally needs them declines
// instead of silently picking a side. Test builds only.
func NewYAMLMergeResolverWithBase(
	repoPath string,
	m metrics.Metrics,
	base string,
	baseOK bool,
) ConflictResolver {
	baseContent := func(context.Context, string) (string, error) {
		if !baseOK {
			return "", stderrors.New("stubbed merge base unavailable")
		}
		return base, nil
	}
	return &yamlMergeResolver{
		repoPath:    repoPath,
		metrics:     m,
		baseContent: baseContent,
		sideTimes: func(context.Context) (int64, int64, error) {
			return 0, 0, stderrors.New("stubbed merge-parent timestamps unavailable")
		},
	}
}

// YAMLBaseKeySetForTest exposes the merge-base key reader to the external test
// package. Test builds only.
func YAMLBaseKeySetForTest(
	ctx context.Context, repoPath, path string,
) (map[string]struct{}, bool) {
	r := &yamlMergeResolver{repoPath: repoPath}
	r.baseContent = gitBaseContent(repoPath)
	return r.baseKeySet(ctx, path)
}

// ParseLockFieldsForTest exposes parseLockFields to the external test package.
// Test builds only.
func ParseLockFieldsForTest(content []byte) (LockFields, bool, error) {
	return parseLockFields(content)
}
