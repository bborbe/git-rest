// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package git

import (
	"context"
	stderrors "errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/bborbe/errors"
	"github.com/golang/glog"

	"github.com/bborbe/git-rest/pkg/metrics"
)

// resolverFailureVaultAPI labels a conflict the vault-api merge path could not
// resolve — an unreachable service, a refused request, or a returned Reason.
// Every such case falls through to the fallback resolver, so this counter
// measures how often the automatic path declined rather than how often the
// merge failed outright. The four branches are split into distinct categories
// so a deliberate decline is separable from a resolver break.
const (
	resolverFailureVaultAPINoSides      = "vault_api_no_three_sides"
	resolverFailureVaultAPIError        = "vault_api_error"
	resolverFailureVaultAPIDeclined     = "vault_api_declined"
	resolverFailureVaultAPIEmptyContent = "vault_api_empty_content"
)

// quarantineCauseError tags a resolver error with the branch that produced it,
// so the quarantine path can label the quarantine with its cause. It unwraps to
// the underlying error, so existing error handling is unchanged.
type quarantineCauseError struct {
	cause metrics.QuarantineCause
	err   error
}

func (e *quarantineCauseError) Error() string { return e.err.Error() }

func (e *quarantineCauseError) Unwrap() error { return e.err }

func (e *quarantineCauseError) QuarantineCause() metrics.QuarantineCause { return e.cause }

// withQuarantineCause tags err with cause. A nil err is returned unchanged, so
// a fallback that resolved the file is never wrapped.
func withQuarantineCause(err error, cause metrics.QuarantineCause) error {
	if err == nil {
		return nil
	}
	return &quarantineCauseError{cause: cause, err: err}
}

// QuarantineCauseFromError returns the cause tagged on err by a resolver, or
// metrics.QuarantineCauseOther when err carries no tag. It is the single place
// the cause is read back, and it must traverse the errors.Wrapf that Resolve
// applies per path.
func QuarantineCauseFromError(err error) metrics.QuarantineCause {
	var qce *quarantineCauseError
	if errors.As(err, &qce) {
		return qce.QuarantineCause()
	}
	return metrics.QuarantineCauseOther
}

// Side is one side of a diverged file as vault-api's merge endpoint expects it:
// the file's content at that revision plus the revision's committer time, which
// the merge uses to break ties between two edits to the same frontmatter key.
type Side struct {
	Content       string
	CommitterTime time.Time
}

// VaultAPIMergeResult reports what the merge decided. Result is "merged" or
// "quarantined"; Reason names why a quarantine happened.
type VaultAPIMergeResult struct {
	Result string `json:"result"`
	Reason string `json:"reason"`
	// Content carries the merged bytes. The resolver asks vault-api not to apply
	// the merge, because this process is mid-pull holding the repository mutex:
	// a write back through git-rest's own API waits on the lock the pull holds,
	// and the request never returns.
	Content string `json:"content"`
}

// vaultAPIMerged is the only Result that means the file was reconciled. Any
// other value — a quarantine, or a shape this client does not recognise — is
// treated as a decline so the caller falls back.
const vaultAPIMerged = "merged"

// VaultAPIMergeClient resolves a diverged file through vault-api's
// POST /api/v1/merge. It exists as an interface so the resolver can be tested
// without an HTTP server.
//
//counterfeiter:generate -o ../../mocks/vault_api_merge_client.go --fake-name FakeVaultAPIMergeClient . VaultAPIMergeClient
type VaultAPIMergeClient interface {
	Merge(ctx context.Context, path string, base, ours, theirs Side) (VaultAPIMergeResult, error)
}

// NewVaultAPIMergeResolver returns a ConflictResolver that hands each conflicted
// path to vault-api and stages whatever the merge wrote.
//
// It exists because git-rest is the only process that sees a divergence: the
// pull runs here, and the three sides exist only while the merge is open, as
// index stages 1/2/3. vault-api owns the merge itself — the per-key frontmatter
// rules — and writes the result through git-rest's own write API, so this
// resolver's job is to supply the sides and then stage the outcome.
//
// fallback is invoked per path whenever vault-api cannot resolve: it is
// unreachable, it answers a quarantine (a body both sides edited differently
// carries no content to stage), or it returns any other failure. The fallback
// keeps the pre-existing YAML-merge behaviour, so enabling this path can only
// add resolutions, never remove one.
func NewVaultAPIMergeResolver(
	repoPath string,
	client VaultAPIMergeClient,
	fallback ConflictResolver,
	m metrics.Metrics,
	options ...ResolverOption,
) ConflictResolver {
	opts := newResolverOptions(options...)
	return &vaultAPIMergeResolver{
		repoPath:         repoPath,
		client:           client,
		fallback:         fallback,
		metrics:          m,
		sideTimes:        gitMergeSideTimes(repoPath),
		remoteLockFields: opts.remoteLockFields,
	}
}

type vaultAPIMergeResolver struct {
	repoPath         string
	client           VaultAPIMergeClient
	fallback         ConflictResolver
	metrics          metrics.Metrics
	sideTimes        func(ctx context.Context) (ours int64, theirs int64, err error)
	remoteLockFields bool
}

// Resolve handles each conflicted path independently. A path vault-api cannot
// resolve falls back on its own; the remaining paths still get their turn,
// which is deliberately unlike yamlMergeResolver's abort-on-first-failure: a
// decline here is an expected outcome, not a broken state.
func (r *vaultAPIMergeResolver) Resolve(ctx context.Context, conflictedPaths []string) error {
	for _, path := range conflictedPaths {
		select {
		case <-ctx.Done():
			return errors.Wrap(ctx, ctx.Err(), "context cancelled")
		default:
		}
		if err := r.resolveOne(ctx, path); err != nil {
			return errors.Wrapf(ctx, err, "resolve conflict %q", path)
		}
	}
	return nil
}

// applyLockFields rewrites content's lock fields to the remote side's copy
// verbatim. lockConflict is derived from the three conflict sides, not from
// content: the merged result may have dropped a lock field one of the sides
// carried, and an unreadable remote side must then fail closed.
func (r *vaultAPIMergeResolver) applyLockFields(
	ctx context.Context, path, content string, base, ours, theirs Side,
) (string, error) {
	lockConflict := pageCarriesLockKey(base.Content) ||
		pageCarriesLockKey(ours.Content) ||
		pageCarriesLockKey(theirs.Content)
	return applyRemoteLockFields(ctx, r.repoPath, path, content, lockConflict)
}

func (r *vaultAPIMergeResolver) resolveOne(ctx context.Context, path string) error {
	base, ours, theirs, err := r.sides(ctx, path)
	if err != nil {
		// No three sides means this conflict is not a modify/modify one — an
		// add/add or delete/modify conflict has no base, and a merge of one
		// side against nothing is not a merge. Leave it to the fallback.
		r.metrics.IncResolverFailure(resolverFailureVaultAPINoSides)
		glog.Infof("vault-api-merge-resolver: %q has no three sides (%v), falling back", path, err)
		return withQuarantineCause(
			r.fallback.Resolve(ctx, []string{path}),
			metrics.QuarantineCauseNoThreeSides,
		)
	}

	result, err := r.client.Merge(ctx, path, base, ours, theirs)
	if err != nil {
		r.metrics.IncResolverFailure(resolverFailureVaultAPIError)
		glog.Warningf(
			"vault-api-merge-resolver: %q merge request failed: %v, falling back",
			path,
			err,
		)
		return withQuarantineCause(
			r.fallback.Resolve(ctx, []string{path}),
			metrics.QuarantineCauseBreak,
		)
	}
	if result.Result != vaultAPIMerged {
		r.metrics.IncResolverFailure(resolverFailureVaultAPIDeclined)
		glog.Infof(
			"vault-api-merge-resolver: %q declined (result=%q reason=%q), falling back",
			path,
			result.Result,
			result.Reason,
		)
		return withQuarantineCause(
			r.fallback.Resolve(ctx, []string{path}),
			metrics.QuarantineCauseDeclined,
		)
	}

	// vault-api returns the merged bytes rather than writing them, because this
	// process is mid-pull holding the repository mutex: a write back through
	// git-rest's own API would wait on the lock the pull holds and never return
	// (measured — the client timed out at 30s with vault-api's handler still
	// blocked). So the write is this resolver's, and the puller's merge commit
	// picks the file up from the index.
	if result.Content == "" {
		r.metrics.IncResolverFailure(resolverFailureVaultAPIEmptyContent)
		glog.Warningf(
			"vault-api-merge-resolver: %q reported merged with no content, falling back",
			path,
		)
		return withQuarantineCause(
			r.fallback.Resolve(ctx, []string{path}),
			metrics.QuarantineCauseEmptyContent,
		)
	}
	content := result.Content
	if r.remoteLockFields {
		locked, lockErr := r.applyLockFields(ctx, path, content, base, ours, theirs)
		if lockErr != nil {
			glog.Warningf(
				"vault-api-merge-resolver: %q apply remote lock fields failed: %v",
				path,
				lockErr,
			)
			return lockErr
		}
		content = locked
	}
	if err := r.writeMerged(path, content); err != nil {
		r.metrics.IncResolverFailure(resolverFailureWrite)
		glog.Warningf("vault-api-merge-resolver: write %q failed: %v, falling back", path, err)
		return r.fallback.Resolve(ctx, []string{path})
	}

	if err := runGitAdd(ctx, r.repoPath, path); err != nil {
		r.metrics.IncResolverFailure(resolverFailureGitAdd)
		glog.Warningf("vault-api-merge-resolver: git add %q failed: %v", path, err)
		return errors.Wrap(ctx, ErrConflictResolutionFailed, "git add merged file")
	}
	r.metrics.IncAutoresolved()
	glog.Infof("vault-api-merge-resolver: %q merged by vault-api", path)
	return nil
}

// writeMerged writes the merged bytes into the working tree, refusing a path
// that escapes the repository. The path comes from git's own merge output, but
// it also reaches a filesystem write, so it is confined here as the YAML
// resolver confines its own.
func (r *vaultAPIMergeResolver) writeMerged(path, content string) error {
	abs, err := r.safePath(path)
	if err != nil {
		return err
	}
	return os.WriteFile(
		abs,
		normalizeTaskPhase(path, []byte(content)),
		0o600,
	) // #nosec G304 -- confined by safePath
}

// safePath joins the repo root with path, rejecting an absolute path or one that
// resolves outside the root.
func (r *vaultAPIMergeResolver) safePath(path string) (string, error) {
	if path == "" || filepath.IsAbs(path) {
		return "", stderrors.New("path is empty or absolute")
	}
	joined := filepath.Join(r.repoPath, path)
	cleanRoot := filepath.Clean(r.repoPath)
	if !strings.HasPrefix(joined, cleanRoot+string(filepath.Separator)) {
		return "", stderrors.New("path escapes repo root")
	}
	return joined, nil
}

// sides reads the three versions of path out of the merge's index stages and
// pairs each with its committer time. Stage 1 is the merge base, 2 is ours
// (HEAD), 3 is theirs (MERGE_HEAD).
//
// The times come from the commits rather than the blobs: git stores no committer
// time on a blob, and the merge needs the times to decide which side's edit to a
// shared key is newer.
func (r *vaultAPIMergeResolver) sides(
	ctx context.Context, path string,
) (base, ours, theirs Side, err error) {
	baseContent, err := runGitOutput(ctx, r.repoPath, "show", ":1:"+path)
	if err != nil {
		return Side{}, Side{}, Side{}, errors.Wrap(ctx, err, "read base stage")
	}
	oursContent, err := runGitOutput(ctx, r.repoPath, "show", ":2:"+path)
	if err != nil {
		return Side{}, Side{}, Side{}, errors.Wrap(ctx, err, "read ours stage")
	}
	theirsContent, err := runGitOutput(ctx, r.repoPath, "show", ":3:"+path)
	if err != nil {
		return Side{}, Side{}, Side{}, errors.Wrap(ctx, err, "read theirs stage")
	}

	oursSeconds, theirsSeconds, err := r.sideTimes(ctx)
	if err != nil {
		return Side{}, Side{}, Side{}, errors.Wrap(ctx, err, "read merge-parent times")
	}
	baseSeconds, err := r.baseTime(ctx)
	if err != nil {
		return Side{}, Side{}, Side{}, errors.Wrap(ctx, err, "read merge-base time")
	}

	base = Side{
		Content:       baseContent,
		CommitterTime: time.Unix(baseSeconds, 0).UTC(),
	}
	ours = Side{
		Content:       oursContent,
		CommitterTime: time.Unix(oursSeconds, 0).UTC(),
	}
	theirs = Side{
		Content:       theirsContent,
		CommitterTime: time.Unix(theirsSeconds, 0).UTC(),
	}
	return base, ours, theirs, nil
}

// baseTime returns the committer timestamp of the merge base of HEAD and
// MERGE_HEAD — the commit stage 1 was taken from.
func (r *vaultAPIMergeResolver) baseTime(ctx context.Context) (int64, error) {
	theirsSHA, err := gitMergeHeadSHA(ctx, r.repoPath)
	if err != nil {
		return 0, err
	}
	out, err := runGitOutput(ctx, r.repoPath, "merge-base", "HEAD", theirsSHA)
	if err != nil {
		return 0, err
	}
	baseSHA := strings.TrimSpace(out)
	if baseSHA == "" {
		return 0, errors.New(ctx, "git merge-base returned an empty revision")
	}
	return gitCommitTimestamp(ctx, r.repoPath, baseSHA)
}

// runGitAdd stages one path. It mirrors yamlMergeResolver.runGitAdd, which is a
// method; this resolver needs the same behaviour per path and has no receiver
// state to carry it.
func runGitAdd(ctx context.Context, repoPath, path string) error {
	_, err := runGitOutput(ctx, repoPath, "add", "--", path)
	return err
}
