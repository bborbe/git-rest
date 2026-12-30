// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package git

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/bborbe/errors"

	"github.com/bborbe/git-rest/pkg/metrics"
)

// fixCleanMergeDuplicateFrontmatter collapses duplicated top-level frontmatter
// keys left by a clean three-way merge and amends the merge commit, or
// quarantines a path whose duplicate cannot be collapsed. It is a no-op when
// HEAD is not a two-parent merge commit or no merged path carries a duplicate.
func (g *git) fixCleanMergeDuplicateFrontmatter(ctx context.Context) error {
	parents, err := g.mergeParentSHAs(ctx, "HEAD")
	if err != nil {
		return errors.Wrap(ctx, err, "read merge parents for duplicate-key check")
	}
	if len(parents) != 2 {
		return nil
	}
	out, err := g.runCmdOutput(
		ctx, g.repoPath, "diff", "--name-only", "-z", parents[0], "HEAD",
	)
	if err != nil {
		return errors.Wrap(ctx, err, "list clean-merge paths for duplicate-key check")
	}
	newerTheirs, newerOK := g.newerSideIsTheirs(ctx, parents[0], parents[1])
	ts := g.currentDateTimeGetter.Now().Unix()
	fixed, quarantined, err := g.collapseDuplicateFrontmatterPaths(
		ctx,
		splitNULPaths(string(out)),
		parents[0],
		parents[1],
		newerTheirs,
		newerOK,
		ts,
		parents[0],
	)
	if err != nil {
		return err
	}
	if len(fixed) == 0 && len(quarantined) == 0 {
		return nil
	}
	if amendErr := g.runCmd(
		ctx, g.repoPath, "commit", "--amend", "--no-edit",
	); amendErr != nil {
		return errors.Wrap(ctx, amendErr, "amend clean merge after duplicate-key collapse")
	}
	slog.InfoContext(
		ctx,
		"git-rest: clean merge duplicate frontmatter keys handled",
		"fixed",
		fixed,
		"quarantined",
		quarantined,
	)
	return nil
}

// collapseMergeDuplicateFrontmatterBeforeCommit inspects every path staged for
// the merge commit — including cleanly auto-merged files the conflict resolver
// never touched — collapses duplicated top-level frontmatter keys to the newer
// merge-parent side's value, and quarantines a path whose duplicate cannot be
// collapsed. resolved and quarantined are updated so the merge commit message
// stays accurate.
func (g *git) collapseMergeDuplicateFrontmatterBeforeCommit(
	ctx context.Context,
	ts int64,
	resolved, quarantined *[]string,
) error {
	out, err := g.runCmdOutput(ctx, g.repoPath, "diff", "--cached", "--name-only", "-z")
	if err != nil {
		return errors.Wrap(ctx, err, "list staged merge paths for duplicate-key check")
	}
	newerTheirs, newerOK := g.newerSideIsTheirs(ctx, "HEAD", "MERGE_HEAD")
	fixed, newlyQuarantined, err := g.collapseDuplicateFrontmatterPaths(
		ctx,
		splitNULPaths(string(out)),
		"HEAD",
		"MERGE_HEAD",
		newerTheirs,
		newerOK,
		ts,
		"HEAD",
	)
	if err != nil {
		return err
	}
	for _, path := range newlyQuarantined {
		*resolved = removePath(*resolved, path)
		*quarantined = append(*quarantined, path)
	}
	if len(fixed) > 0 || len(newlyQuarantined) > 0 {
		slog.InfoContext(
			ctx,
			"git-rest: resolved merge duplicate frontmatter keys handled",
			"fixed",
			fixed,
			"quarantined",
			newlyQuarantined,
		)
	}
	return nil
}

// collapseDuplicateFrontmatterPaths handles duplicated top-level frontmatter
// keys in paths that carry the merge result in the working tree. A duplicate
// collapses to the newer merge-parent side's value; a path that cannot be
// collapsed is quarantined and its canonical copy restored from restoreRef.
func (g *git) collapseDuplicateFrontmatterPaths(
	ctx context.Context,
	paths []string,
	oursRef, theirsRef string,
	newerTheirs, newerOK bool,
	ts int64,
	restoreRef string,
) (fixed []string, quarantined []string, err error) {
	for _, path := range paths {
		select {
		case <-ctx.Done():
			return fixed, quarantined, errors.Wrap(
				ctx, ctx.Err(), "duplicate-key check cancelled",
			)
		default:
		}
		if !g.mergeDuplicateCheckPath(path) {
			continue
		}
		wasFixed, wasQuarantined, handleErr := g.handleMergeDuplicateFrontmatterPath(
			ctx, path, oursRef, theirsRef, newerTheirs, newerOK, ts, restoreRef,
		)
		if handleErr != nil {
			return nil, nil, handleErr
		}
		if wasFixed {
			fixed = append(fixed, path)
		}
		if wasQuarantined {
			quarantined = append(quarantined, path)
		}
	}
	return fixed, quarantined, nil
}

// mergeDuplicateCheckPath reports whether path is a safe markdown path outside
// _conflicts/ that the duplicate-key check should inspect.
func (g *git) mergeDuplicateCheckPath(path string) bool {
	if path == "" || isUnderConflictsDir(path) ||
		!strings.EqualFold(filepath.Ext(path), ".md") {
		return false
	}
	unsafe, _ := unsafeConflictPath(g.repoPath, path)
	return !unsafe
}

// handleMergeDuplicateFrontmatterPath collapses or quarantines one path whose
// merged content carries a duplicated top-level frontmatter key.
func (g *git) handleMergeDuplicateFrontmatterPath(
	ctx context.Context,
	path, oursRef, theirsRef string,
	newerTheirs, newerOK bool,
	ts int64,
	restoreRef string,
) (fixed, quarantined bool, err error) {
	raw, readable, readErr := g.readMergeDuplicatePath(ctx, path)
	if readErr != nil || !readable {
		return false, false, readErr
	}
	duplicates := duplicateFrontmatterKeys(string(raw))
	if len(duplicates) == 0 {
		return false, false, nil
	}
	if newerOK {
		wasFixed, collapseErr := g.tryCollapseMergedPath(
			ctx, path, string(raw), oursRef, theirsRef, newerTheirs, duplicates,
		)
		if collapseErr != nil {
			return false, false, collapseErr
		}
		if wasFixed {
			return true, false, nil
		}
	}
	if !g.quarantineDuplicateFrontmatterPath(
		ctx, path, restoreRef, theirsRef, ts, contentCarriesLockField(string(raw)),
	) {
		return false, false, errors.Errorf(
			ctx, "quarantine duplicate-key path %q failed", path,
		)
	}
	return false, true, nil
}

// readMergeDuplicatePath reads path's merged content. readable is false when
// the path does not exist in the working tree (deleted by the merge).
func (g *git) readMergeDuplicatePath(
	ctx context.Context,
	path string,
) (raw []byte, readable bool, err error) {
	raw, readErr := os.ReadFile(
		filepath.Join(g.repoPath, path),
	) // #nosec G304 -- path validated by unsafeConflictPath
	if readErr != nil {
		if os.IsNotExist(readErr) {
			return nil, false, nil
		}
		return nil, false, errors.Wrapf(ctx, readErr, "read merged path %q", path)
	}
	return raw, true, nil
}

// tryCollapseMergedPath collapses path's duplicated keys to the newer side's
// value, writes and stages the result, and reports whether it changed.
func (g *git) tryCollapseMergedPath(
	ctx context.Context,
	path, raw, oursRef, theirsRef string,
	newerTheirs bool,
	duplicates []string,
) (bool, error) {
	ours, _ := g.showFileAt(ctx, oursRef, path)
	theirs, _ := g.showFileAt(ctx, theirsRef, path)
	collapsed, ok := collapseDuplicateFrontmatterKeys(
		raw, string(ours), string(theirs), newerTheirs,
	)
	if !ok || collapsed == raw {
		return false, nil
	}
	if writeErr := os.WriteFile(
		filepath.Join(g.repoPath, path), []byte(collapsed), 0o600,
	); writeErr != nil { // #nosec G703 -- path validated by unsafeConflictPath
		return false, errors.Wrapf(ctx, writeErr, "write collapsed path %q", path)
	}
	if addErr := g.runCmd(ctx, g.repoPath, "add", "--", path); addErr != nil {
		return false, errors.Wrapf(ctx, addErr, "stage collapsed path %q", path)
	}
	slog.InfoContext(
		ctx,
		"git-rest: collapsed duplicate frontmatter keys",
		"path",
		path,
		"keys",
		duplicates,
		"newer_side_theirs",
		newerTheirs,
	)
	return true, nil
}

// quarantineDuplicateFrontmatterPath moves path's merged content into
// _conflicts/ and restores the canonical copy from restoreRef when that ref
// carries the path. It mirrors quarantineOne without the remote-lock rewrite:
// the restored canonical is the local side verbatim, so its lock fields are
// kept as they were.
func (g *git) quarantineDuplicateFrontmatterPath(
	ctx context.Context,
	path, restoreRef, theirsRef string,
	ts int64,
	lockConflict bool,
) bool {
	raw, readErr := os.ReadFile(
		filepath.Join(g.repoPath, path),
	) // #nosec G304 -- path comes from git's own path list
	if readErr != nil {
		g.recordDuplicateQuarantineFailure(
			ctx, "read duplicate-key path for quarantine failed", path, readErr,
		)
		return false
	}
	if rmErr := g.runCmd(ctx, g.repoPath, "rm", "--", path); rmErr != nil {
		g.recordDuplicateQuarantineFailure(
			ctx, "git rm duplicate-key path for quarantine failed", path, rmErr,
		)
		return false
	}
	destRel := quarantineDestPath(path, ts)
	if !g.stageDuplicateQuarantineCopy(ctx, path, destRel, raw) {
		return false
	}
	if !g.restoreDuplicateQuarantineCanonical(ctx, path, restoreRef, theirsRef, lockConflict) {
		return false
	}
	g.metrics.IncQuarantinedFiles()
	g.metrics.IncQuarantineCause(metrics.QuarantineCauseOther)
	slog.WarnContext(
		ctx,
		"git-rest: quarantined path with uncollapsible duplicate frontmatter key",
		"path",
		path,
		"dest",
		destRel,
	)
	return true
}

// stageDuplicateQuarantineCopy writes raw to destRel and stages it.
func (g *git) stageDuplicateQuarantineCopy(
	ctx context.Context,
	path, destRel string,
	raw []byte,
) bool {
	destAbs := filepath.Join(g.repoPath, destRel)
	if mkErr := os.MkdirAll(filepath.Dir(destAbs), 0o750); mkErr != nil {
		g.recordDuplicateQuarantineFailure(
			ctx, "mkdir dest for duplicate-key quarantine failed", path, mkErr,
		)
		return false
	}
	if wErr := os.WriteFile(destAbs, raw, 0o600); wErr != nil { //nolint:gosec
		g.recordDuplicateQuarantineFailure(
			ctx, "write dest for duplicate-key quarantine failed", path, wErr,
		)
		return false
	}
	if addErr := g.runCmd(ctx, g.repoPath, "add", "--", destRel); addErr != nil {
		g.recordDuplicateQuarantineFailure(
			ctx, "git add dest for duplicate-key quarantine failed", path, addErr,
		)
		return false
	}
	return true
}

// restoreDuplicateQuarantineCanonical restores path from restoreRef and stages
// it when that ref carries the path. With the lock path enabled, the remote
// (theirsRef) side's lock_* fields are carried into the restored canonical
// verbatim, mirroring quarantineOne's remote-lock preservation.
func (g *git) restoreDuplicateQuarantineCanonical(
	ctx context.Context,
	path, restoreRef, theirsRef string,
	lockConflict bool,
) bool {
	ours, showErr := g.showFileAt(ctx, restoreRef, path)
	if showErr != nil {
		if errors.Is(showErr, ErrNotFound) {
			return true
		}
		g.recordDuplicateQuarantineFailure(
			ctx, "read restore ref for duplicate-key quarantine failed", path, showErr,
		)
		return false
	}
	restored := string(ours)
	if g.lockEnabled {
		remote, present, remoteErr := g.remoteSideContent(ctx, theirsRef, path)
		updated, applyErr := applyRemoteLockFieldsFromRead(
			ctx, restored, remote, present, remoteErr, lockConflict,
		)
		if applyErr != nil {
			g.recordDuplicateQuarantineFailure(
				ctx, "preserve remote lock fields after duplicate-key quarantine failed", path,
				applyErr,
			)
			return false
		}
		restored = updated
	}
	restoredAbs := filepath.Join(g.repoPath, path)
	if mkErr := os.MkdirAll(filepath.Dir(restoredAbs), 0o750); mkErr != nil {
		g.recordDuplicateQuarantineFailure(
			ctx, "mkdir restore dir after duplicate-key quarantine failed", path, mkErr,
		)
		return false
	}
	if wErr := os.WriteFile(
		restoredAbs, []byte(restored), 0o600,
	); wErr != nil { // #nosec G703 -- path validated by unsafeConflictPath
		g.recordDuplicateQuarantineFailure(
			ctx, "restore canonical after duplicate-key quarantine failed", path, wErr,
		)
		return false
	}
	if addErr := g.runCmd(ctx, g.repoPath, "add", "--", path); addErr != nil {
		g.recordDuplicateQuarantineFailure(
			ctx, "stage restored canonical after duplicate-key quarantine failed", path, addErr,
		)
		return false
	}
	return true
}

// remoteSideContent reads path at theirsRef. present is false when that ref
// does not carry the path.
func (g *git) remoteSideContent(
	ctx context.Context,
	theirsRef, path string,
) (content string, present bool, err error) {
	raw, showErr := g.showFileAt(ctx, theirsRef, path)
	if showErr != nil {
		if errors.Is(showErr, ErrNotFound) {
			return "", false, nil
		}
		return "", false, showErr
	}
	return string(raw), true, nil
}

// recordDuplicateQuarantineFailure increments the quarantine IO failure
// counter and logs the failure.
func (g *git) recordDuplicateQuarantineFailure(
	ctx context.Context,
	message, path string,
	err error,
) {
	g.metrics.IncResolverFailure(quarantineFailureIO)
	slog.ErrorContext(ctx, "git-rest: "+message, "path", path, "err", err.Error())
}

// mergeParentSHAs returns the parent commit ids of rev.
func (g *git) mergeParentSHAs(ctx context.Context, rev string) ([]string, error) {
	out, err := g.runCmdOutput(ctx, g.repoPath, "rev-list", "--parents", "-n", "1", rev)
	if err != nil {
		return nil, errors.Wrapf(ctx, err, "rev-list --parents %s", rev)
	}
	fields := strings.Fields(string(out))
	if len(fields) < 1 {
		return nil, nil
	}
	return fields[1:], nil
}

// newerSideIsTheirs reports whether theirsRef's committer timestamp is newer
// than oursRef's, and whether both timestamps were readable.
func (g *git) newerSideIsTheirs(
	ctx context.Context,
	oursRef, theirsRef string,
) (bool, bool) {
	oursTime, oursErr := gitCommitTimestamp(ctx, g.repoPath, oursRef)
	theirsTime, theirsErr := gitCommitTimestamp(ctx, g.repoPath, theirsRef)
	if oursErr != nil || theirsErr != nil {
		return false, false
	}
	return theirsTime > oursTime, true
}

// splitNULPaths splits git's -z path output into paths, dropping empty entries.
func splitNULPaths(out string) []string {
	parts := strings.Split(out, "\x00")
	paths := make([]string, 0, len(parts))
	for _, part := range parts {
		if part != "" {
			paths = append(paths, part)
		}
	}
	return paths
}

// removePath returns paths without any occurrence of target.
func removePath(paths []string, target string) []string {
	out := make([]string, 0, len(paths))
	for _, path := range paths {
		if path != target {
			out = append(out, path)
		}
	}
	return out
}
