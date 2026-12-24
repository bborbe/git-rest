// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package git

import (
	"context"
	"log/slog"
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
// merged content is left byte-identical. A failure to read the remote side is
// logged WARN and the merged content is returned unchanged.
func applyRemoteLockFields(ctx context.Context, repoPath, path, merged string) string {
	remote, err := runGitOutput(ctx, repoPath, "show", ":3:"+path)
	if err != nil {
		slog.WarnContext(
			ctx,
			"git-rest: read remote conflict side for lock fields failed",
			"path",
			path,
			"error",
			err.Error(),
		)
		return merged
	}
	fields, _, err := parseLockFields([]byte(remote))
	if err != nil {
		slog.WarnContext(
			ctx,
			"git-rest: parse remote lock fields failed",
			"path",
			path,
			"error",
			err.Error(),
		)
		return merged
	}
	var updated []byte
	if remoteCarriesLockFields(fields) {
		updated, err = withLockFields([]byte(merged), fields)
	} else {
		updated, err = withoutLockFields([]byte(merged))
	}
	if err != nil {
		slog.WarnContext(
			ctx,
			"git-rest: apply remote lock fields failed",
			"path",
			path,
			"error",
			err.Error(),
		)
		return merged
	}
	return string(updated)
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
