// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package git

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"log/slog"
	"os/exec"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/bborbe/errors"
	libtime "github.com/bborbe/time"
)

// claimPushTimeout is the default budget for a claim-ref write's detached
// operation context. It is at least 4x the measured p99 push duration (28.6 s),
// so a started push completes at the origin even after the caller's request
// context is cancelled.
const claimPushTimeout = libtime.Duration(120 * time.Second)

// claimPushTimeoutOrDefault returns the configured claim-push budget, or the
// default when the field is unset (a git built by struct literal would
// otherwise get a zero budget).
func (g *git) claimPushTimeoutOrDefault() libtime.Duration {
	if g.claimPushTimeout <= 0 {
		return claimPushTimeout
	}
	return g.claimPushTimeout
}

// emptyTreeSHA is the object id of git's empty tree. Claim commits sit on it so
// they are parentless and carry no content.
const emptyTreeSHA = "4b825dc642cb6eb9a060e54bf8d69288fbee4904"

// claimKeyPrefix is the ref namespace reserved for claims.
const claimKeyPrefix = "claims/"

// expectedSHAPattern matches a full-length lowercase hex object id. It accepts
// both SHA-1 (40) and SHA-256 (64) repositories.
var expectedSHAPattern = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)

// IsObjectID reports whether sha is a full-length lowercase hex object id
// (40 hex for SHA-1, 64 hex for SHA-256).
func IsObjectID(sha string) bool {
	return expectedSHAPattern.MatchString(sha)
}

// ClaimRef is one claim ref as read live from the origin. The JSON field set is
// the HTTP response contract: these keys, never a nonce.
//
// SpawnedAt is additive and optional. It records the instant the holder created
// the Job for this claim, and is absent on every claim written before it
// existed. A reader must treat absent as "this claim proves no Job was started",
// never as an error: a peer reads it to decide whether a taken-over claim's
// holder actually ran the task, and an older writer never emits it.
type ClaimRef struct {
	Ref        string `json:"ref"`
	SHA        string `json:"sha"`
	Cluster    string `json:"cluster"`
	TaskID     string `json:"task_id"`
	LeaseUntil string `json:"lease_until"`
	SpawnedAt  string `json:"spawned_at,omitempty"`
}

// ClaimRefRequest is the create/renew request. ExpectedSHA empty means the ref
// must not exist.
//
// SpawnedAt is written only when the holder has created the claim's Job. An
// acquire never carries it; a renew carries it when the holder is marking the
// spawn, and the caller preserves an existing value when it omits it.
type ClaimRefRequest struct {
	ExpectedSHA string `json:"expected_sha"`
	Cluster     string `json:"cluster"`
	TaskID      string `json:"task_id"`
	LeaseUntil  string `json:"lease_until"`
	SpawnedAt   string `json:"spawned_at,omitempty"`
}

// ErrRefConflict is returned when the origin's compare-and-swap rejects a claim
// ref write because another writer won the race.
var ErrRefConflict = stderrors.New("claim ref conflict")

// ErrClaimPushWaitCancelled is returned when a caller waiting for an identical
// in-flight claim push gives up before that push finishes. The push itself is
// not cancelled — it continues on the leader's detached context — so this is
// the caller's own deadline, not a server failure.
var ErrClaimPushWaitCancelled = stderrors.New("claim push wait cancelled")

// ErrInvalidRefName is returned when a claim key or expected sha is not a safe,
// well-formed ref name.
var ErrInvalidRefName = stderrors.New("invalid claim ref name")

// ErrNoRemote is returned when a claim ref operation needs the origin but the
// repository has no remote configured.
var ErrNoRemote = stderrors.New("no origin remote configured")

// RemoteRef is one ref advertised by the origin.
type RemoteRef struct {
	SHA string
	Ref string
}

// ClaimOrigin abstracts the origin-contacting git operations used by claim-ref
// listing. The production implementation is gitOrigin; tests inject a fake.
//
// ReadCommitMessages reads every requested commit message in one git
// invocation. Callers batch before their per-ref loop; the live path falls back
// to ReadCommitMessage per sha when the batch fails.
//
//counterfeiter:generate -o ../../mocks/claim_origin.go --fake-name FakeClaimOrigin . ClaimOrigin
type ClaimOrigin interface {
	ListRefs(ctx context.Context, pattern string) ([]RemoteRef, error)
	FetchCommits(ctx context.Context, shas []string) error
	ReadCommitMessage(ctx context.Context, sha string) ([]byte, error)
	ReadCommitMessages(ctx context.Context, shas []string) (map[string][]byte, error)
}

// gitOrigin is the production ClaimOrigin, backed by the git binary.
type gitOrigin struct {
	g *git
}

// ListRefs lists the refs advertised by origin that match pattern.
func (o *gitOrigin) ListRefs(ctx context.Context, pattern string) ([]RemoteRef, error) {
	if !o.g.hasRemote(ctx) {
		return nil, errors.Wrap(ctx, ErrNoRemote, "no origin remote configured")
	}
	start := o.g.currentDateTimeGetter.Now()
	out, err := o.g.runCmdOutput(ctx, o.g.repoPath, "ls-remote", "--refs", "origin", pattern)
	o.g.metrics.ObserveGitOperation("ls-remote", time.Since(time.Time(start)).Seconds())
	if err != nil {
		return nil, errors.Wrap(ctx, err, "git ls-remote origin")
	}
	return parseRemoteRefs(out), nil
}

// parseRemoteRefs parses `git ls-remote` output lines of the form
// "<sha>\t<ref>", skipping empty lines.
func parseRemoteRefs(out []byte) []RemoteRef {
	lines := strings.Split(string(out), "\n")
	entries := make([]RemoteRef, 0, len(lines))
	for _, line := range lines {
		if line == "" {
			continue
		}
		sha, ref, found := strings.Cut(line, "\t")
		if !found {
			continue
		}
		entries = append(entries, RemoteRef{SHA: sha, Ref: ref})
	}
	return entries
}

// FetchCommits fetches the given commits by sha in one git invocation, without
// touching FETCH_HEAD or any remote-tracking ref. An empty list is a no-op.
func (o *gitOrigin) FetchCommits(ctx context.Context, shas []string) error {
	if len(shas) == 0 {
		return nil
	}
	args := make([]string, 0, 4+len(shas))
	args = append(args, "fetch", "--no-tags", "--no-write-fetch-head", "origin")
	args = append(args, shas...)
	return o.g.runCmd(ctx, o.g.repoPath, args...)
}

// ReadCommitMessage returns the commit message of sha.
func (o *gitOrigin) ReadCommitMessage(ctx context.Context, sha string) ([]byte, error) {
	out, err := o.g.runCmdOutput(ctx, o.g.repoPath, "cat-file", "-p", sha)
	if err != nil {
		return nil, errors.Wrapf(ctx, err, "git cat-file -p %s", sha)
	}
	_, message, found := strings.Cut(string(out), "\n\n")
	if !found {
		return out, nil
	}
	return []byte(message), nil
}

// ReadCommitMessages returns the commit message of every sha in one
// `git cat-file --batch` invocation. An empty list is a no-op. Any missing,
// malformed or truncated object is returned as an error so the caller can take
// its path's fallback.
func (o *gitOrigin) ReadCommitMessages(
	ctx context.Context,
	shas []string,
) (map[string][]byte, error) {
	if len(shas) == 0 {
		return map[string][]byte{}, nil
	}
	input := strings.Join(shas, "\n") + "\n"
	out, err := o.g.runCmdInput(ctx, o.g.repoPath, []byte(input), "cat-file", "--batch")
	if err != nil {
		return nil, errors.Wrap(ctx, err, "git cat-file --batch")
	}
	messages, err := parseBatchCommitMessages(out, shas)
	if err != nil {
		return nil, errors.Wrap(ctx, err, "parse git cat-file --batch output")
	}
	return messages, nil
}

// parseBatchCommitMessages parses `git cat-file --batch` output for the given
// input shas, in input order. Each entry is one header line plus exactly <size>
// content bytes plus one separator newline. The message is the content after
// the first blank line, or the whole content when no blank line exists. A
// missing object, malformed header, bad size or truncated output is an error.
func parseBatchCommitMessages(out []byte, shas []string) (map[string][]byte, error) {
	messages := make(map[string][]byte, len(shas))
	offset := 0
	for _, sha := range shas {
		headerEnd := bytes.IndexByte(out[offset:], '\n')
		if headerEnd < 0 {
			return nil, fmt.Errorf("truncated header for %s", sha)
		}
		header := string(out[offset : offset+headerEnd])
		offset += headerEnd + 1
		fields := strings.Fields(header)
		if len(fields) == 2 && fields[1] == "missing" {
			return nil, fmt.Errorf("object %s missing", sha)
		}
		if len(fields) != 3 {
			return nil, fmt.Errorf("malformed header for %s: %q", sha, header)
		}
		size, err := strconv.Atoi(fields[2])
		if err != nil || size < 0 {
			return nil, fmt.Errorf("bad size for %s: %q", sha, fields[2])
		}
		if offset+size > len(out) {
			return nil, fmt.Errorf("truncated object for %s", sha)
		}
		content := out[offset : offset+size]
		offset += size
		if offset >= len(out) || out[offset] != '\n' {
			return nil, fmt.Errorf("missing separator after %s", sha)
		}
		offset++
		_, message, found := strings.Cut(string(content), "\n\n")
		if !found {
			message = string(content)
		}
		messages[sha] = []byte(message)
	}
	return messages, nil
}

// ListClaimRefs returns the claim refs under refs/<prefix>. It serves a fresh
// local claim mirror without touching the network and falls back to the live
// origin when the mirror is stale, absent, unconfigured or missing an object.
func (g *git) ListClaimRefs(ctx context.Context, prefix string) ([]ClaimRef, error) {
	if age, fresh := g.claimMirrorAge(); fresh {
		claims, served, err := g.listClaimRefsFromMirror(ctx, prefix)
		if err != nil {
			return nil, err
		}
		if served {
			slog.InfoContext(
				ctx,
				"git-rest: claim refs read",
				"served_from", "mirror",
				"age_s", int64(age.Seconds()),
			)
			return claims, nil
		}
	}
	slog.InfoContext(ctx, "git-rest: claim refs read", "served_from", "origin")
	return g.listClaimRefsLive(ctx, prefix)
}

// listClaimRefsLive lists claim refs from the origin. All listed commits are
// fetched in one batched git invocation and all messages are read in one batched
// git invocation. A failed fetch batch degrades to a per-sha fetch; a failed
// message batch degrades to a per-sha read. An entry is dropped with one WARN
// only when a re-list shows its ref vanished or moved; a fetch failure for a ref
// that still points at the listed sha is returned as an error.
func (g *git) listClaimRefsLive(ctx context.Context, prefix string) ([]ClaimRef, error) {
	if err := ctx.Err(); err != nil {
		return nil, errors.Wrap(ctx, err, "claim ref listing cancelled")
	}
	// The pattern scopes the remote listing to the caller's prefix; the Go
	// filter below stays the authority for whole-path-component semantics.
	entries, err := g.origin.ListRefs(ctx, "refs/"+prefix+"*")
	if err != nil {
		return nil, errors.Wrap(ctx, err, "list claim refs")
	}
	matched := make([]RemoteRef, 0, len(entries))
	for _, entry := range entries {
		if matchesClaimPrefix(entry.Ref, prefix) {
			matched = append(matched, entry)
		}
	}
	sort.Slice(matched, func(i, j int) bool { return matched[i].Ref < matched[j].Ref })
	if len(matched) == 0 {
		return []ClaimRef{}, nil
	}
	fetchOK := g.fetchClaimCommits(ctx, matched)
	messages, batchOK := g.readClaimCommits(ctx, matched)
	result := make([]ClaimRef, 0, len(matched))
	for _, entry := range matched {
		select {
		case <-ctx.Done():
			return nil, errors.Wrap(ctx, ctx.Err(), "claim ref listing cancelled")
		default:
		}
		claim, keep, err := g.readClaimRef(ctx, entry, fetchOK, batchOK, messages)
		if err != nil {
			return nil, err
		}
		if keep {
			result = append(result, claim)
		}
	}
	return result, nil
}

// fetchClaimCommits fetches every listed sha in one git invocation and reports
// whether it succeeded. A failed batch is logged at debug only: the per-entry
// fallback owns the user-visible outcome and its WARN.
func (g *git) fetchClaimCommits(ctx context.Context, matched []RemoteRef) bool {
	shas := make([]string, 0, len(matched))
	for _, entry := range matched {
		shas = append(shas, entry.SHA)
	}
	if err := g.origin.FetchCommits(ctx, shas); err != nil {
		slog.DebugContext(
			ctx,
			"claim ref batch fetch failed; falling back to per-sha fetches",
			"error", err,
		)
		return false
	}
	return true
}

// readClaimCommits reads every listed commit message in one git invocation and
// reports whether it succeeded. A failed batch is logged at debug only: the
// live path's per-sha fallback owns the outcome.
func (g *git) readClaimCommits(
	ctx context.Context,
	matched []RemoteRef,
) (map[string][]byte, bool) {
	shas := make([]string, 0, len(matched))
	for _, entry := range matched {
		shas = append(shas, entry.SHA)
	}
	messages, err := g.origin.ReadCommitMessages(ctx, shas)
	if err != nil {
		slog.DebugContext(
			ctx,
			"claim ref batch message read failed; falling back to per-sha reads",
			"error", err,
		)
		return nil, false
	}
	return messages, true
}

// readClaimRef reads and parses one listed claim ref. When the batched fetch
// failed it retries the entry on its own; a failed retry is classified by
// resolveFetchFailure. When the batched message read failed it reads this sha on
// its own. It returns keep=false when the ref vanished or moved between listing
// and fetching.
func (g *git) readClaimRef(
	ctx context.Context,
	entry RemoteRef,
	fetchOK bool,
	batchOK bool,
	messages map[string][]byte,
) (ClaimRef, bool, error) {
	claim := ClaimRef{Ref: entry.Ref, SHA: entry.SHA}
	if !fetchOK {
		if err := g.origin.FetchCommits(ctx, []string{entry.SHA}); err != nil {
			return g.resolveFetchFailure(ctx, entry, err)
		}
	}
	var message []byte
	if batchOK {
		var found bool
		message, found = messages[entry.SHA]
		if !found {
			return ClaimRef{}, false, errors.Wrapf(
				ctx,
				stderrors.New("claim commit absent from batch"),
				"read claim commit %s",
				entry.SHA,
			)
		}
	} else {
		var err error
		message, err = g.origin.ReadCommitMessage(ctx, entry.SHA)
		if err != nil {
			return ClaimRef{}, false, errors.Wrapf(ctx, err, "read claim commit %s", entry.SHA)
		}
	}
	cluster, taskID, leaseUntil, spawnedAt, err := parseClaimMetadata(ctx, message)
	if err != nil {
		slog.WarnContext(
			ctx,
			"claim ref has unparseable metadata",
			"ref", entry.Ref,
			"sha", entry.SHA,
			"error", err,
		)
		return claim, true, nil
	}
	claim.Cluster = cluster
	claim.TaskID = taskID
	claim.LeaseUntil = leaseUntil
	claim.SpawnedAt = spawnedAt
	return claim, true, nil
}

// resolveFetchFailure decides what a failed per-sha fetch means. A re-list
// proves whether the ref still points at the listed sha: when it does, the
// fetch failure is returned (the listing answers 500); when the ref vanished or
// moved, the entry is dropped with exactly one WARN. A failed re-list is
// returned as an error too, naming the original fetch failure.
func (g *git) resolveFetchFailure(
	ctx context.Context,
	entry RemoteRef,
	fetchErr error,
) (ClaimRef, bool, error) {
	refs, err := g.origin.ListRefs(ctx, entry.Ref)
	if err != nil {
		return ClaimRef{}, false, errors.Wrapf(
			ctx,
			err,
			"re-list %s after fetch failure (%v)",
			entry.Ref,
			fetchErr,
		)
	}
	if claimRefStillAt(refs, entry) {
		return ClaimRef{}, false, errors.Wrapf(
			ctx,
			fetchErr,
			"fetch claim commit %s for %s",
			entry.SHA,
			entry.Ref,
		)
	}
	slog.WarnContext(
		ctx,
		"dropping claim ref: ref moved or vanished between listing and fetching",
		"ref", entry.Ref,
		"sha", entry.SHA,
		"error", fetchErr,
	)
	return ClaimRef{}, false, nil
}

// claimRefStillAt reports whether refs contains an exact entry for ref at its
// listed sha. The re-list is matched by exact ref equality because ls-remote
// matches a pattern by ref-name tail.
func claimRefStillAt(refs []RemoteRef, entry RemoteRef) bool {
	for _, ref := range refs {
		if ref.Ref == entry.Ref && ref.SHA == entry.SHA {
			return true
		}
	}
	return false
}

// matchesClaimPrefix reports whether ref belongs to prefix by whole path
// components, so claims/task/1 never matches claims/task/10.
func matchesClaimPrefix(ref, prefix string) bool {
	base := "refs/" + prefix
	if strings.HasSuffix(prefix, "/") {
		return strings.HasPrefix(ref, base)
	}
	return ref == base || strings.HasPrefix(ref, base+"/")
}

// claimMetadata is the JSON payload stored in a claim commit message.
type claimMetadata struct {
	Cluster    string `json:"cluster"`
	TaskID     string `json:"task_id"`
	LeaseUntil string `json:"lease_until"`
	SpawnedAt  string `json:"spawned_at,omitempty"`
}

// parseClaimMetadata decodes the caller-visible fields of a claim commit
// message. Unknown keys are ignored and the nonce is never returned.
//
// SpawnedAt is absent on every claim written before it existed, so an empty
// value is the ordinary state of an older ref, not a parse failure.
func parseClaimMetadata(
	ctx context.Context,
	message []byte,
) (cluster, taskID, leaseUntil, spawnedAt string, err error) {
	var metadata claimMetadata
	if err := json.Unmarshal(message, &metadata); err != nil {
		return "", "", "", "", errors.Wrap(ctx, err, "parse claim metadata")
	}
	return metadata.Cluster, metadata.TaskID, metadata.LeaseUntil, metadata.SpawnedAt, nil
}

// claimCommitMessage is the JSON payload written into a claim commit.
type claimCommitMessage struct {
	Cluster    string `json:"cluster"`
	TaskID     string `json:"task_id"`
	LeaseUntil string `json:"lease_until"`
	SpawnedAt  string `json:"spawned_at,omitempty"`
	Nonce      string `json:"nonce"`
}

// claimPushIdentity is the set of request fields that identify a logical claim
// write: the ref, the expected lease and the claim metadata. The commit nonce
// and the lease_until are deliberately excluded — a client that retries a write
// recomputes lease_until from the clock (measured: agent-task-executor's
// landed-marker retry sends lease_until = now + retention on every attempt) and
// draws a fresh nonce, so both differ on every retry of the same write. Two
// concurrent calls that differ only in those two fields must share one origin
// push rather than start a second one.
type claimPushIdentity struct {
	key         string
	expectedSHA string
	cluster     string
	taskID      string
	spawnedAt   string
}

// claimPushCall is one in-flight claim-ref write that identical concurrent
// callers wait on. done is closed after sha and err are set, so a waiter that
// received from done reads them without further synchronization.
type claimPushCall struct {
	done chan struct{}
	sha  string
	err  error
}

// newClaimPushIdentity derives the coalescing key of a claim write from the
// request fields that identify the write; lease_until is excluded so a retry
// recomputing it still joins the in-flight push.
func newClaimPushIdentity(key string, request ClaimRefRequest) claimPushIdentity {
	return claimPushIdentity{
		key:         key,
		expectedSHA: request.ExpectedSHA,
		cluster:     request.Cluster,
		taskID:      request.TaskID,
		spawnedAt:   request.SpawnedAt,
	}
}

// beginClaimPush registers an in-flight claim write under identity. It returns
// the shared call and true when this caller is the leader that must perform the
// write, or the existing call and false when an identical write is already in
// flight and this caller must wait for its result. The map is created lazily so
// a git built by struct literal (the internal tests do) still works.
func (g *git) beginClaimPush(identity claimPushIdentity) (*claimPushCall, bool) {
	g.claimPushesMu.Lock()
	defer g.claimPushesMu.Unlock()
	if g.claimPushes == nil {
		g.claimPushes = make(map[claimPushIdentity]*claimPushCall)
	}
	if existing, found := g.claimPushes[identity]; found {
		return existing, false
	}
	call := &claimPushCall{done: make(chan struct{})}
	g.claimPushes[identity] = call
	return call, true
}

// completeClaimPush publishes the leader's result to the waiting callers and
// removes the call from the in-flight map, so a later identical write starts a
// fresh push. The result is stored before done is closed.
func (g *git) completeClaimPush(
	identity claimPushIdentity,
	call *claimPushCall,
	sha string,
	err error,
) {
	g.claimPushesMu.Lock()
	call.sha = sha
	call.err = err
	delete(g.claimPushes, identity)
	g.claimPushesMu.Unlock()
	close(call.done)
}

// PutClaimRef creates or renews refs/<key> with the origin's compare-and-swap.
// It returns the new commit sha. A lease mismatch returns ErrRefConflict.
//
// Concurrent calls for the same write — the same ref, expected sha and claim
// metadata — share one origin push: the first caller performs it and the others
// wait for its result, so a client that retries an identical write while it is
// still in flight cannot spawn a second push.
//
// The origin push and commit-tree run without g.mu: the origin's
// compare-and-swap is the only correctness mechanism. The local claim-mirror
// ref update (updateClaimMirrorRef) serializes on g.mu so it cannot race
// Pull's git fetch updating the same refs/claim-mirror/* refs, and the call
// may wait for the repository lock until its context (opCtx) ends.
func (g *git) PutClaimRef(
	ctx context.Context,
	key string,
	request ClaimRefRequest,
) (string, error) {
	if err := ValidateClaimKey(ctx, key); err != nil {
		return "", err
	}
	if err := validateExpectedSHA(ctx, request.ExpectedSHA); err != nil {
		return "", err
	}
	if !g.hasRemote(ctx) {
		return "", errors.Wrap(ctx, ErrNoRemote, "no origin remote configured")
	}
	identity := newClaimPushIdentity(key, request)
	call, leader := g.beginClaimPush(identity)
	if !leader {
		select {
		case <-call.done:
			return call.sha, call.err
		case <-ctx.Done():
			return "", errors.Wrapf(
				ctx,
				ErrClaimPushWaitCancelled,
				"claim ref push cancelled while waiting for the in-flight push: %v",
				ctx.Err(),
			)
		}
	}
	sha, err := g.putClaimRefOnce(ctx, key, request)
	g.completeClaimPush(identity, call, sha, err)
	return sha, err
}

// putClaimRefOnce performs one claim-ref write: commit-tree, the lease push and
// the local mirror update. It is the body PutClaimRef shares among identical
// concurrent callers.
func (g *git) putClaimRefOnce(
	ctx context.Context,
	key string,
	request ClaimRefRequest,
) (string, error) {
	nonce, err := newClaimNonce(ctx)
	if err != nil {
		return "", err
	}
	message, err := json.Marshal(claimCommitMessage{
		Cluster:    request.Cluster,
		TaskID:     request.TaskID,
		LeaseUntil: request.LeaseUntil,
		SpawnedAt:  request.SpawnedAt,
		Nonce:      nonce,
	})
	if err != nil {
		return "", errors.Wrap(ctx, err, "marshal claim commit message")
	}
	opCtx, cancel := context.WithTimeout(
		context.WithoutCancel(ctx),
		g.claimPushTimeoutOrDefault().Duration(),
	)
	defer cancel()
	out, err := g.runCmdOutput(
		opCtx,
		g.repoPath,
		"commit-tree",
		emptyTreeSHA,
		"-m",
		string(message),
	)
	if err != nil {
		return "", errors.Wrap(opCtx, err, "git commit-tree")
	}
	sha := strings.TrimSpace(string(out))
	if err := g.pushClaimRef(opCtx, key, request.ExpectedSHA, sha); err != nil {
		return "", err
	}
	g.updateClaimMirrorRef(opCtx, key, sha)
	return sha, nil
}

// DeleteClaimRef deletes refs/<key> with the origin's compare-and-swap.
// A lease mismatch or an absent ref returns ErrRefConflict.
//
// The origin push runs without g.mu: the origin's compare-and-swap is the
// only correctness mechanism. The local claim-mirror ref removal
// (removeClaimMirrorRef) serializes on g.mu so it cannot race Pull's git fetch
// updating the same refs/claim-mirror/* refs, and the call may wait for the
// repository lock until its context (opCtx) ends.
func (g *git) DeleteClaimRef(ctx context.Context, key string, expectedSHA string) error {
	if err := ValidateClaimKey(ctx, key); err != nil {
		return err
	}
	if expectedSHA == "" {
		return errors.Wrap(ctx, ErrInvalidRefName, "expected sha must not be empty")
	}
	if err := validateExpectedSHA(ctx, expectedSHA); err != nil {
		return err
	}
	if !g.hasRemote(ctx) {
		return errors.Wrap(ctx, ErrNoRemote, "no origin remote configured")
	}
	opCtx, cancel := context.WithTimeout(
		context.WithoutCancel(ctx),
		g.claimPushTimeoutOrDefault().Duration(),
	)
	defer cancel()
	if err := g.pushClaimRef(opCtx, key, expectedSHA, ""); err != nil {
		return err
	}
	g.removeClaimMirrorRef(opCtx, key)
	return nil
}

// pushClaimRef pushes sha (or a deletion when sha is empty) to refs/<key> under
// the origin's compare-and-swap lease. It pushes exactly once and never retries.
func (g *git) pushClaimRef(ctx context.Context, key, expectedSHA, sha string) error {
	ref := "refs/" + key
	lease := "--force-with-lease=" + ref + ":" + expectedSHA
	start := g.currentDateTimeGetter.Now()
	out, err := g.runCmdRaw(ctx, g.repoPath, "push", lease, "origin", sha+":"+ref)
	g.metrics.ObserveGitOperation("push", time.Since(time.Time(start)).Seconds())
	if err == nil {
		return nil
	}
	if isLeaseConflict(string(out)) {
		return errors.Wrapf(ctx, ErrRefConflict, "push %s rejected", ref)
	}
	return errors.Wrapf(ctx, err, "git push %s: %s", ref, string(out))
}

// isLeaseConflict reports whether git push output describes a lost
// compare-and-swap race rather than a transport or hook failure.
func isLeaseConflict(output string) bool {
	for _, marker := range []string{
		"stale info",
		"remote ref does not exist",
		"cannot lock ref",
	} {
		if strings.Contains(output, marker) {
			return true
		}
	}
	for _, line := range strings.Split(output, "\n") {
		if !strings.Contains(line, "[remote rejected]") {
			continue
		}
		start := strings.LastIndex(line, "(")
		end := strings.LastIndex(line, ")")
		if start < 0 || end <= start {
			continue
		}
		reason := line[start+1 : end]
		for _, marker := range []string{
			"expected",
			"failed to update ref",
			"reference already exists",
			"reference does not exist",
			"incorrect old value provided",
		} {
			if strings.Contains(reason, marker) {
				return true
			}
		}
	}
	return false
}

// newClaimNonce returns 32 lowercase hex characters of fresh randomness. The
// nonce guarantees that two writes of the same claim never share a commit sha,
// so the lease check can never be skipped as "everything up-to-date".
func newClaimNonce(ctx context.Context) (string, error) {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return "", errors.Wrap(ctx, err, "generate claim nonce")
	}
	return hex.EncodeToString(buf), nil
}

// ValidateClaimKey rejects any key that is not a safe refs/claims/ ref name.
// The key is the full path below refs/, e.g. "claims/task/t-42".
func ValidateClaimKey(ctx context.Context, key string) error {
	if !strings.HasPrefix(key, claimKeyPrefix) {
		return errors.Wrapf(
			ctx,
			ErrInvalidRefName,
			"key %q must start with %q",
			key,
			claimKeyPrefix,
		)
	}
	if len(key) == len(claimKeyPrefix) {
		return errors.Wrapf(
			ctx,
			ErrInvalidRefName,
			"key %q has no components after %q",
			key,
			claimKeyPrefix,
		)
	}
	for _, component := range strings.Split(key, "/") {
		if component == "" || component == "." || component == ".." {
			return errors.Wrapf(
				ctx,
				ErrInvalidRefName,
				"key %q contains an empty or traversal component",
				key,
			)
		}
	}
	// #nosec G204 -- binary is hardcoded to "git"; the key is passed as a separate argument
	cmd := exec.CommandContext(ctx, "git", "check-ref-format", "refs/"+key)
	if out, err := cmd.CombinedOutput(); err != nil {
		return errors.Wrapf(ctx, ErrInvalidRefName, "invalid ref %q: %s", key, string(out))
	}
	return nil
}

// validateExpectedSHA accepts an empty sha or a full-length lowercase hex
// object id.
func validateExpectedSHA(ctx context.Context, sha string) error {
	if sha == "" {
		return nil
	}
	if !IsObjectID(sha) {
		return errors.Wrapf(ctx, ErrInvalidRefName, "invalid expected sha %q", sha)
	}
	return nil
}
