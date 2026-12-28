// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package git

import (
	"context"
	"strconv"
	"strings"

	"github.com/bborbe/errors"
)

// ResolverOption configures optional ConflictResolver behaviour.
type ResolverOption func(*resolverOptions)

type resolverOptions struct {
	remoteLockFields bool
}

// WithRemoteLockFields enables (or disables) the rule that the remote side's
// lock_* frontmatter fields are kept verbatim in merged content.
func WithRemoteLockFields(enabled bool) ResolverOption {
	return func(opts *resolverOptions) {
		opts.remoteLockFields = enabled
	}
}

// newResolverOptions applies options in order and returns the resolved options.
func newResolverOptions(options ...ResolverOption) resolverOptions {
	opts := resolverOptions{}
	for _, option := range options {
		option(&opts)
	}
	return opts
}

// applyRemoteLockFields rewrites merged content's lock_* fields to match the
// remote (theirs, index stage 3) side's copy of path verbatim. The rest of the
// merged content is left byte-identical. lockConflict reports that the conflict
// being merged carried a lock field on either side — needed because the scalar
// resolver strips lock entries before building merged, so merged alone no
// longer shows the lock.
//
// It fails closed with ErrConflictResolutionFailed whenever the remote lock
// state cannot be established and a lock field is present on either side:
//   - Stage 3 absent (the remote deleted the page): no remote lock; lock fields
//     are removed from the merged page.
//   - Remote page does not parse: the lenient reader decides. When it shows no
//     lock line and neither the merged page nor the conflict carries one, merged
//     is kept unchanged; otherwise ErrConflictResolutionFailed.
//   - Any other read or apply error: ErrConflictResolutionFailed when a lock
//     field is present on either side; a page without lock fields behaves as
//     before (merged is returned unchanged).
func applyRemoteLockFields(
	ctx context.Context,
	repoPath, path, merged string,
	lockConflict bool,
) (string, error) {
	remote, present, err := remoteConflictSide(ctx, repoPath, path)
	return applyRemoteLockFieldsFromRead(ctx, merged, remote, present, err, lockConflict)
}

// applyRemoteLockFieldsFromRead applies applyRemoteLockFieldsFromSide with the
// result of the stage-3 read, keeping the fail-closed rule for an unreadable
// remote side: a page that carries a lock key — in merged or in the conflict
// the merged page was built from — cannot be rewritten when the remote lock
// state is unknown.
func applyRemoteLockFieldsFromRead(
	ctx context.Context,
	merged, remote string,
	present bool,
	readErr error,
	lockConflict bool,
) (string, error) {
	if readErr != nil {
		if lockConflict || pageCarriesLockKey(merged) {
			return "", errors.Wrapf(
				ctx,
				ErrConflictResolutionFailed,
				"read remote conflict side for lock fields: %v",
				readErr,
			)
		}
		return merged, nil
	}
	return applyRemoteLockFieldsFromSide(ctx, merged, remote, present, lockConflict)
}

// applyRemoteLockFieldsFromSide rewrites merged content's lock_* fields to
// match the remote side's copy verbatim, given the already-read remote side
// (remote is stage 3's content and present reports whether stage 3 exists). It
// exists so a caller that must mutate the index before the rewrite (the
// quarantine path runs `git rm`, which drops the stage entries) can read the
// remote side first and apply it afterwards.
func applyRemoteLockFieldsFromSide(
	ctx context.Context,
	merged, remote string,
	present bool,
	lockConflict bool,
) (string, error) {
	if !present {
		return removeMergedLockFields(ctx, merged)
	}
	fields, _, parseErr := parseLockFields([]byte(remote))
	if parseErr != nil {
		lenient, _, hasLockID := parseLockFieldsLenient([]byte(remote))
		remoteShowsLock := hasLockID ||
			remoteCarriesLockFields(lenient) ||
			pageCarriesLockKey(remote)
		if remoteShowsLock || lockConflict || pageCarriesLockKey(merged) {
			return "", errors.Wrapf(
				ctx,
				ErrConflictResolutionFailed,
				"parse remote lock fields: %v",
				parseErr,
			)
		}
		return merged, nil
	}
	if remoteCarriesLockFields(fields) {
		updated, applyErr := withLockFields([]byte(merged), fields)
		if applyErr != nil {
			return "", errors.Wrapf(
				ctx,
				ErrConflictResolutionFailed,
				"apply remote lock fields: %v",
				applyErr,
			)
		}
		return string(updated), nil
	}
	return removeMergedLockFields(ctx, merged)
}

// removeMergedLockFields removes the lock_* fields from merged content. An
// apply error fails closed when the merged page carries lock fields.
func removeMergedLockFields(ctx context.Context, merged string) (string, error) {
	updated, err := withoutLockFields([]byte(merged))
	if err != nil {
		if pageCarriesLockKey(merged) {
			return "", errors.Wrapf(
				ctx,
				ErrConflictResolutionFailed,
				"remove merged lock fields: %v",
				err,
			)
		}
		return merged, nil
	}
	return string(updated), nil
}

// remoteConflictSide returns the remote (index stage 3) copy of path and
// whether that stage exists.
func remoteConflictSide(ctx context.Context, repoPath, path string) (string, bool, error) {
	present, err := gitStagePresent(ctx, repoPath, 3, path)
	if err != nil {
		return "", false, err
	}
	if !present {
		return "", false, nil
	}
	remote, err := runGitOutput(ctx, repoPath, "show", ":3:"+path)
	if err != nil {
		return "", false, err
	}
	return remote, true, nil
}

// gitStagePresent reports whether path has an index entry at stage (1 base,
// 2 ours, 3 theirs) during a merge.
func gitStagePresent(ctx context.Context, repoPath string, stage int, path string) (bool, error) {
	out, err := runGitOutput(ctx, repoPath, "ls-files", "--stage", "-z", "--", path)
	if err != nil {
		return false, err
	}
	want := strconv.Itoa(stage)
	for _, entry := range strings.Split(out, "\x00") {
		if entry == "" {
			continue
		}
		meta, entryPath, ok := strings.Cut(entry, "\t")
		if !ok || entryPath != path {
			continue
		}
		fields := strings.Fields(meta)
		if len(fields) == 3 && fields[2] == want {
			return true, nil
		}
	}
	return false, nil
}

// contentCarriesLockField reports whether content carries one of the five lock
// fields, without requiring parseable frontmatter or absent conflict markers —
// the conflicted working file carries "<<<<<<<" markers and both sides' lines,
// and either side's lock field counts. When content has a frontmatter block
// only that block is scanned, so column-0 body text shaped like a lock field
// does not count; without one the whole content is scanned.
func contentCarriesLockField(content string) bool {
	lines := strings.Split(content, "\n")
	start, end := 0, len(lines)
	if closing, ok := frontmatterLineBounds(lines); ok {
		start, end = 1, closing
	}
	for i := start; i < end; i++ {
		if key, ok := lockFieldKeyOf(lines[i]); ok && key != "" {
			return true
		}
	}
	return false
}

// pageCarriesLockKey reports whether content carries any lock_* key, by raw
// top-level line or by decoded top-level YAML key.
func pageCarriesLockKey(content string) bool {
	if len(rawTopLevelLockKeys([]byte(content))) > 0 {
		return true
	}
	keys, ok := decodedLockKeys([]byte(content))
	return ok && len(keys) > 0
}

// remoteCarriesLockFields reports whether the parsed remote copy carries any
// lock field at all. An empty struct means the remote side has no lock.
func remoteCarriesLockFields(fields LockFields) bool {
	return fields.LockCluster != "" ||
		fields.LockJob != "" ||
		fields.LockID != "" ||
		fields.LockValidUntil != "" ||
		len(fields.LockKeys) > 0
}
