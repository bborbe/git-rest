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

// newTestGit returns a hand-built *git with the production clock set, so a
// test that constructs a git directly never hits a nil currentDateTimeGetter
// in the lock-wait timing path. Test builds only.
func newTestGit() *git {
	return &git{currentDateTimeGetter: libtime.NewCurrentDateTime()}
}

// newTestGitWithRepo returns a hand-built *git for repoPath with the
// production clock set. Test builds only.
func newTestGitWithRepo(repoPath string) *git {
	g := newTestGit()
	g.repoPath = repoPath
	return g
}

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
	g := newTestGitWithRepo(repoPath)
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

// WaitBackgroundFlushForTest blocks until any background flush started by Pull
// has fully finished, so a test that lets the flush outlive its Pull can end
// without racing its TempDir cleanup against the flush goroutine. Test builds only.
func WaitBackgroundFlushForTest(g Git) {
	impl, ok := g.(*git)
	if !ok {
		panic("WaitBackgroundFlushForTest: Git is not a *git")
	}
	impl.flushMu.Lock()
	done := impl.flushDone
	impl.flushMu.Unlock()
	if done != nil {
		<-done
	}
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
	g := newTestGit()
	g.origin = origin
	return g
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

// PruneExpireArgForTest exposes pruneExpireArg to the external test package.
// Test builds only.
var PruneExpireArgForTest = pruneExpireArg

// GCArgsForTest exposes gcArgs to the external test package. Test builds only.
func GCArgsForTest(g Git) []string {
	impl, ok := g.(*git)
	if !ok {
		panic("GCArgsForTest: Git is not a *git")
	}
	return impl.gcArgs()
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

// ParsePushBytesSentForTest exposes parsePushBytesSent to the external test
// package. Test builds only.
func ParsePushBytesSentForTest(line string) (float64, bool) {
	return parsePushBytesSent(line)
}

// LockGuardAcceptsForTest exposes lockGuardAccepts so tests and the fuzzer can
// exercise the pure guard rule. Test builds only.
func LockGuardAcceptsForTest(incoming, before []byte) bool {
	return lockGuardAccepts(incoming, before)
}

// LockGuardParseFailedForTest reports whether parseLockFields fails on content
// (the YAML does not parse), so the lenient reader applies. Test builds only.
func LockGuardParseFailedForTest(content []byte) bool {
	_, _, err := parseLockFields(content)
	return err != nil
}

// LockGuardEffectiveFieldsForTest returns the five lock fields the lock reader
// (parseLockFields, or parseLockFieldsLenient when the YAML does not parse)
// reads from content, with sorted keys. Test builds only.
func LockGuardEffectiveFieldsForTest(content []byte) LockFields {
	fields, _ := effectiveGuardFields(content)
	return lockFieldsFromGuardFields(fields)
}

// LockGuardDecodedLockKeysForTest returns the top-level lock_* keys the YAML
// parser sees in content (with multiplicity) and whether the frontmatter
// parses as a mapping. Test builds only.
func LockGuardDecodedLockKeysForTest(content []byte) (map[string]int, bool) {
	return decodedLockKeys(content)
}

// LockGuardRawLockKeysForTest returns the top-level raw lock_* key lines of
// content (with multiplicity). Test builds only.
func LockGuardRawLockKeysForTest(content []byte) map[string]int {
	return rawTopLevelLockKeys(content)
}

// QuarantinedRestoredContentForTest exposes quarantinedRestoredContent so
// tests can drive the quarantine restore against a conflicted index. Test
// builds only.
func QuarantinedRestoredContentForTest(
	ctx context.Context, g Git, path string,
) (string, bool, error) {
	impl, ok := g.(*git)
	if !ok {
		panic("QuarantinedRestoredContentForTest: Git is not a *git")
	}
	return impl.quarantinedRestoredContent(ctx, path)
}

// ApplyRemoteLockFieldsForTest exposes applyRemoteLockFields so tests can drive
// it against a synthetic index. Test builds only.
func ApplyRemoteLockFieldsForTest(
	ctx context.Context,
	repoPath, path, merged string,
) (string, error) {
	return applyRemoteLockFields(ctx, repoPath, path, merged, pageCarriesLockKey(merged))
}

// LockGuardLenientFieldsForTest returns the five lock fields
// parseLockFieldsLenient reads from content, with sorted keys. Test builds only.
func LockGuardLenientFieldsForTest(content []byte) LockFields {
	fields, hasFM, _ := parseLockFieldsLenient(content)
	if !hasFM {
		return LockFields{}
	}
	return lockFieldsFromGuardFields(guardFieldsFrom(fields))
}

// lockFieldsFromGuardFields maps the guard view back to LockFields for
// assertions.
func lockFieldsFromGuardFields(f guardFields) LockFields {
	return LockFields{
		LockCluster:    f.cluster,
		LockJob:        f.job,
		LockID:         f.id,
		LockValidUntil: f.validUntil,
		LockKeys:       f.keys,
	}
}

// CheckLockFieldsUnchangedForTest exposes the ordinary-write lock-field guard
// for direct tests of states where a full write cannot run (e.g. a disk copy
// that cannot be read). Test builds only.
func CheckLockFieldsUnchangedForTest(
	ctx context.Context,
	g Git,
	path string,
	incoming []byte,
	fileExists bool,
) error {
	impl, ok := g.(*git)
	if !ok {
		panic("CheckLockFieldsUnchangedForTest: Git is not a *git")
	}
	_, err := impl.reconcileLockFields(ctx, path, incoming, fileExists)
	return err
}

// HoldRepoLockForTest acquires the repository mutex as an ordinary waiter and
// returns a function that releases it. Test builds only.
func HoldRepoLockForTest(g Git) func() {
	impl, ok := g.(*git)
	if !ok {
		panic("HoldRepoLockForTest: Git is not a *git")
	}
	if err := impl.mu.Lock(context.Background()); err != nil {
		panic("HoldRepoLockForTest: lock repository: " + err.Error())
	}
	return impl.mu.Unlock
}

// HoldMaintenanceLockForTest acquires the maintenance mutex and returns a
// function that releases it. Test builds only.
func HoldMaintenanceLockForTest(g Git) func() {
	impl, ok := g.(*git)
	if !ok {
		panic("HoldMaintenanceLockForTest: Git is not a *git")
	}
	if err := impl.maintenanceMu.Lock(context.Background()); err != nil {
		panic("HoldMaintenanceLockForTest: lock maintenance: " + err.Error())
	}
	return impl.maintenanceMu.Unlock
}

// RepoMutexWaitersForTest returns the current number of queued ordinary and
// priority repository-mutex waiters. Test builds only.
func RepoMutexWaitersForTest(g Git) (ordinary, priority int) {
	impl, ok := g.(*git)
	if !ok {
		panic("RepoMutexWaitersForTest: Git is not a *git")
	}
	impl.mu.mu.Lock()
	defer impl.mu.mu.Unlock()
	for _, waiter := range impl.mu.waiters {
		if waiter.priority {
			priority++
		} else {
			ordinary++
		}
	}
	return ordinary, priority
}

// LockIndexTestHandle drives a *lockIndex from external tests with a counting
// readFile and the production git-backed deps. Test builds only.
type LockIndexTestHandle struct {
	index     *lockIndex
	deps      lockIndexDeps
	reads     *int
	fullReads int
}

// NewLockIndexTestHandle builds an index wired to the production git-backed
// deps for repoPath, wrapping readFile and readFiles to increment reads per
// file read (a batch call counts one per requested path). Test builds only.
func NewLockIndexTestHandle(repoPath string, reads *int) *LockIndexTestHandle {
	g := newTestGitWithRepo(repoPath)
	index := newLockIndex()
	g.lockIndex = index
	h := &LockIndexTestHandle{index: index, reads: reads}
	deps := g.lockIndexDeps()
	h.deps = deps
	readFile := deps.readFile
	h.deps.readFile = func(ctx context.Context, head, path string) ([]byte, error) {
		if h.reads != nil {
			(*h.reads)++
		}
		return readFile(ctx, head, path)
	}
	readFiles := deps.readFiles
	h.deps.readFiles = func(
		ctx context.Context,
		head string,
		paths []string,
	) (map[string][]byte, error) {
		if h.reads != nil {
			*h.reads += len(paths)
		}
		return readFiles(ctx, head, paths)
	}
	listFolder := deps.listFolder
	h.deps.listFolder = func(ctx context.Context, head, folder string) ([]string, error) {
		h.fullReads++
		return listFolder(ctx, head, folder)
	}
	return h
}

// Check runs one index check for folder at fetchedHead. Test builds only.
func (h *LockIndexTestHandle) Check(
	ctx context.Context,
	fetchedHead, folder string,
) (map[string]LockFields, error) {
	return h.index.check(ctx, h.deps, fetchedHead, folder)
}

// FullReads returns how many full reads the handle has performed. Test builds
// only.
func (h *LockIndexTestHandle) FullReads() int {
	return h.fullReads
}

// SetFolderHeadForTest overwrites the folder entry's checked head (creating
// the entry when absent) so tests can exercise the unknown-head rebuild
// branch. Test builds only.
func (h *LockIndexTestHandle) SetFolderHeadForTest(folder, head string) {
	h.index.mu.Lock()
	defer h.index.mu.Unlock()
	if h.index.folders == nil {
		h.index.folders = make(map[string]*folderLockIndex)
	}
	entry := h.index.folders[folder]
	if entry == nil {
		entry = &folderLockIndex{locks: make(map[string]LockFields)}
		h.index.folders[folder] = entry
	}
	entry.head = head
}

// FolderEntryForTest returns the folder's checked head and stored lock map.
// Test builds only.
func (h *LockIndexTestHandle) FolderEntryForTest(
	folder string,
) (string, map[string]LockFields) {
	h.index.mu.Lock()
	defer h.index.mu.Unlock()
	entry := h.index.folders[folder]
	if entry == nil {
		return "", nil
	}
	return entry.head, copyLockMap(entry.locks)
}

// SetDepsForTest replaces the handle's deps so tests can inject read/list/diff
// failures. A nil entry keeps the current wiring — for readFile and readFiles
// that is the counting wrapper around the production reader, so an injected
// replacement stops the reads counter. Test builds only.
func (h *LockIndexTestHandle) SetDepsForTest(
	readFile func(ctx context.Context, head, path string) ([]byte, error),
	readFiles func(ctx context.Context, head string, paths []string) (map[string][]byte, error),
	listFolder func(ctx context.Context, head, folder string) ([]string, error),
	changedPaths func(ctx context.Context, from, to string) ([]string, error),
	headUsable func(ctx context.Context, oldHead, newHead string) bool,
) {
	if readFile != nil {
		h.deps.readFile = readFile
	}
	if readFiles != nil {
		h.deps.readFiles = readFiles
	}
	if listFolder != nil {
		h.deps.listFolder = listFolder
	}
	if changedPaths != nil {
		h.deps.changedPaths = changedPaths
	}
	if headUsable != nil {
		h.deps.headUsable = headUsable
	}
}

// ParseCatFileBatchOutputForTest exposes parseCatFileBatchOutput to external
// tests so malformed responses can be tested directly. Test builds only.
func ParseCatFileBatchOutputForTest(
	ctx context.Context,
	head string,
	paths []string,
	out []byte,
) (map[string][]byte, error) {
	return parseCatFileBatchOutput(ctx, head, paths, out)
}

// ReadFolderFilesForTest exposes readFolderFiles to external tests. Test
// builds only.
func ReadFolderFilesForTest(
	ctx context.Context,
	repoPath, head string,
	paths []string,
) (map[string][]byte, error) {
	g := newTestGitWithRepo(repoPath)
	return g.readFolderFiles(ctx, head, paths)
}
