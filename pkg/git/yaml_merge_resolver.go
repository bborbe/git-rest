// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package git

import (
	"bytes"
	"context"
	stderrors "errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/bborbe/errors"
	"github.com/golang/glog"
	"gopkg.in/yaml.v3"

	"github.com/bborbe/git-rest/pkg/metrics"
)

// Failure category labels emitted on git_rest_resolver_failures_total{category=...}.
const (
	resolverFailureYAMLParse  = "yaml_parse_failed"
	resolverFailureNoFront    = "no_frontmatter"
	resolverFailureWrite      = "write_failed"
	resolverFailureGitAdd     = "git_add_failed"
	resolverFailureUnsafePath = "unsafe_path"
)

// NewYAMLMergeResolver returns a ConflictResolver that deep-merges YAML frontmatter
// in conflicted markdown files. For each conflicted path it:
//
//  1. Reads the working-tree file (still containing git's three-way merge markers).
//  2. Extracts the "ours" and "theirs" sides of each conflict region.
//  3. Parses the YAML frontmatter on both sides; deep-merges keys (theirs wins on overlap).
//  4. Combines bodies per the rules in the spec (theirs if non-empty, else ours; both
//     differ → "ours\n\ntheirs").
//  5. Writes the merged file back and runs `git add -- <path>`.
//
// On any failure (YAML parse error, missing frontmatter delimiter pair on either side,
// disk write failure, git add failure) it increments the corresponding failure-category
// counter, emits a Warningf log line naming the path, and returns ErrConflictResolutionFailed.
// The caller (the puller) runs `git merge --abort` and surfaces the sentinel.
func NewYAMLMergeResolver(
	repoPath string,
	m metrics.Metrics,
	options ...ResolverOption,
) ConflictResolver {
	opts := newResolverOptions(options...)
	return &yamlMergeResolver{
		repoPath:         repoPath,
		metrics:          m,
		sideTimes:        gitMergeSideTimes(repoPath),
		baseContent:      gitBaseContent(repoPath),
		remoteLockFields: opts.remoteLockFields,
	}
}

type yamlMergeResolver struct {
	repoPath         string
	metrics          metrics.Metrics
	sideTimes        func(ctx context.Context) (ours int64, theirs int64, err error)
	baseContent      func(ctx context.Context, path string) (string, error)
	remoteLockFields bool
}

// finalContent applies the post-processing shared by both write paths: it
// normalizes the documented phase alias and, when the lock path is enabled,
// rewrites the lock_* fields to the remote side's copy verbatim. lockConflict
// reports that the raw conflict carried a lock field on either side, which the
// scalar resolver may have stripped from content; it keeps the fail-closed
// rule for an unreadable remote side. It returns an error when the remote lock
// state cannot be established and a lock field is present on either side.
func (r *yamlMergeResolver) finalContent(
	ctx context.Context,
	path, content string,
	lockConflict bool,
) (string, error) {
	normalized := string(normalizeTaskPhase(path, []byte(content)))
	if r.remoteLockFields {
		return applyRemoteLockFields(ctx, r.repoPath, path, normalized, lockConflict)
	}
	return normalized, nil
}

// Resolve handles each conflicted path in order. The first path that cannot be resolved
// aborts the loop and returns ErrConflictResolutionFailed; subsequent paths are NOT
// attempted (the puller will run `git merge --abort` and the next pull retries from a
// clean state).
func (r *yamlMergeResolver) Resolve(ctx context.Context, conflictedPaths []string) error {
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

func (r *yamlMergeResolver) resolveOne(ctx context.Context, path string) error {
	abs, err := r.safePath(path)
	if err != nil {
		r.metrics.IncResolverFailure(resolverFailureUnsafePath)
		glog.Warningf("yaml-merge-resolver: unsafe path %q: %v", path, err)
		return errors.Wrap(ctx, ErrConflictResolutionFailed, "unsafe conflict path")
	}

	raw, err := os.ReadFile(abs) // #nosec G304 -- path validated by safePath
	if err != nil {
		r.metrics.IncResolverFailure(resolverFailureWrite)
		glog.Warningf("yaml-merge-resolver: read %q: %v", path, err)
		return errors.Wrap(ctx, ErrConflictResolutionFailed, "read conflicted file")
	}

	ours, theirs, ok := splitConflictSides(string(raw))
	if !ok {
		if applied, ruleErr := r.applyPartitionedRules(ctx, path, abs, string(raw)); applied {
			return ruleErr
		}
		r.metrics.IncResolverFailure(resolverFailureNoFront)
		glog.Warningf("yaml-merge-resolver: %q has no parseable conflict region", path)
		return errors.Wrap(ctx, ErrConflictResolutionFailed, "no conflict region")
	}

	_, _, oursOK := splitFrontmatter(ours)
	_, _, theirsOK := splitFrontmatter(theirs)
	if !oursOK || !theirsOK {
		if applied, ruleErr := r.applyPartitionedRules(ctx, path, abs, string(raw)); applied {
			return ruleErr
		}
		r.metrics.IncResolverFailure(resolverFailureNoFront)
		glog.Warningf(
			"yaml-merge-resolver: %q has no frontmatter delimiter pair on one side and the scalar-frontmatter and body rules do not apply",
			path,
		)
		return errors.Wrap(ctx, ErrConflictResolutionFailed, "no frontmatter delimiter pair")
	}

	lines := strings.Split(string(raw), "\n")
	regions, regionsOK := enumerateConflictRegions(lines)
	if !regionsOK {
		return errors.Wrap(ctx, ErrConflictResolutionFailed, "enumerate conflict regions")
	}
	replacements, err := r.resolveRegionReplacements(ctx, path, lines, regions)
	if err != nil {
		return err
	}
	final, err := r.finalContent(
		ctx,
		path,
		spliceConflictRegions(lines, regions, replacements),
		conflictCarriesLockKey(string(raw), regions),
	)
	if err != nil {
		return err
	}

	// #nosec G703 -- path validated by safePath
	if err := os.WriteFile(abs, []byte(final), 0o600); err != nil {
		r.metrics.IncResolverFailure(resolverFailureWrite)
		glog.Warningf("yaml-merge-resolver: write %q: %v", path, err)
		return errors.Wrap(ctx, ErrConflictResolutionFailed, "write merged file")
	}

	if err := r.runGitAdd(ctx, path); err != nil {
		return err
	}
	return nil
}

func (r *yamlMergeResolver) parseYAML(
	ctx context.Context,
	fm, path, side string,
) (map[string]interface{}, error) {
	out := map[string]interface{}{}
	if err := yaml.Unmarshal([]byte(fm), &out); err != nil {
		r.metrics.IncResolverFailure(resolverFailureYAMLParse)
		glog.Warningf("yaml-merge-resolver: %q %s YAML parse failed: %v", path, side, err)
		return nil, errors.Wrap(ctx, ErrConflictResolutionFailed, side+": yaml parse")
	}
	return out, nil
}

func (r *yamlMergeResolver) runGitAdd(ctx context.Context, path string) error {
	// #nosec G204 -- git binary is hardcoded; paths come from git merge output
	cmd := exec.CommandContext(ctx, "git", "add", "--", path)
	cmd.Dir = r.repoPath
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	if err := cmd.Run(); err != nil {
		r.metrics.IncResolverFailure(resolverFailureGitAdd)
		glog.Warningf(
			"yaml-merge-resolver: git add %q failed: %v: %s",
			path,
			err,
			strings.TrimSpace(buf.String()),
		)
		return errors.Wrap(ctx, ErrConflictResolutionFailed, "git add merged file")
	}
	return nil
}

// gitMergeSideTimes returns the committer timestamps of the merge's two
// parents: HEAD (ours) and the merge head (theirs). It reads git objects only.
func gitMergeSideTimes(repoPath string) func(
	ctx context.Context,
) (ours int64, theirs int64, err error) {
	return func(ctx context.Context) (int64, int64, error) {
		oursSHA, err := gitRevParseSingle(ctx, repoPath, "HEAD")
		if err != nil {
			return 0, 0, err
		}
		theirsSHA, err := gitMergeHeadSHA(ctx, repoPath)
		if err != nil {
			return 0, 0, err
		}
		oursTime, err := gitCommitTimestamp(ctx, repoPath, oursSHA)
		if err != nil {
			return 0, 0, err
		}
		theirsTime, err := gitCommitTimestamp(ctx, repoPath, theirsSHA)
		if err != nil {
			return 0, 0, err
		}
		return oursTime, theirsTime, nil
	}
}

// gitBaseContent returns a function that reads the merge-base version of a
// conflicted path out of the merge's index stage 1. Stage 1 exists only for a
// path the merge actually conflicted against a common ancestor; an add/add
// conflict has no stage 1 and the read fails, which callers must treat as
// "no base to consult" rather than as an empty base.
func gitBaseContent(repoPath string) func(ctx context.Context, path string) (string, error) {
	return func(ctx context.Context, path string) (string, error) {
		return runGitOutput(ctx, repoPath, "show", ":1:"+path)
	}
}

// gitRevParseSingle runs `git rev-parse <revision>` and requires exactly one
// non-empty output line.
func gitRevParseSingle(ctx context.Context, repoPath, revision string) (string, error) {
	out, err := runGitOutput(ctx, repoPath, "rev-parse", revision)
	if err != nil {
		return "", err
	}
	trimmed := strings.TrimSpace(out)
	if trimmed == "" || strings.Contains(trimmed, "\n") {
		return "", errors.Errorf(
			ctx,
			"git rev-parse %s did not return exactly one line",
			revision,
		)
	}
	return trimmed, nil
}

// gitMergeHeadSHA locates the merge-head file with `git rev-parse --git-path`
// and reads it. `git rev-parse` on the merge head itself prints only the first
// commit id of a multi-valued file, so the file is read and counted instead.
func gitMergeHeadSHA(ctx context.Context, repoPath string) (string, error) {
	out, err := runGitOutput(ctx, repoPath, "rev-parse", "--git-path", "MERGE_HEAD")
	if err != nil {
		return "", errors.Wrap(ctx, err, "resolve merge-head file path")
	}
	mergeHeadPath := strings.TrimSpace(out)
	if mergeHeadPath == "" {
		return "", errors.New(ctx, "resolve merge-head file path: empty result")
	}
	if !filepath.IsAbs(mergeHeadPath) {
		mergeHeadPath = filepath.Join(repoPath, mergeHeadPath)
	}

	// #nosec G304 -- path comes from git rev-parse --git-path, not user input
	raw, err := os.ReadFile(mergeHeadPath)
	if err != nil {
		return "", errors.Wrapf(ctx, err, "read merge-head file %q", mergeHeadPath)
	}
	ids := nonEmptyLines(string(raw))
	if len(ids) != 1 {
		return "", errors.Errorf(
			ctx,
			"merge-head file %q holds %d commit ids, want exactly 1",
			mergeHeadPath,
			len(ids),
		)
	}
	return ids[0], nil
}

// nonEmptyLines splits content into trimmed, non-empty lines.
func nonEmptyLines(content string) []string {
	lines := strings.Split(content, "\n")
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		out = append(out, trimmed)
	}
	return out
}

// gitCommitTimestamp returns the committer timestamp of sha as a Unix integer.
func gitCommitTimestamp(ctx context.Context, repoPath, sha string) (int64, error) {
	out, err := runGitOutput(ctx, repoPath, "show", "-s", "--format=%ct", sha)
	if err != nil {
		return 0, errors.Wrapf(ctx, err, "read committer timestamp of %s", sha)
	}
	value, err := strconv.ParseInt(strings.TrimSpace(out), 10, 64)
	if err != nil {
		return 0, errors.Wrapf(ctx, err, "parse committer timestamp of %s", sha)
	}
	return value, nil
}

// runGitOutput runs git in repoPath and returns its combined output. It mirrors
// runGitAdd's subprocess handling.
func runGitOutput(ctx context.Context, repoPath string, args ...string) (string, error) {
	// #nosec G204 -- git binary is hardcoded; args are internal
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = repoPath
	cmd.WaitDelay = gitWaitDelay
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	if err := cmd.Run(); err != nil {
		return "", errors.Wrapf(
			ctx,
			err,
			"git %s failed: %s",
			strings.Join(args, " "),
			strings.TrimSpace(buf.String()),
		)
	}
	return buf.String(), nil
}

// safePath joins the repo root with the conflict-reported path, rejects absolute
// paths and any result that does not stay under the repo root after symlink eval.
// It does NOT call EvalSymlinks on the final path (the file is a real file written
// by git's three-way merge), but it rejects "..", absolute paths, and any path
// that does not resolve under repoPath.
func (r *yamlMergeResolver) safePath(rel string) (string, error) {
	if rel == "" {
		return "", stderrors.New("empty path")
	}
	if filepath.IsAbs(rel) {
		return "", stderrors.New("absolute path rejected")
	}
	joined := filepath.Join(r.repoPath, rel)
	cleanRoot := filepath.Clean(r.repoPath)
	if !strings.HasPrefix(
		joined+string(filepath.Separator),
		cleanRoot+string(filepath.Separator),
	) &&
		joined != cleanRoot {
		return "", stderrors.New("path escapes repo root")
	}
	return joined, nil
}

// splitConflictSides accumulates the ours and theirs versions of every conflict
// region from a file containing standard git three-way conflict markers, in file
// order. It returns ok=false if either side is empty.
//
// Assumption: the conflict region is a self-contained frontmatter block — either it
// already starts with "---" (the opening delimiter was inside the conflict), or the
// base frontmatter's opening "---" was outside (above) the conflict markers and we
// reattach it via the conditional prepend below. Keys that live in the frontmatter
// but OUTSIDE the conflict region are NOT merged; the resolver only reconciles what
// the three-way merge actually disagreed on. This matches the spec's "agent vault
// write" scope (157-increment prod evidence: conflicts are frontmatter-shape
// disagreements where both sides ARE the whole block). For non-frontmatter-shape
// inputs, splitFrontmatter rejects the result and the resolver falls through to the
// no_frontmatter category — no silent content loss.
func splitConflictSides(content string) (oursStr string, theirsStr string, ok bool) {
	const (
		openMarker  = "<<<<<<<"
		sepMarker   = "======="
		closeMarker = ">>>>>>>"
	)

	lines := strings.Split(content, "\n")
	var oursLines, theirsLines []string
	inOurs := false
	inTheirs := false

	for _, line := range lines {
		switch {
		case strings.HasPrefix(line, openMarker):
			inOurs = true
			inTheirs = false
		case strings.HasPrefix(line, sepMarker):
			inOurs = false
			inTheirs = true
		case strings.HasPrefix(line, closeMarker):
			inTheirs = false
		case inOurs:
			oursLines = append(oursLines, line)
		case inTheirs:
			theirsLines = append(theirsLines, line)
		}
	}

	if len(oursLines) == 0 || len(theirsLines) == 0 {
		return "", "", false
	}
	oursStr = strings.Join(oursLines, "\n")
	theirsStr = strings.Join(theirsLines, "\n")
	// Prepend "---\n" if not present.
	// This happens because git places <<<<<<< HEAD and ======= after the base frontmatter.
	if !strings.HasPrefix(oursStr, "---\n") {
		oursStr = "---\n" + oursStr
	}
	if !strings.HasPrefix(theirsStr, "---\n") {
		theirsStr = "---\n" + theirsStr
	}
	return oursStr, theirsStr, true
}

// splitFrontmatter splits an Obsidian-style markdown document into the YAML
// frontmatter body and the markdown body. The input MUST start with a line that
// is exactly "---" and contain a closing line that is exactly "---" before the
// body. Returns ok=false if either delimiter is missing.
func splitFrontmatter(doc string) (frontmatter string, body string, ok bool) {
	const delim = "---"
	lines := strings.Split(doc, "\n")
	if len(lines) < 2 || strings.TrimRight(lines[0], "\r") != delim {
		return "", "", false
	}
	for i := 1; i < len(lines); i++ {
		if strings.TrimRight(lines[i], "\r") == delim {
			frontmatter = strings.Join(lines[1:i], "\n")
			if i+1 <= len(lines)-1 {
				body = strings.Join(lines[i+1:], "\n")
			}
			return frontmatter, body, true
		}
	}
	return "", "", false
}

// deepMergeTheirsWins returns a map containing the union of keys from ours and theirs.
// On overlapping keys whose values are both maps, it recurses. On overlapping keys
// whose values are not both maps, theirs wins.
func deepMergeTheirsWins(ours, theirs map[string]interface{}) map[string]interface{} {
	out := make(map[string]interface{}, len(ours)+len(theirs))
	for k, v := range ours {
		out[k] = v
	}
	for k, tv := range theirs {
		if ov, present := out[k]; present {
			ovMap, ovIsMap := ov.(map[string]interface{})
			tvMap, tvIsMap := tv.(map[string]interface{})
			if ovIsMap && tvIsMap {
				out[k] = deepMergeTheirsWins(ovMap, tvMap)
				continue
			}
		}
		out[k] = tv
	}
	return out
}

// combineBodies applies the spec body-merge rules:
//   - theirs body non-empty, ours empty   → theirs
//   - ours body non-empty, theirs empty   → ours
//   - both non-empty and equal            → ours (same as theirs)
//   - both non-empty and differ           → ours + "\n\n" + theirs
//   - both empty                          → ""
func combineBodies(ours, theirs string) string {
	switch {
	case theirs == "" && ours == "":
		return ""
	case theirs == "":
		return ours
	case ours == "":
		return theirs
	case ours == theirs:
		return ours
	default:
		return ours + "\n\n" + theirs
	}
}

// resolveRegionReplacements builds one replacement line slice per conflict
// region. Each region is resolved from its own sides, so content from one
// region can never appear in another region's replacement.
func (r *yamlMergeResolver) resolveRegionReplacements(
	ctx context.Context, path string, lines []string, regions []conflictRegion,
) ([][]string, error) {
	replacements := make([][]string, 0, len(regions))
	for _, region := range regions {
		replacement, err := r.resolveRegion(ctx, path, lines, region)
		if err != nil {
			return nil, err
		}
		replacements = append(replacements, replacement)
	}
	return replacements, nil
}

// resolveRegion resolves one conflict region into the lines that replace it.
// When both sides carry a frontmatter block the keys are deep-merged (theirs
// wins) and the bodies combined; otherwise the region is treated as body text
// and both raw sides are combined. The file's own opening "---" sits outside
// the region when git placed it above the first marker, so it is reattached for
// parsing and deliberately left out of the replacement.
func (r *yamlMergeResolver) resolveRegion(
	ctx context.Context, path string, lines []string, region conflictRegion,
) ([]string, error) {
	oursRegion := strings.Join(region.oursLines, "\n")
	theirsRegion := strings.Join(region.theirsLines, "\n")

	reattach := region.startLine > 0 &&
		strings.TrimRight(lines[region.startLine-1], "\r") == "---" &&
		!strings.HasPrefix(oursRegion, "---\n") &&
		!strings.HasPrefix(theirsRegion, "---\n")

	oursDoc, theirsDoc, opener := oursRegion, theirsRegion, ""
	if reattach {
		oursDoc = "---\n" + oursRegion
		theirsDoc = "---\n" + theirsRegion
	} else if strings.HasPrefix(oursRegion, "---\n") &&
		strings.HasPrefix(theirsRegion, "---\n") {
		opener = "---\n"
	}

	oursFM, oursBody, oursOK := splitFrontmatter(oursDoc)
	theirsFM, theirsBody, theirsOK := splitFrontmatter(theirsDoc)
	if !oursOK || !theirsOK {
		return strings.Split(combineBodies(oursRegion, theirsRegion), "\n"), nil
	}

	oursMap, err := r.parseYAML(ctx, oursFM, path, "ours")
	if err != nil {
		return nil, err
	}
	theirsMap, err := r.parseYAML(ctx, theirsFM, path, "theirs")
	if err != nil {
		return nil, err
	}

	mergedFM, err := yaml.Marshal(deepMergeTheirsWins(oursMap, theirsMap))
	if err != nil {
		r.metrics.IncResolverFailure(resolverFailureYAMLParse)
		glog.Warningf("yaml-merge-resolver: %q marshal merged YAML failed: %v", path, err)
		return nil, errors.Wrap(ctx, ErrConflictResolutionFailed, "marshal merged yaml")
	}

	merged := opener + string(mergedFM) + "---\n" + combineBodies(oursBody, theirsBody)
	return strings.Split(merged, "\n"), nil
}

// conflictRegion is one conflict region located in the original file's lines.
type conflictRegion struct {
	startLine   int      // index of the "<<<<<<<" line
	oursLines   []string // lines between "<<<<<<<" and "=======", in order
	theirsLines []string // lines between "=======" and ">>>>>>>", in order
	endLine     int      // index of the ">>>>>>>" line
}

// enumerateConflictRegions returns every conflict region in lines, in file
// order. ok is false when the markers are unbalanced, a region is nested, or
// the file holds no region at all.
func enumerateConflictRegions(lines []string) ([]conflictRegion, bool) {
	scanner := &conflictRegionScanner{regions: make([]conflictRegion, 0, len(lines))}
	for i, line := range lines {
		if !scanner.consume(line, i) {
			return nil, false
		}
	}
	if scanner.open || len(scanner.regions) == 0 {
		return nil, false
	}
	return scanner.regions, true
}

// conflictRegionScanner is the state machine enumerateConflictRegions drives,
// split out so each function stays under the cognitive-complexity limit.
type conflictRegionScanner struct {
	regions       []conflictRegion
	current       conflictRegion
	open          bool
	separatorSeen bool
}

// consume advances the scanner by one line. ok is false on unbalanced markers.
func (s *conflictRegionScanner) consume(line string, index int) bool {
	switch {
	case strings.HasPrefix(line, "<<<<<<<"):
		if s.open {
			return false
		}
		s.open = true
		s.separatorSeen = false
		s.current = conflictRegion{startLine: index}
	case strings.HasPrefix(line, "======="):
		if !s.open || s.separatorSeen {
			return false
		}
		s.separatorSeen = true
	case strings.HasPrefix(line, ">>>>>>>"):
		if !s.open || !s.separatorSeen {
			return false
		}
		s.current.endLine = index
		s.regions = append(s.regions, s.current)
		s.open = false
		s.separatorSeen = false
	default:
		s.appendContentLine(line)
	}
	return true
}

func (s *conflictRegionScanner) appendContentLine(line string) {
	if !s.open {
		return
	}
	if s.separatorSeen {
		s.current.theirsLines = append(s.current.theirsLines, line)
		return
	}
	s.current.oursLines = append(s.current.oursLines, line)
}

// frontmatterBounds returns the index of the closing "---" line in the original
// file. The opening delimiter is always line 0 when ok is true.
func frontmatterBounds(lines []string) (closeIndex int, ok bool) {
	const delim = "---"
	if len(lines) == 0 || strings.TrimRight(lines[0], "\r") != delim {
		return 0, false
	}
	for i := 1; i < len(lines); i++ {
		if strings.TrimRight(lines[i], "\r") == delim {
			return i, true
		}
	}
	return 0, false
}

// scalarEntry is one parsed frontmatter line: the raw line plus its parsed YAML
// value node.
type scalarEntry struct {
	line  string
	value *yaml.Node
}

// parseScalarEntry reports whether line is a single-line "key: value" mapping
// entry whose value is a YAML scalar, returning the key.
func parseScalarEntry(line string) (key string, entry scalarEntry, ok bool) {
	trimmed := strings.TrimRight(line, "\r")
	if trimmed == "" {
		return "", scalarEntry{}, false
	}
	if trimmed[0] == ' ' || trimmed[0] == '\t' {
		return "", scalarEntry{}, false
	}
	if trimmed == "-" || strings.HasPrefix(trimmed, "- ") || strings.HasPrefix(trimmed, "#") {
		return "", scalarEntry{}, false
	}

	var document yaml.Node
	if err := yaml.Unmarshal([]byte(trimmed), &document); err != nil {
		return "", scalarEntry{}, false
	}
	if len(document.Content) != 1 {
		return "", scalarEntry{}, false
	}
	mapping := document.Content[0]
	if mapping.Kind != yaml.MappingNode || len(mapping.Content) != 2 {
		return "", scalarEntry{}, false
	}

	keyNode := mapping.Content[0]
	valueNode := mapping.Content[1]
	if keyNode.Kind != yaml.ScalarNode || keyNode.Tag != "!!str" ||
		keyNode.Value == "" || keyNode.Anchor != "" {
		return "", scalarEntry{}, false
	}
	if valueNode.Kind != yaml.ScalarNode &&
		(!strings.HasPrefix(keyNode.Value, "lock_") || !isPlainScalarSequence(valueNode)) {
		return "", scalarEntry{}, false
	}
	if valueNode.Anchor != "" ||
		valueNode.Style == yaml.LiteralStyle || valueNode.Style == yaml.FoldedStyle {
		return "", scalarEntry{}, false
	}

	return keyNode.Value, scalarEntry{line: trimmed, value: valueNode}, true
}

// isPlainScalarSequence reports whether node is a YAML sequence whose every item
// is a plain scalar. The lock path writes lock_keys as a flow sequence
// (`lock_keys: ["task/…", "pr/…"]`); accepting that shape lets a frontmatter
// conflict region that carries lock fields resolve through the scalar rules
// instead of declining into quarantine, after which applyRemoteLockFields
// rewrites the lock fields to the remote side's copy verbatim.
func isPlainScalarSequence(node *yaml.Node) bool {
	if node.Kind != yaml.SequenceNode || node.Anchor != "" {
		return false
	}
	for _, item := range node.Content {
		if item.Kind != yaml.ScalarNode || item.Anchor != "" ||
			item.Style == yaml.LiteralStyle || item.Style == yaml.FoldedStyle {
			return false
		}
	}
	return true
}

// scalarKeyEntry pairs a key with its parsed entry on the ours side.
type scalarKeyEntry struct {
	key   string
	entry scalarEntry
}

// scalarRegion is an eligible conflict region with both sides parsed.
type scalarRegion struct {
	conflictRegion
	ours   []scalarKeyEntry // ours-side order
	theirs []scalarKeyEntry // theirs-side order
}

// planConflictPartitions splits every conflict region in lines into the ones
// that lie entirely inside the frontmatter and the ones that lie entirely in
// the body, keeping file order within each slice. A region that straddles the
// closing delimiter makes the whole call return ok=false: its ours-side mixes a
// frontmatter key with body text and no rule can split it. It inspects shape
// only: no I/O, no timestamps.
func planConflictPartitions(lines []string) (frontmatter, body []conflictRegion, ok bool) {
	closeIndex, ok := frontmatterBounds(lines)
	if !ok {
		return nil, nil, false
	}
	conflicts, ok := enumerateConflictRegions(lines)
	if !ok {
		return nil, nil, false
	}

	frontmatter = make([]conflictRegion, 0, len(conflicts))
	body = make([]conflictRegion, 0, len(conflicts))
	for _, region := range conflicts {
		switch {
		case region.endLine < closeIndex:
			frontmatter = append(frontmatter, region)
		case region.startLine > closeIndex:
			body = append(body, region)
		default:
			return nil, nil, false
		}
	}
	return frontmatter, body, true
}

// parseScalarSide parses both sides of one region and enforces the shape
// guards: at least one key per side and no duplicate key within a side. The
// key sets may be disjoint here — whether a one-sided key is an addition or a
// deletion is decided against the merge base in resolveScalarRegion, which is
// the only place that may consult the base.
//
// With lockOwned set, lock_* keys are left out of both sides: the remote side
// owns them (applyRemoteLockFields rewrites the merged lock fields to the
// remote's copy verbatim, or removes them when the remote carries none). A
// region that carried a lock key may then have an empty side — a remote lock
// release removes the whole block, leaving only the other side's keys — while
// a region without a lock key keeps the one-key-per-side shape guard.
func parseScalarSide(
	oursLines, theirsLines []string, lockOwned bool,
) ([]scalarKeyEntry, []scalarKeyEntry, bool) {
	ours, ok := parseScalarOurs(oursLines)
	if !ok {
		return nil, nil, false
	}
	theirs, ok := parseScalarTheirs(theirsLines)
	if !ok {
		return nil, nil, false
	}
	hadLock := false
	if lockOwned {
		ours, hadLock = withoutLockEntries(ours, hadLock)
		theirs, hadLock = withoutLockEntries(theirs, hadLock)
	}
	if !hadLock && (len(ours) == 0 || len(theirs) == 0) {
		return nil, nil, false
	}
	return ours, theirs, true
}

// withoutLockEntries returns entries without the five lock fields and reports
// whether any of them was present.
func withoutLockEntries(entries []scalarKeyEntry, hadLock bool) ([]scalarKeyEntry, bool) {
	kept := make([]scalarKeyEntry, 0, len(entries))
	for _, entry := range entries {
		if isKnownLockFieldKey(entry.key) {
			hadLock = true
			continue
		}
		kept = append(kept, entry)
	}
	return kept, hadLock
}

// conflictCarriesLockKey reports whether the raw conflicted content or any
// conflict region carries one of the five lock fields. The scalar resolver
// strips lock entries from a region before the merged page is built, so the
// merged page alone no longer shows the lock; this fact keeps
// applyRemoteLockFields failing closed when the remote lock state is unknown.
func conflictCarriesLockKey(raw string, regions []conflictRegion) bool {
	if pageCarriesLockKey(raw) {
		return true
	}
	for _, region := range regions {
		for _, line := range region.oursLines {
			if lockLineKey(line) {
				return true
			}
		}
		for _, line := range region.theirsLines {
			if lockLineKey(line) {
				return true
			}
		}
	}
	return false
}

// lockLineKey reports whether line is a top-level lock field line.
func lockLineKey(line string) bool {
	key, ok := topLevelKey(line)
	return ok && isKnownLockFieldKey(key)
}

func parseScalarOurs(lines []string) ([]scalarKeyEntry, bool) {
	ours := make([]scalarKeyEntry, 0, len(lines))
	seen := make(map[string]struct{}, len(lines))
	for _, line := range lines {
		key, entry, ok := parseScalarEntry(line)
		if !ok {
			return nil, false
		}
		if _, duplicate := seen[key]; duplicate {
			return nil, false
		}
		seen[key] = struct{}{}
		ours = append(ours, scalarKeyEntry{key: key, entry: entry})
	}
	return ours, true
}

func parseScalarTheirs(lines []string) ([]scalarKeyEntry, bool) {
	theirs := make([]scalarKeyEntry, 0, len(lines))
	seen := make(map[string]struct{}, len(lines))
	for _, line := range lines {
		key, entry, ok := parseScalarEntry(line)
		if !ok {
			return nil, false
		}
		if _, duplicate := seen[key]; duplicate {
			return nil, false
		}
		seen[key] = struct{}{}
		theirs = append(theirs, scalarKeyEntry{key: key, entry: entry})
	}
	return theirs, true
}

// isCounterKey reports whether key takes the max-of-both-sides rule.
func isCounterKey(key string) bool {
	return key == "trigger_count" || key == "retry_count" || strings.HasPrefix(key, "metrics_")
}

// integerValue returns the integer a parsed scalar node carries, and whether it
// carries one at all.
func integerValue(node *yaml.Node) (int64, bool) {
	if node == nil || node.Tag != "!!int" {
		return 0, false
	}
	value, err := strconv.ParseInt(node.Value, 10, 64)
	if err != nil {
		return 0, false
	}
	return value, true
}

// resolveScalarEntry returns the replacement line for one key in one region.
// newerTheirs is consulted only when the counter rule does not apply; it reports
// whether the theirs side is strictly newer and whether that could be decided.
// ok is false when the rule cannot decide this key, which makes the whole file
// ineligible.
func resolveScalarEntry(
	key string,
	ours, theirs scalarEntry,
	newerTheirs func() (theirsNewer bool, ok bool),
) (line string, ok bool) {
	if isCounterKey(key) {
		oursValue, oursOK := integerValue(ours.value)
		theirsValue, theirsOK := integerValue(theirs.value)
		if oursOK && theirsOK {
			maxValue := oursValue
			if theirsValue > oursValue {
				maxValue = theirsValue
			}
			return key + ": " + strconv.FormatInt(maxValue, 10), true
		}
	}

	theirsNewer, timesOK := newerTheirs()
	if !timesOK {
		return "", false
	}
	if theirsNewer {
		return theirs.line, true
	}
	return ours.line, true
}

// baseKeySet returns the top-level frontmatter keys of the merge-base version of
// path. ok is false when the base cannot be read at all (no index stage 1, for
// example an add/add conflict), when the base carries no frontmatter delimiter
// pair, or when its frontmatter is not parseable YAML. Callers that need the base
// to decide something MUST decline when ok is false:
// an unreadable base is indistinguishable from an unknown one, and guessing
// there would resurrect a deleted key.
//
// The keys are taken from a full YAML unmarshal rather than from single-line
// scalar entries, so a base key whose value is a nested mapping, a list or a
// block scalar still counts as present.
func (r *yamlMergeResolver) baseKeySet(
	ctx context.Context, path string,
) (map[string]struct{}, bool) {
	content, err := r.baseContent(ctx, path)
	if err != nil {
		glog.Warningf("yaml-merge-resolver: %q merge-base stage unreadable: %v", path, err)
		return nil, false
	}
	frontmatter, _, ok := splitFrontmatter(content)
	if !ok {
		return nil, false
	}
	parsed := map[string]interface{}{}
	if err := yaml.Unmarshal([]byte(frontmatter), &parsed); err != nil {
		glog.Warningf(
			"yaml-merge-resolver: %q merge-base frontmatter parse failed: %v",
			path,
			err,
		)
		return nil, false
	}
	keys := make(map[string]struct{}, len(parsed))
	for key := range parsed {
		keys[key] = struct{}{}
	}
	return keys, true
}

// oneSidedKeyIsAdd reports whether key, present on only one side of a region,
// is an addition relative to the merge base. It is false when the base cannot
// be read at all, and false when the base already carries the key — that shape
// is a delete on one side that raced an edit on the other, and the deleted key
// must never be resurrected.
func oneSidedKeyIsAdd(
	loadBase func() (map[string]struct{}, bool),
	key string,
) bool {
	keys, ok := loadBase()
	if !ok {
		return false
	}
	_, inBase := keys[key]
	return !inBase
}

// emittedKeys records the frontmatter keys already present in one file: the keys
// that live outside every conflict region, seeded before any region resolves,
// plus the keys the resolved regions emit. A key emitted twice — by two regions,
// or by a region when an untouched line already carries it — would leave a
// duplicate mapping key that the next yaml.Unmarshal of the frontmatter rejects,
// so the second occurrence declines the whole file instead of writing invalid
// YAML.
type emittedKeys map[string]struct{}

// record returns false when key was already emitted.
func (e emittedKeys) record(key string) bool {
	if _, duplicate := e[key]; duplicate {
		return false
	}
	e[key] = struct{}{}
	return true
}

// seedEmittedOutsideRegions records the frontmatter keys that sit outside every
// conflict region. spliceConflictRegions copies those lines verbatim, so a region
// that emits one of them would leave a duplicate mapping key; seeding the set
// makes the existing duplicate guard see them.
func seedEmittedOutsideRegions(lines []string, regions []scalarRegion) emittedKeys {
	closeIndex, ok := frontmatterBounds(lines)
	if !ok {
		return emittedKeys{}
	}
	insideRegion := make([]bool, len(lines))
	for _, region := range regions {
		for i := region.startLine; i <= region.endLine; i++ {
			insideRegion[i] = true
		}
	}
	emitted := make(emittedKeys, closeIndex)
	for i := 1; i < closeIndex; i++ {
		if insideRegion[i] {
			continue
		}
		if key, ok := topLevelKey(lines[i]); ok {
			emitted[key] = struct{}{}
		}
	}
	return emitted
}

// topLevelKey returns the key of a top-level `key: value` frontmatter line, for
// any value shape — plain scalar, flow collection, block scalar or anchored
// value. It is deliberately looser than parseScalarEntry: a key that a region
// emits as a plain scalar still collides with an untouched `tags: [a]` or
// `desc: |` line, and a collision there produces a duplicate mapping key just
// as surely.
func topLevelKey(line string) (string, bool) {
	trimmed := strings.TrimRight(line, "\r")
	if trimmed == "" || trimmed[0] == ' ' || trimmed[0] == '\t' {
		return "", false
	}
	if trimmed == "-" || strings.HasPrefix(trimmed, "- ") || strings.HasPrefix(trimmed, "#") {
		return "", false
	}
	key, _, found := strings.Cut(trimmed, ":")
	if !found {
		return "", false
	}
	key = strings.TrimSpace(key)
	key = strings.Trim(key, `"'`)
	if key == "" {
		return "", false
	}
	return key, true
}

// resolveScalarRegion returns the replacement lines for one region. Keys the
// two sides share go through resolveScalarEntry unchanged; a key only one side
// carries is kept verbatim when the merge base lacks it. Ordering is the
// ours-side keys in their original order, then the theirs-only keys in theirs.
// Every emitted key is recorded in the caller's set, which spans all regions of
// the file; a key that would be emitted twice declines the whole file.
// ok is false when the region needs a human.
func resolveScalarRegion(
	region scalarRegion,
	newerTheirs func() (theirsNewer bool, ok bool),
	loadBase func() (map[string]struct{}, bool),
	emitted emittedKeys,
) ([]string, bool) {
	theirsByKey := make(map[string]scalarEntry, len(region.theirs))
	for _, theirsEntry := range region.theirs {
		theirsByKey[theirsEntry.key] = theirsEntry.entry
	}

	oursKeys := make(map[string]struct{}, len(region.ours))
	resolved := make([]string, 0, len(region.ours)+len(region.theirs))
	for _, oursEntry := range region.ours {
		oursKeys[oursEntry.key] = struct{}{}
		if theirsEntry, shared := theirsByKey[oursEntry.key]; shared {
			line, ok := resolveScalarEntry(
				oursEntry.key,
				oursEntry.entry,
				theirsEntry,
				newerTheirs,
			)
			if !ok || !emitted.record(oursEntry.key) {
				return nil, false
			}
			resolved = append(resolved, line)
			continue
		}
		if !oneSidedKeyIsAdd(loadBase, oursEntry.key) || !emitted.record(oursEntry.key) {
			return nil, false
		}
		resolved = append(resolved, oursEntry.entry.line)
	}

	for _, theirsEntry := range region.theirs {
		if _, inOurs := oursKeys[theirsEntry.key]; inOurs {
			continue
		}
		if !oneSidedKeyIsAdd(loadBase, theirsEntry.key) ||
			!emitted.record(theirsEntry.key) {
			return nil, false
		}
		resolved = append(resolved, theirsEntry.entry.line)
	}
	return resolved, true
}

// spliceConflictRegions returns the original file with each conflict region
// replaced by its resolved lines. Every line outside a region is copied
// verbatim, so the frontmatter and both delimiters stay byte-identical.
func spliceConflictRegions(
	lines []string,
	regions []conflictRegion,
	replacements [][]string,
) string {
	out := make([]string, 0, len(lines))
	cursor := 0
	for i, region := range regions {
		out = append(out, lines[cursor:region.startLine]...)
		out = append(out, replacements[i]...)
		cursor = region.endLine + 1
	}
	out = append(out, lines[cursor:]...)
	return strings.Join(out, "\n")
}

// resolvedBodyLines splits a combined body into lines. An empty body yields no
// lines, so the region disappears rather than leaving a blank line.
func resolvedBodyLines(combined string) []string {
	if combined == "" {
		return nil
	}
	return strings.Split(combined, "\n")
}

// resolveScalarRegions resolves every frontmatter conflict region in order and
// returns one replacement line slice per input region. ok is false on any
// decline, and nothing is written: an unparseable side, a side with no key, a
// duplicate key within a side, an undecidable merge-parent timestamp, an
// unreadable merge base for a one-sided key, or a key emitted twice.
//
// The newerTheirs and loadBase closures are lazily initialised, so a file whose
// regions all resolve without needing the merge base never reads it.
func (r *yamlMergeResolver) resolveScalarRegions(
	ctx context.Context, path string, lines []string, regions []conflictRegion,
) ([][]string, bool) {
	parsed := make([]scalarRegion, 0, len(regions))
	for _, region := range regions {
		ours, theirs, ok := parseScalarSide(
			region.oursLines,
			region.theirsLines,
			r.remoteLockFields,
		)
		if !ok {
			return nil, false
		}
		parsed = append(parsed, scalarRegion{
			conflictRegion: region,
			ours:           ours,
			theirs:         theirs,
		})
	}

	var (
		timesLoaded bool
		timesOK     bool
		theirsNewer bool
	)
	newerTheirs := func() (bool, bool) {
		if !timesLoaded {
			timesLoaded = true
			oursT, theirsT, err := r.sideTimes(ctx)
			if err != nil {
				glog.Warningf(
					"yaml-merge-resolver: %q merge-parent timestamps unavailable: %v",
					path,
					err,
				)
				timesOK = false
			} else {
				timesOK = true
				theirsNewer = theirsT > oursT
			}
		}
		return theirsNewer, timesOK
	}

	var (
		baseLoaded bool
		baseOK     bool
		baseKeys   map[string]struct{}
	)
	loadBase := func() (map[string]struct{}, bool) {
		if !baseLoaded {
			baseLoaded = true
			baseKeys, baseOK = r.baseKeySet(ctx, path)
		}
		return baseKeys, baseOK
	}

	emitted := seedEmittedOutsideRegions(lines, parsed)
	replacements := make([][]string, 0, len(parsed))
	for _, region := range parsed {
		resolved, ok := resolveScalarRegion(region, newerTheirs, loadBase, emitted)
		if !ok {
			return nil, false
		}
		replacements = append(replacements, resolved)
	}
	return replacements, true
}

// bodyReplacements returns one replacement line slice per body region.
func bodyReplacements(regions []conflictRegion) [][]string {
	replacements := make([][]string, 0, len(regions))
	for _, region := range regions {
		combined := combineBodies(
			strings.Join(region.oursLines, "\n"),
			strings.Join(region.theirsLines, "\n"),
		)
		replacements = append(replacements, resolvedBodyLines(combined))
	}
	return replacements
}

// applyPartitionedRules resolves every conflict region of the raw conflicted
// file on its own position: frontmatter regions follow the scalar rules, body
// regions keep both sides. applied reports whether the rules took responsibility
// for the file; when they did, the file has been written and staged exactly once
// and err is the outcome. A frontmatter decline aborts the whole file, so a
// partial file is never produced.
func (r *yamlMergeResolver) applyPartitionedRules(
	ctx context.Context, path, abs, raw string,
) (applied bool, err error) {
	if !strings.EqualFold(filepath.Ext(path), ".md") {
		return false, nil
	}

	lines := strings.Split(raw, "\n")
	frontmatterRegions, bodyRegions, ok := planConflictPartitions(lines)
	if !ok {
		return false, nil
	}

	var scalarReplacements [][]string
	if len(frontmatterRegions) > 0 {
		scalarReplacements, ok = r.resolveScalarRegions(ctx, path, lines, frontmatterRegions)
		if !ok {
			return false, nil
		}
	}

	conflictRegions := make([]conflictRegion, 0, len(frontmatterRegions)+len(bodyRegions))
	conflictRegions = append(conflictRegions, frontmatterRegions...)
	conflictRegions = append(conflictRegions, bodyRegions...)

	replacements := make([][]string, 0, len(conflictRegions))
	replacements = append(replacements, scalarReplacements...)
	replacements = append(replacements, bodyReplacements(bodyRegions)...)

	final, err := r.finalContent(
		ctx,
		path,
		spliceConflictRegions(lines, conflictRegions, replacements),
		conflictCarriesLockKey(raw, conflictRegions),
	)
	if err != nil {
		return true, err
	}

	select {
	case <-ctx.Done():
		return true, errors.Wrap(ctx, ctx.Err(), "partitioned resolve cancelled")
	default:
	}

	// #nosec G703 -- path validated by safePath
	if writeErr := os.WriteFile(abs, []byte(final), 0o600); writeErr != nil {
		r.metrics.IncResolverFailure(resolverFailureWrite)
		glog.Warningf("yaml-merge-resolver: write partitioned-resolved %q: %v", path, writeErr)
		return true, errors.Wrap(
			ctx,
			ErrConflictResolutionFailed,
			"write partitioned-resolved file",
		)
	}

	if err := r.runGitAdd(ctx, path); err != nil {
		return true, err
	}
	if len(frontmatterRegions) > 0 {
		r.metrics.IncAutoresolved()
	}
	if len(bodyRegions) > 0 {
		r.metrics.IncBodyMerged()
	}
	return true, nil
}
