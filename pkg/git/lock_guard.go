// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package git

import (
	"bytes"
	"context"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/bborbe/errors"
	"gopkg.in/yaml.v3"
)

// guardFields is the reader's view of a page's lock fields: exactly what
// parseLockFields (or parseLockFieldsLenient when the YAML does not parse)
// reads for the five lock fields. The guard compares this view, never its own
// reading of the YAML, so the guard and the lock reader cannot disagree.
type guardFields struct {
	cluster    string
	job        string
	id         string
	validUntil string
	keys       []string
}

func guardFieldsFrom(fields LockFields) guardFields {
	keys := append([]string(nil), fields.LockKeys...)
	sort.Strings(keys)
	return guardFields{
		cluster:    fields.LockCluster,
		job:        fields.LockJob,
		id:         fields.LockID,
		validUntil: fields.LockValidUntil,
		keys:       keys,
	}
}

func (f guardFields) equal(other guardFields) bool {
	return f.cluster == other.cluster &&
		f.job == other.job &&
		f.id == other.id &&
		f.validUntil == other.validUntil &&
		slices.Equal(f.keys, other.keys)
}

// effectiveGuardFields returns the lock fields the lock reader sees in content:
// parseLockFields when the YAML parses, parseLockFieldsLenient when it does
// not. ok is false when the content has no frontmatter block.
func effectiveGuardFields(content []byte) (guardFields, bool) {
	fields, hasFM, err := parseLockFields(content)
	if err == nil {
		if !hasFM {
			return guardFields{}, false
		}
		return guardFieldsFrom(fields), true
	}
	lenient, hasFM, _ := parseLockFieldsLenient(content)
	if !hasFM {
		return guardFields{}, false
	}
	return guardFieldsFrom(lenient), true
}

// lockGuardOutcome is the ordinary-write lock-field guard's decision: the
// content to write (the incoming bytes, or the incoming bytes rewritten to
// carry the remote head's lock fields) and, when the rewrite carried the remote
// head's lock fields, the remote head and whether the branch may fast-forward
// to it before the write.
type lockGuardOutcome struct {
	content     []byte
	remoteHead  string
	fastForward bool
}

// guardLockFields runs the ordinary-write lock-field guard when the lock path
// is enabled. It returns the content to write — incoming unchanged, or incoming
// rewritten to carry the remote head's lock fields when it matched the stale
// working copy — and a wrapped ErrLockFieldsReadonly when the write would
// change a lock_* field relative to both the working copy and the remote head.
func (g *git) guardLockFields(
	ctx context.Context,
	path string,
	incoming []byte,
	fileExists bool,
) (lockGuardOutcome, error) {
	if !g.lockEnabled {
		return lockGuardOutcome{content: incoming}, nil
	}
	outcome, err := g.reconcileLockFields(ctx, path, incoming, fileExists)
	if err != nil {
		return lockGuardOutcome{}, errors.Wrap(ctx, err, "lock fields readonly")
	}
	return outcome, nil
}

// reconcileLockFields accepts an ordinary write whose lock fields equal the
// last fetched remote head's copy, and an ordinary write whose lock fields
// equal the working copy's copy — the stale-copy write of the lag window after
// a lock take or release, where the lock commit was created with commit-tree
// and never touched the working tree. A stale-copy write is rewritten to carry
// the remote head's lock fields verbatim, so it can never set, change or remove
// the live remote lock; every other lock-field change is refused. A copy whose
// state cannot be read never matches.
func (g *git) reconcileLockFields(
	ctx context.Context,
	path string,
	incoming []byte,
	fileExists bool,
) (lockGuardOutcome, error) {
	if remoteContent, head, ok := g.remoteTaskFileContent(ctx, path); ok {
		if lockGuardAccepts(incoming, remoteContent) {
			return lockGuardOutcome{content: incoming}, nil
		}
		if outcome, ok := g.staleCopyOutcome(
			ctx,
			path,
			incoming,
			fileExists,
			remoteContent,
			head,
		); ok {
			return outcome, nil
		}
		return lockGuardOutcome{}, errors.Wrapf(
			ctx,
			ErrLockFieldsReadonly,
			"lock fields changed on %s",
			path,
		)
	}
	if diskContent, ok := g.diskTaskFileContent(ctx, path, fileExists); ok &&
		lockGuardAccepts(incoming, diskContent) {
		return lockGuardOutcome{content: incoming}, nil
	}
	return lockGuardOutcome{}, errors.Wrapf(
		ctx,
		ErrLockFieldsReadonly,
		"lock fields changed on %s",
		path,
	)
}

// staleCopyOutcome handles the write whose lock fields match the working copy
// while the remote head carries different lock fields: it rewrites the incoming
// content to carry the remote head's lock fields verbatim and reports the
// remote head to fast-forward to when the remote differs from the working copy
// only in lock fields. ok is false when the write does not match the working
// copy or the rewrite cannot be verified.
func (g *git) staleCopyOutcome(
	ctx context.Context,
	path string,
	incoming []byte,
	fileExists bool,
	remoteContent []byte,
	head string,
) (lockGuardOutcome, bool) {
	if !fileExists {
		return lockGuardOutcome{}, false
	}
	diskContent, ok := g.diskTaskFileContent(ctx, path, fileExists)
	if !ok || !g.staleWriteBaseMatches(path, incoming, diskContent) {
		return lockGuardOutcome{}, false
	}
	rewritten, ok := carryRemoteLockFields(ctx, incoming, remoteContent)
	if !ok || !lockGuardAccepts(rewritten, remoteContent) {
		return lockGuardOutcome{}, false
	}
	return lockGuardOutcome{
		content:     rewritten,
		remoteHead:  head,
		fastForward: lockFieldsOnlyDifference(remoteContent, diskContent),
	}, true
}

// staleWriteBaseMatches reports whether incoming was built from a working copy
// the guard accepts as a stale base: the working copy itself, or — when a pull
// merge or fast-forward advanced the working copy between the caller's read
// and this guard — the pre-merge copy, and only when the advance changed
// nothing but the lock fields on this path (pre-merge copy vs current working
// copy, the same lock-only test the fast-forward uses). A path whose advance
// changed any other field or the body has no accepted stale base, so a stale
// write can never silently overwrite newer content.
func (g *git) staleWriteBaseMatches(path string, incoming, diskContent []byte) bool {
	if lockGuardAccepts(incoming, diskContent) {
		return true
	}
	if g.staleLockCopies == nil {
		return false
	}
	now := time.Time(g.currentDateTimeGetter.Now())
	preMerge, ok := g.staleLockCopies.lookup(path, now)
	if !ok {
		return false
	}
	return lockFieldsOnlyDifference(preMerge, diskContent) &&
		lockGuardAccepts(incoming, preMerge)
}

// carryRemoteLockFields rewrites incoming to carry the remote head's lock
// fields verbatim: the five lock fields take the remote head's values, and are
// removed when the remote head carries none. The incoming's other fields and
// body stay as written. ok is false when the remote lock state cannot be read
// or the rewrite would change anything besides the lock fields.
func carryRemoteLockFields(ctx context.Context, incoming, remote []byte) ([]byte, bool) {
	fields, hasFM, err := parseLockFields(remote)
	if err != nil || !hasFM {
		return nil, false
	}
	var (
		rewritten []byte
		rerr      error
	)
	if lockFieldsPresentFive(fields) {
		rewritten, rerr = withLockFields(incoming, fields)
	} else {
		rewritten, rerr = withoutLockFields(incoming)
	}
	if rerr != nil {
		return nil, false
	}
	if err := verifyLockRewrite(ctx, incoming, rewritten, &fields); err != nil {
		return nil, false
	}
	return rewritten, true
}

// lockFieldsOnlyDifference reports whether remote and disk differ only in their
// lock_* lines, so fast-forwarding the working copy to the remote head cannot
// drop a remote change other than the lock.
func lockFieldsOnlyDifference(remote, disk []byte) bool {
	remoteRest, err := withoutLockFields(remote)
	if err != nil {
		return false
	}
	diskRest, err := withoutLockFields(disk)
	if err != nil {
		return false
	}
	return bytes.Equal(remoteRest, diskRest)
}

// lockFieldsChangedOnly reports whether pre and post differ only in their
// lock_* fields: the content outside the lock fields is byte-identical and the
// lock fields the guard reads changed. A change to any other field or the body
// returns false, so such a path is never remembered as a pre-merge copy.
func lockFieldsChangedOnly(pre, post []byte) bool {
	return lockFieldsOnlyDifference(pre, post) && !lockGuardAccepts(pre, post)
}

// diskTaskFileContent returns the working-tree copy of path and whether it is
// known. A missing file is a known empty copy (nil); an unreadable file is
// unknown (logged WARN).
func (g *git) diskTaskFileContent(
	ctx context.Context,
	path string,
	fileExists bool,
) ([]byte, bool) {
	if !fileExists {
		return nil, true
	}
	data, err := os.ReadFile(filepath.Join(g.repoPath, path))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, true
		}
		slog.WarnContext(
			ctx,
			"git-rest: read disk task file for lock guard failed",
			"path",
			path,
			"error",
			err.Error(),
		)
		return nil, false
	}
	return data, true
}

// remoteTaskFileContent returns the task file's content at the last known
// remote head, that head, and whether the copy is known. A file absent at that
// head is unknown: the known head may predate the page. An unknown head or a
// read failure is unknown too (logged WARN for a non-ErrNotFound error).
func (g *git) remoteTaskFileContent(
	ctx context.Context,
	path string,
) ([]byte, string, bool) {
	head, err := g.lastKnownRemoteHead(ctx)
	if err != nil {
		return nil, "", false
	}
	content, err := g.showFileAt(ctx, head, path)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil, "", false
		}
		slog.WarnContext(
			ctx,
			"git-rest: read remote task file for lock guard failed",
			"path",
			path,
			"head",
			head,
			"error",
			err.Error(),
		)
		return nil, "", false
	}
	return content, head, true
}

// lockGuardAccepts reports whether incoming is an acceptable ordinary write
// against the known copy before:
//   - Fast path: neither page has a lock_* key or a "<<" merge key → accept.
//   - Both pages parse as YAML and incoming is in simple form (unique top-level
//     lock_* keys, scalar values, flat scalar lock_keys, no anchors, aliases or
//     merge keys on lock fields): accept when the lock reader sees the same
//     fields and the unknown lock_* scalar values are unchanged.
//   - Otherwise (a broken page, or a repair of one): accept only when the raw
//     lock block is byte-for-byte identical and the reader sees the same fields.
func lockGuardAccepts(incoming, before []byte) bool {
	if !hasLockOrMergeKey(incoming) && !hasLockOrMergeKey(before) {
		return true
	}
	inFields, inHasFM := effectiveGuardFields(incoming)
	beforeFields, beforeHasFM := effectiveGuardFields(before)
	if inHasFM != beforeHasFM || !inFields.equal(beforeFields) {
		return false
	}
	inSimple, inUnknown := lockGuardSimpleForm(incoming)
	beforeSimple, beforeUnknown := lockGuardSimpleForm(before)
	if inSimple && beforeSimple {
		return maps.Equal(inUnknown, beforeUnknown)
	}
	if !rawLockKeysCompatible(incoming, before) {
		return false
	}
	return rawLockBlock(incoming) == rawLockBlock(before)
}

// rawLockKeysCompatible reports whether the decoded top-level lock_* keys
// (names and count) are equal whenever the YAML parses on both sides. When
// only one side parses (for example a repair of a broken page), the parsing
// side's decoded keys must equal its own raw top-level lock_* keys and both
// sides' raw top-level lock_* keys must be equal.
func rawLockKeysCompatible(incoming, before []byte) bool {
	inKeys, inParsed := decodedLockKeys(incoming)
	beforeKeys, beforeParsed := decodedLockKeys(before)
	switch {
	case inParsed && beforeParsed:
		return maps.Equal(inKeys, beforeKeys)
	case inParsed:
		return maps.Equal(inKeys, rawTopLevelLockKeys(incoming)) &&
			maps.Equal(rawTopLevelLockKeys(incoming), rawTopLevelLockKeys(before))
	case beforeParsed:
		return maps.Equal(beforeKeys, rawTopLevelLockKeys(before)) &&
			maps.Equal(rawTopLevelLockKeys(incoming), rawTopLevelLockKeys(before))
	default:
		return true
	}
}

// decodedLockKeys returns the top-level lock_* key names the YAML parser sees
// in content (with multiplicity) and whether the frontmatter parses as a
// mapping.
func decodedLockKeys(content []byte) (map[string]int, bool) {
	mapping, ok := lockGuardMapping(content)
	if !ok {
		return nil, false
	}
	if mapping == nil {
		return map[string]int{}, true
	}
	return decodedLockKeyCounts(mapping), true
}

// decodedLockKeyCounts counts the top-level lock_* keys of mapping.
func decodedLockKeyCounts(mapping *yaml.Node) map[string]int {
	counts := map[string]int{}
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		key := mapping.Content[i].Value
		if strings.HasPrefix(key, "lock_") {
			counts[key]++
		}
	}
	return counts
}

// rawTopLevelLockKeys counts the top-level frontmatter lines whose raw key
// starts with lock_, as the line-based writer sees them (plain or simply
// quoted spelling).
func rawTopLevelLockKeys(content []byte) map[string]int {
	counts := map[string]int{}
	lines := strings.Split(string(content), "\n")
	closing, ok := frontmatterLineBounds(lines)
	if !ok {
		return counts
	}
	for i := 1; i < closing; i++ {
		line := strings.TrimSuffix(lines[i], "\r")
		if len(line) == 0 || line[0] == ' ' || line[0] == '\t' {
			continue
		}
		key, ok := rawFrontmatterKey(line)
		if ok && strings.HasPrefix(key, "lock_") {
			counts[key]++
		}
	}
	return counts
}

// hasLockOrMergeKey reports whether the page carries any lock_* key or a "<<"
// merge key, by raw line scan (quoted and indented keys included) and, when
// the YAML parses, by top-level mapping key.
func hasLockOrMergeKey(content []byte) bool {
	frontmatter, _, ok := splitFrontmatter(string(content))
	if !ok {
		return false
	}
	for _, line := range strings.Split(frontmatter, "\n") {
		key, ok := rawFrontmatterKey(line)
		if ok && (strings.HasPrefix(key, "lock_") || key == "<<") {
			return true
		}
	}
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(frontmatter), &doc); err != nil {
		return false
	}
	if doc.Kind == 0 || len(doc.Content) == 0 || doc.Content[0].Kind != yaml.MappingNode {
		return false
	}
	mapping := doc.Content[0]
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		key := mapping.Content[i].Value
		if strings.HasPrefix(key, "lock_") || key == "<<" {
			return true
		}
	}
	return false
}

// lockGuardSimpleForm reports whether content's frontmatter is in simple form
// and returns the unknown lock_* scalar values. Simple form: YAML parses; no
// "<<" merge key; every lock_* key is a unique scalar key; its value is a
// scalar, or for lock_keys a flat sequence of scalars; no anchor or alias on
// any lock_* key or value; and every lock_* key the YAML parser decodes is
// also a top-level raw key line with the same name (same names, same count,
// plain or simply quoted), so the line-based writer can find it.
func lockGuardSimpleForm(content []byte) (bool, map[string]string) {
	mapping, ok := lockGuardMapping(content)
	if !ok {
		return false, nil
	}
	if mapping == nil {
		return true, map[string]string{}
	}
	simple, unknown := lockKeysSimpleForm(mapping)
	if !simple {
		return false, nil
	}
	if !maps.Equal(decodedLockKeyCounts(mapping), rawTopLevelLockKeys(content)) {
		return false, nil
	}
	return true, unknown
}

// lockGuardMapping parses the frontmatter into its top-level mapping. ok is
// false when the page is not in simple form (unparseable or not a mapping);
// a nil mapping with ok true means the frontmatter has no keys.
func lockGuardMapping(content []byte) (*yaml.Node, bool) {
	frontmatter, _, ok := splitFrontmatter(string(content))
	if !ok {
		return nil, false
	}
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(frontmatter), &doc); err != nil {
		return nil, false
	}
	if doc.Kind == 0 || len(doc.Content) == 0 {
		return nil, true
	}
	mapping := doc.Content[0]
	if mapping.Kind != yaml.MappingNode {
		return nil, false
	}
	return mapping, true
}

// lockKeysSimpleForm checks every lock_* entry of the mapping and returns the
// scalar values of unknown lock_* keys.
func lockKeysSimpleForm(mapping *yaml.Node) (bool, map[string]string) {
	seen := map[string]bool{}
	unknown := map[string]string{}
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		keyNode := mapping.Content[i]
		valueNode := mapping.Content[i+1]
		key := keyNode.Value
		if key == "<<" {
			return false, nil
		}
		if !strings.HasPrefix(key, "lock_") {
			continue
		}
		if seen[key] || keyNode.Kind != yaml.ScalarNode || keyNode.Anchor != "" {
			return false, nil
		}
		seen[key] = true
		ok, unknownValue := checkLockValueSimpleForm(key, valueNode)
		if !ok {
			return false, nil
		}
		if unknownValue != nil {
			unknown[key] = *unknownValue
		}
	}
	return true, unknown
}

// checkLockValueSimpleForm checks one lock value: no alias or anchor, a flat
// scalar sequence for lock_keys, a scalar otherwise. For an unknown lock_* key
// the scalar value is returned.
func checkLockValueSimpleForm(key string, valueNode *yaml.Node) (bool, *string) {
	if valueNode.Kind == yaml.AliasNode || valueNode.Anchor != "" {
		return false, nil
	}
	if key == "lock_keys" {
		return lockKeysValueSimpleForm(valueNode), nil
	}
	if valueNode.Kind != yaml.ScalarNode {
		return false, nil
	}
	if isKnownLockFieldKey(key) {
		return true, nil
	}
	value := valueNode.Value
	return true, &value
}

func lockKeysValueSimpleForm(valueNode *yaml.Node) bool {
	if valueNode.Kind != yaml.SequenceNode {
		return false
	}
	for _, item := range valueNode.Content {
		if item.Kind != yaml.ScalarNode || item.Anchor != "" {
			return false
		}
	}
	return true
}

// isKnownLockFieldKey reports whether key is one of the five lock fields the
// reader understands.
func isKnownLockFieldKey(key string) bool {
	for _, candidate := range lockFieldKeys {
		if key == candidate {
			return true
		}
	}
	return false
}

// rawLockBlock returns the frontmatter lines of every lock_* (or "<<") key
// line plus its continuation lines, joined with "\n". Used to compare broken
// pages byte for byte.
func rawLockBlock(content []byte) string {
	lines := strings.Split(string(content), "\n")
	closing, ok := frontmatterLineBounds(lines)
	if !ok {
		return ""
	}
	block := make([]string, 0)
	for i := 1; i < closing; i++ {
		key, ok := rawFrontmatterKey(lines[i])
		if !ok || (!strings.HasPrefix(key, "lock_") && key != "<<") {
			continue
		}
		block = append(block, lines[i])
		i++
		for i < closing && isLockFieldContinuation(strings.TrimSuffix(lines[i], "\r")) {
			block = append(block, lines[i])
			i++
		}
		i--
	}
	return strings.Join(block, "\n")
}

// rawFrontmatterKey extracts a line's key before the colon, accepting an
// indented or quoted key.
func rawFrontmatterKey(line string) (string, bool) {
	s := strings.TrimLeft(strings.TrimSuffix(line, "\r"), " \t")
	if s == "" || strings.HasPrefix(s, "#") {
		return "", false
	}
	if s[0] == '"' || s[0] == '\'' {
		quote := s[0]
		end := strings.IndexByte(s[1:], quote)
		if end < 0 {
			return "", false
		}
		rest := strings.TrimLeft(s[2+end:], " \t")
		if !strings.HasPrefix(rest, ":") {
			return "", false
		}
		return s[1 : 1+end], true
	}
	idx := strings.IndexByte(s, ':')
	if idx <= 0 {
		return "", false
	}
	return strings.TrimSpace(s[:idx]), true
}
