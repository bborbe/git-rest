// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package git

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	stderrors "errors"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/bborbe/errors"
	libtime "github.com/bborbe/time"
	"gopkg.in/yaml.v3"

	"github.com/bborbe/git-rest/pkg/metrics"
)

// LockFields are the five lock fields stored in a task file's YAML frontmatter,
// plus the task file's status and phase read alongside them. Status and phase
// are never written or removed by the lock path.
type LockFields struct {
	LockCluster    string   `json:"lock_cluster"     yaml:"lock_cluster"`
	LockJob        string   `json:"lock_job"         yaml:"lock_job"`
	LockID         string   `json:"lock_id"          yaml:"lock_id"`
	LockValidUntil string   `json:"lock_valid_until" yaml:"lock_valid_until"`
	LockKeys       []string `json:"lock_keys"        yaml:"lock_keys"`
	Status         string   `json:"status"           yaml:"status"`
	Phase          string   `json:"phase"            yaml:"phase"`
	// lenient marks fields read line by line from an unparseable frontmatter
	// that carried a lock_id line. A lenient lock is live (fail closed) even
	// when its lock_id value could not be read.
	lenient bool
}

// LockRequest is the POST /api/v1/locks/{path} request body.
type LockRequest struct {
	LockCluster    string   `json:"lock_cluster"`
	LockJob        string   `json:"lock_job"`
	LockID         string   `json:"lock_id"`
	LockValidUntil string   `json:"lock_valid_until"`
	LockKeys       []string `json:"lock_keys"`
}

// LockResult is the POST /api/v1/locks/{path} 200 response body.
type LockResult struct {
	LockID         string `json:"lock_id"`
	LockValidUntil string `json:"lock_valid_until"`
	Status         string `json:"status"`
	Phase          string `json:"phase"`
	HeadSHA        string `json:"head_sha"`
}

// LockReleaseResult is the DELETE /api/v1/locks/{path} 200 response body.
type LockReleaseResult struct {
	HeadSHA string `json:"head_sha"`
}

// LockState is the GET /api/v1/locks/{path} 200 response body.
type LockState struct {
	LockID         string `json:"lock_id"`
	LockValidUntil string `json:"lock_valid_until"`
	LockJob        string `json:"lock_job"`
	Status         string `json:"status"`
	Phase          string `json:"phase"`
	HeadSHA        string `json:"head_sha"`
}

// Lock path sentinel errors.
var (
	ErrLockHeld           = stderrors.New("lock held")
	ErrLockConflict       = stderrors.New("lock conflict")
	ErrLockIDMismatch     = stderrors.New("lock id mismatch")
	ErrInvalidLockRequest = stderrors.New("invalid lock request")
	ErrLockUnavailable    = stderrors.New("lock unavailable")
	ErrLockFieldsReadonly = stderrors.New("lock fields readonly")
)

// LockHeldError is returned when a live lock blocks a take request. It carries
// the blocking lock's fields for the 409 response body.
type LockHeldError struct {
	LockID         string
	LockValidUntil string
	LockKeys       []string
}

// Error returns the lock-held error message.
func (e *LockHeldError) Error() string {
	return "lock held by " + e.LockID
}

// Unwrap maps LockHeldError to ErrLockHeld for errors.Is.
func (e *LockHeldError) Unwrap() error {
	return ErrLockHeld
}

// lockSkewMargin is the constant skew margin S that absorbs clock skew between
// clusters. A lock is live while lock_valid_until + S >= now.
const lockSkewMargin = 2 * time.Minute

// lockPushMaxAttempts bounds the number of lock push attempts.
const lockPushMaxAttempts = 5

// lockPushTimeout bounds one lock push invocation.
const lockPushTimeout = libtime.Duration(120 * time.Second)

// defaultLockFetchTimeout is the default bound on the lock path's fetch.
const defaultLockFetchTimeout = libtime.Duration(5 * time.Second)

// Lock-attempt outcome label values for the lock-attempt counter, reusing the
// typed closed set in pkg/metrics as the single source of truth.
const (
	lockResultWon       = metrics.LockAttemptResultWon
	lockResultRejected  = metrics.LockAttemptResultRejected
	lockResultHeld      = metrics.LockAttemptResultHeld
	lockResultExhausted = metrics.LockAttemptResultExhausted
	lockResultLostReply = metrics.LockAttemptResultLostReply
)

// lockFieldKeys lists the five frontmatter keys owned by the lock path.
var lockFieldKeys = []string{
	"lock_cluster",
	"lock_job",
	"lock_id",
	"lock_valid_until",
	"lock_keys",
}

// lockFieldError is a context-free error carrying a sentinel cause.
type lockFieldError struct {
	cause error
	msg   string
}

func (e *lockFieldError) Error() string { return e.msg }

func (e *lockFieldError) Unwrap() error { return e.cause }

// lockFetchTimeoutOrDefault returns the configured lock fetch timeout or the
// default when unset.
func (g *git) lockFetchTimeoutOrDefault() libtime.Duration {
	if g.lockFetchTimeout <= 0 {
		return defaultLockFetchTimeout
	}
	return g.lockFetchTimeout
}

// now returns the current time from the injected getter.
func (g *git) now() time.Time {
	return time.Time(g.currentDateTimeGetter.Now())
}

// recordLockOutcome records one lock-attempt outcome for the lock-attempt
// counter, labelled with the configured cluster and the served branch.
func (g *git) recordLockOutcome(ctx context.Context, result metrics.LockAttemptResult) {
	cluster := g.cluster
	if cluster == "" {
		cluster = "unknown"
	}
	branch := "unknown"
	if b, err := g.servedBranch(ctx); err == nil && b != "" {
		branch = b
	}
	g.metrics.IncLockAttempt(cluster, branch, string(result))
}

// recordRemoteHead records the last known served branch head.
func (g *git) recordRemoteHead(sha string) {
	if sha == "" {
		return
	}
	g.remoteHeadMu.Lock()
	g.lastRemoteHead = sha
	g.remoteHeadMu.Unlock()
}

// recordFetchedServedHead records upstream's head as the last known remote head
// when upstream is origin/<served-branch>, so the ordinary-write lock guard
// compares with the copy fetched by a push retry (spec AC5).
func (g *git) recordFetchedServedHead(ctx context.Context, upstream string) {
	branch, err := g.servedBranch(ctx)
	if err != nil || upstream != "origin/"+branch {
		return
	}
	out, err := g.runCmdOutput(ctx, g.repoPath, "rev-parse", upstream)
	if err != nil {
		return
	}
	g.recordRemoteHead(strings.TrimSpace(string(out)))
}

// lastKnownRemoteHead returns the recorded served branch head, falling back to
// git rev-parse refs/remotes/origin/<served-branch> when none was recorded.
func (g *git) lastKnownRemoteHead(ctx context.Context) (string, error) {
	g.remoteHeadMu.Lock()
	sha := g.lastRemoteHead
	g.remoteHeadMu.Unlock()
	if sha != "" {
		return sha, nil
	}
	branch, err := g.servedBranch(ctx)
	if err != nil {
		return "", err
	}
	out, err := g.runCmdOutput(ctx, g.repoPath, "rev-parse", "refs/remotes/origin/"+branch)
	if err != nil {
		return "", errors.Wrapf(ctx, err, "rev-parse origin/%s failed", branch)
	}
	return strings.TrimSpace(string(out)), nil
}

// frontmatterLineBounds locates the closing delimiter of a frontmatter block in
// lines. It returns the closing line index and whether a block exists.
func frontmatterLineBounds(lines []string) (int, bool) {
	if len(lines) < 2 || strings.TrimRight(lines[0], "\r") != "---" {
		return 0, false
	}
	for i := 1; i < len(lines); i++ {
		if strings.TrimRight(lines[i], "\r") == "---" {
			return i, true
		}
	}
	return 0, false
}

// lockFieldKeyOf reports whether line is a top-level lock field key line. A
// quoted key ("lock_id": ...) matches too, so withLockFields/withoutLockFields
// replace or remove it instead of leaving a duplicate.
func lockFieldKeyOf(line string) (string, bool) {
	lineNoCR := strings.TrimSuffix(line, "\r")
	if len(lineNoCR) == 0 || lineNoCR[0] == ' ' || lineNoCR[0] == '\t' {
		return "", false
	}
	key, ok := rawFrontmatterKey(lineNoCR)
	if !ok {
		return "", false
	}
	for _, candidate := range lockFieldKeys {
		if key == candidate {
			return key, true
		}
	}
	return "", false
}

// isLockFieldContinuation reports whether line belongs to the lock field block
// above it: any line that is not itself a top-level frontmatter key. Blank
// lines, comments, list items and a closing bracket at column 0 all belong to
// the field.
func isLockFieldContinuation(line string) bool {
	return !isTopLevelKeyLine(line)
}

// isTopLevelKeyLine reports whether line is a top-level frontmatter key line:
// not indented, not a list item, comment, closing bracket or explicit-key
// marker, and shaped like a mapping key.
func isTopLevelKeyLine(line string) bool {
	lineNoCR := strings.TrimSuffix(line, "\r")
	if lineNoCR == "" || lineNoCR[0] == ' ' || lineNoCR[0] == '\t' {
		return false
	}
	switch lineNoCR[0] {
	case '#', ']', '}', '?':
		return false
	case ':':
		// A column-0 line starting with ':' is a broken or explicit-key line,
		// never a continuation of a block value.
		return true
	}
	if lineNoCR == "-" || strings.HasPrefix(lineNoCR, "- ") {
		return false
	}
	_, _, ok := frontmatterKeyLine(lineNoCR)
	return ok
}

// yamlQuotedScalar renders value as a double-quoted YAML scalar on one line.
func yamlQuotedScalar(value string) string {
	return strconv.Quote(value)
}

// yamlQuotedSequence renders values as a YAML flow sequence of double-quoted
// scalars.
func yamlQuotedSequence(values []string) string {
	quoted := make([]string, 0, len(values))
	for _, value := range values {
		quoted = append(quoted, yamlQuotedScalar(value))
	}
	return "[" + strings.Join(quoted, ", ") + "]"
}

// lockFieldLines renders the five lock fields as frontmatter lines.
func lockFieldLines(fields LockFields, crlf bool) []string {
	suffix := ""
	if crlf {
		suffix = "\r"
	}
	keys := fields.LockKeys
	if keys == nil {
		keys = []string{}
	}
	return []string{
		"lock_cluster: " + yamlQuotedScalar(fields.LockCluster) + suffix,
		"lock_job: " + yamlQuotedScalar(fields.LockJob) + suffix,
		"lock_id: " + yamlQuotedScalar(fields.LockID) + suffix,
		"lock_valid_until: " + yamlQuotedScalar(fields.LockValidUntil) + suffix,
		"lock_keys: " + yamlQuotedSequence(keys) + suffix,
	}
}

// parseLockFields reads the five lock fields from a task file's frontmatter.
// It returns the fields, whether a frontmatter block exists, and an error
// carrying ErrMissingFrontmatter when the frontmatter is not valid YAML.
func parseLockFields(content []byte) (LockFields, bool, error) {
	frontmatter, _, ok := splitFrontmatter(string(content))
	if !ok {
		return LockFields{}, false, nil
	}
	fields := LockFields{LockKeys: []string{}}
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(frontmatter), &doc); err != nil {
		return LockFields{}, true, &lockFieldError{
			cause: ErrMissingFrontmatter,
			msg:   "parse frontmatter: " + err.Error(),
		}
	}
	if doc.Kind == 0 || len(doc.Content) == 0 {
		return fields, true, nil
	}
	mapping := doc.Content[0]
	if mapping.Kind != yaml.MappingNode {
		return fields, true, nil
	}
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		key := mapping.Content[i].Value
		value := mapping.Content[i+1]
		readLockField(key, value, &fields)
	}
	warnUnparseableLockUntil(fields)
	return fields, true, nil
}

// readLockField copies one named lock field from a YAML node into fields.
func readLockField(key string, value *yaml.Node, fields *LockFields) {
	switch key {
	case "lock_cluster":
		fields.LockCluster = value.Value
	case "lock_job":
		fields.LockJob = value.Value
	case "lock_id":
		fields.LockID = value.Value
	case "lock_valid_until":
		fields.LockValidUntil = value.Value
	case "lock_keys":
		if value.Kind != yaml.SequenceNode {
			return
		}
		fields.LockKeys = make([]string, 0, len(value.Content))
		for _, item := range value.Content {
			if item.Kind == yaml.ScalarNode {
				fields.LockKeys = append(fields.LockKeys, item.Value)
			}
		}
	case "status":
		fields.Status = value.Value
	case "phase":
		fields.Phase = value.Value
	default:
		if strings.HasPrefix(key, "lock_") {
			slog.Warn("git-rest: unknown lock field ignored", "key", key)
		}
	}
}

// parseLockFieldsLenient reads the lock fields and status/phase from a task
// file's frontmatter line by line when the frontmatter is not valid YAML. It
// reports whether a frontmatter block exists and whether a lock_id line is
// present at all, independent of whether its value is readable (fail closed).
func parseLockFieldsLenient(
	content []byte,
) (fields LockFields, hasFrontmatter, hasLockIDLine bool) {
	fields = LockFields{LockKeys: []string{}}
	lines := strings.Split(string(content), "\n")
	closing, ok := frontmatterLineBounds(lines)
	if !ok {
		return fields, false, false
	}
	hasFrontmatter = true
	for i := 1; i < closing; i++ {
		key, value, isKey := frontmatterKeyLine(lines[i])
		if !isKey {
			continue
		}
		switch key {
		case "lock_cluster":
			fields.LockCluster = unquoteYAMLScalar(value)
		case "lock_job":
			fields.LockJob = unquoteYAMLScalar(value)
		case "lock_id":
			hasLockIDLine = true
			fields.LockID = unquoteYAMLScalar(value)
		case "lock_valid_until":
			fields.LockValidUntil = unquoteYAMLScalar(value)
		case "lock_keys":
			j := i + 1
			for j < closing && !isTopLevelKeyLine(lines[j]) {
				j++
			}
			fields.LockKeys = append(
				fields.LockKeys,
				parseLockKeysLenient(value, lines[i+1:j])...,
			)
			i = j - 1
		case "status":
			fields.Status = unquoteYAMLScalar(value)
		case "phase":
			fields.Phase = unquoteYAMLScalar(value)
		default:
			// Unknown lock_* keys are ignored; lock field format drift must not
			// fail the scan.
		}
	}
	return fields, hasFrontmatter, hasLockIDLine
}

// parseLockKeysLenient reads a lock_keys value and its continuation lines up
// to the next top-level key: a flow list (single- or multi-line) or a block
// list of "- item" lines. Unreadable content yields no keys, so the page is
// held only for itself.
func parseLockKeysLenient(value string, continuation []string) []string {
	trimmedValue := stripYAMLComment(
		strings.TrimSpace(strings.TrimSuffix(value, "\r")),
	)
	if strings.HasPrefix(trimmedValue, "[") {
		parts := make([]string, 0, len(continuation)+1)
		parts = append(parts, trimmedValue)
		for _, line := range continuation {
			parts = append(parts, stripYAMLComment(
				strings.TrimSpace(strings.TrimSuffix(line, "\r")),
			))
		}
		return parseYAMLFlowSequence(strings.Join(parts, " "))
	}
	if trimmedValue != "" {
		return parseYAMLFlowSequence(trimmedValue)
	}
	keys := make([]string, 0, len(continuation))
	for _, line := range continuation {
		item := stripYAMLComment(
			strings.TrimSpace(strings.TrimSuffix(line, "\r")),
		)
		if strings.HasPrefix(item, "- ") {
			keys = append(keys, unquoteYAMLScalar(strings.TrimSpace(item[2:])))
		}
	}
	return keys
}

// stripYAMLComment cuts an unquoted " #" comment from a scalar line and trims
// trailing whitespace. Quoted text keeps its '#'.
func stripYAMLComment(s string) string {
	var quote byte
	for i := 0; i < len(s); i++ {
		c := s[i]
		if quote != 0 {
			if quote == '"' && c == '\\' {
				i++
				continue
			}
			if c == quote {
				quote = 0
			}
			continue
		}
		if c == '"' || c == '\'' {
			quote = c
			continue
		}
		if c == '#' && (i == 0 || s[i-1] == ' ' || s[i-1] == '\t') {
			return strings.TrimRight(s[:i], " \t")
		}
	}
	return strings.TrimRight(s, " \t")
}

// frontmatterKeyLine splits a top-level frontmatter key line into key and raw
// value, accepting a quoted key. Indented lines and lines without a colon are
// not key lines.
func frontmatterKeyLine(line string) (string, string, bool) {
	lineNoCR := strings.TrimSuffix(line, "\r")
	if len(lineNoCR) == 0 || lineNoCR[0] == ' ' || lineNoCR[0] == '\t' {
		return "", "", false
	}
	key, ok := rawFrontmatterKey(lineNoCR)
	if !ok {
		return "", "", false
	}
	colon := strings.Index(lineNoCR, ":")
	if lineNoCR[0] == '"' || lineNoCR[0] == '\'' {
		quote := lineNoCR[0]
		if end := strings.IndexByte(lineNoCR[1:], quote); end >= 0 {
			rest := lineNoCR[2+end:]
			if c := strings.IndexByte(rest, ':'); c >= 0 {
				colon = 2 + end + c
			}
		}
	}
	if colon < 0 {
		return "", "", false
	}
	value := strings.TrimSpace(lineNoCR[colon+1:])
	return key, value, true
}

// unquoteYAMLScalar removes YAML scalar quoting and escapes from a raw value.
func unquoteYAMLScalar(value string) string {
	value = strings.TrimSpace(value)
	if len(value) >= 2 && value[0] == '"' && value[len(value)-1] == '"' {
		var out string
		if err := yaml.Unmarshal([]byte(value), &out); err == nil {
			return out
		}
		return value[1 : len(value)-1]
	}
	if len(value) >= 2 && value[0] == '\'' && value[len(value)-1] == '\'' {
		return strings.ReplaceAll(value[1:len(value)-1], "''", "'")
	}
	return value
}

// parseYAMLFlowSequence parses a YAML flow sequence value into strings. It
// returns an empty list when the value cannot be read.
func parseYAMLFlowSequence(value string) []string {
	trimmed := strings.TrimSpace(value)
	var keys []string
	if err := yaml.Unmarshal([]byte(trimmed), &keys); err == nil {
		if keys == nil {
			return []string{}
		}
		return keys
	}
	if !strings.HasPrefix(trimmed, "[") || !strings.HasSuffix(trimmed, "]") {
		return []string{}
	}
	inner := strings.TrimSpace(trimmed[1 : len(trimmed)-1])
	if inner == "" {
		return []string{}
	}
	parts := strings.Split(inner, ",")
	keys = make([]string, 0, len(parts))
	for _, part := range parts {
		keys = append(
			keys,
			unquoteYAMLScalar(stripYAMLComment(strings.TrimSpace(part))),
		)
	}
	return keys
}

// warnUnparseableLockUntil logs an unparseable lock_valid_until value.
func warnUnparseableLockUntil(fields LockFields) {
	if fields.LockValidUntil == "" {
		return
	}
	if _, err := time.Parse(time.RFC3339, fields.LockValidUntil); err != nil {
		slog.Warn(
			"git-rest: unparseable lock_valid_until treated as live",
			"lock_valid_until",
			fields.LockValidUntil,
		)
	}
}

// isLockLive reports whether fields describe a live lock at now. A lock with an
// unparseable lock_valid_until is treated as live (fail closed).
func isLockLive(fields LockFields, now time.Time) bool {
	if fields.LockID == "" {
		return false
	}
	return isLenientLockLive(fields, now)
}

// isLenientLockLive reports whether a leniently parsed lock is live at now. It
// does not require a non-empty lock_id: the caller has already established that
// a lock_id line was present, so a missing or unparseable validity is live.
func isLenientLockLive(fields LockFields, now time.Time) bool {
	validUntil, err := time.Parse(time.RFC3339, fields.LockValidUntil)
	if err != nil {
		return true
	}
	return !validUntil.Add(lockSkewMargin).Before(now)
}

// indexedLockLive reports whether an indexed lock is live at now. A lenient
// lock (unparseable sibling frontmatter with a lock_id line) fails closed.
func indexedLockLive(fields LockFields, now time.Time) bool {
	if fields.lenient {
		return isLenientLockLive(fields, now)
	}
	return isLockLive(fields, now)
}

// withLockFields replaces the five lock fields in content's frontmatter with
// the given values, leaving every other byte identical.
func withLockFields(content []byte, fields LockFields) ([]byte, error) {
	lines := strings.Split(string(content), "\n")
	closing, ok := frontmatterLineBounds(lines)
	if !ok {
		return nil, &lockFieldError{
			cause: ErrMissingFrontmatter,
			msg:   "missing frontmatter block",
		}
	}
	crlf := strings.HasSuffix(lines[0], "\r")
	replacement := lockFieldLines(fields, crlf)
	fm, insertAt := removeLockFieldLines(lines, closing)
	if insertAt < 0 {
		insertAt = len(fm)
	}
	newFM := make([]string, 0, len(fm)+len(replacement))
	newFM = append(newFM, fm[:insertAt]...)
	newFM = append(newFM, replacement...)
	newFM = append(newFM, fm[insertAt:]...)
	result := make([]string, 0, len(lines)+len(replacement))
	result = append(result, lines[:1]...)
	result = append(result, newFM...)
	result = append(result, lines[closing:]...)
	return []byte(strings.Join(result, "\n")), nil
}

// removeLockFieldLines returns the frontmatter lines with the five lock field
// keys and everything that belongs to them removed, plus the index of the
// first removal. For parseable frontmatter the line range of each lock field
// comes from the parsed YAML node positions (the key line through the line
// before the next top-level key); for unparseable frontmatter the field runs
// until the next top-level key line. Trailing empty or comment lines above the
// next key stay in the frontmatter.
func removeLockFieldLines(lines []string, closing int) ([]string, int) {
	remove, ok := lockFieldLineMask(lines, closing)
	if !ok {
		remove = lockFieldLineMaskByLine(lines, closing)
	}
	fm := make([]string, 0, closing-1)
	insertAt := -1
	for i := 1; i < closing; i++ {
		if remove[i] {
			if insertAt < 0 {
				insertAt = len(fm)
			}
			continue
		}
		fm = append(fm, lines[i])
	}
	return fm, insertAt
}

// lockFieldLineMask marks the frontmatter lines belonging to the five known
// lock fields using the parsed YAML node positions: from the key line to the
// line before the next top-level key. ok is false when the frontmatter does
// not parse as a mapping.
func lockFieldLineMask(lines []string, closing int) (map[int]bool, bool) {
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(strings.Join(lines[1:closing], "\n")), &doc); err != nil {
		return nil, false
	}
	if doc.Kind == 0 || len(doc.Content) == 0 {
		return map[int]bool{}, true
	}
	mapping := doc.Content[0]
	if mapping.Kind != yaml.MappingNode {
		return nil, false
	}
	remove := map[int]bool{}
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		if !isKnownLockFieldKey(mapping.Content[i].Value) {
			continue
		}
		start := mapping.Content[i].Line
		end := closing
		if i+2 < len(mapping.Content) {
			end = mapping.Content[i+2].Line
		}
		if end > closing {
			end = closing
		}
		end = trimTrailingFieldRange(lines, start, end)
		for line := start; line < end; line++ {
			remove[line] = true
		}
	}
	return remove, true
}

// trimTrailingFieldRange shrinks [start, end) so trailing empty or comment
// lines standing above the next field stay in the frontmatter. Lines between
// list items are not trailing and stay part of the field.
func trimTrailingFieldRange(lines []string, start, end int) int {
	for end > start {
		trimmed := strings.TrimSpace(strings.TrimSuffix(lines[end-1], "\r"))
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			end--
			continue
		}
		break
	}
	return end
}

// lockFieldLineMaskByLine marks lock field lines in unparseable frontmatter:
// the key line and every line after it until the next top-level key line.
func lockFieldLineMaskByLine(lines []string, closing int) map[int]bool {
	remove := map[int]bool{}
	for i := 1; i < closing; i++ {
		if _, isLock := lockFieldKeyOf(lines[i]); !isLock {
			continue
		}
		j := i + 1
		for j < closing && !isTopLevelKeyLine(lines[j]) {
			j++
		}
		end := trimTrailingFieldRange(lines, i, j)
		for k := i; k < end; k++ {
			remove[k] = true
		}
		i = end - 1
	}
	return remove
}

// withoutLockFields removes the five named lock fields from content's
// frontmatter, leaving unknown lock_* keys and the rest of the file identical.
// A document without a frontmatter block is returned unchanged.
//
//nolint:unparam // signature pinned by the lock-field contract
func withoutLockFields(content []byte) ([]byte, error) {
	lines := strings.Split(string(content), "\n")
	closing, ok := frontmatterLineBounds(lines)
	if !ok {
		return content, nil
	}
	fm, _ := removeLockFieldLines(lines, closing)
	result := make([]string, 0, len(lines))
	result = append(result, lines[:1]...)
	result = append(result, fm...)
	result = append(result, lines[closing:]...)
	return []byte(strings.Join(result, "\n")), nil
}

// rewriteReleasedContent removes the five lock fields from content and
// verifies the rewrite, refusing when the result is not readable or changed
// other fields.
func rewriteReleasedContent(ctx context.Context, content []byte) ([]byte, error) {
	newContent, err := withoutLockFields(content)
	if err != nil {
		return nil, errors.Wrap(ctx, err, "remove lock fields")
	}
	if err := verifyLockRewrite(ctx, content, newContent, nil); err != nil {
		return nil, err
	}
	return newContent, nil
}

// verifyLockRewrite parses before and after and reports whether the rewrite
// left the intended lock fields and every other frontmatter field and the body
// unchanged. want nil means the five lock fields must be absent (release).
func verifyLockRewrite(ctx context.Context, before, after []byte, want *LockFields) error {
	afterFields, afterHasFM, afterErr := parseLockFields(after)
	if afterErr != nil || !afterHasFM {
		return errors.Wrapf(
			ctx,
			ErrLockFieldsReadonly,
			"lock rewrite left unreadable frontmatter: %v",
			afterErr,
		)
	}
	if want == nil {
		if lockFieldsPresentFive(afterFields) {
			return errors.Wrap(
				ctx,
				ErrLockFieldsReadonly,
				"lock rewrite left lock fields behind",
			)
		}
	} else if !sameLockFields(afterFields, *want) {
		return errors.Wrap(
			ctx,
			ErrLockFieldsReadonly,
			"lock rewrite produced different lock fields",
		)
	}
	beforeOther, beforeOK := nonLockFrontmatterFields(before)
	afterOther, afterOK := nonLockFrontmatterFields(after)
	if !beforeOK || !afterOK || !reflect.DeepEqual(beforeOther, afterOther) {
		return errors.Wrap(
			ctx,
			ErrLockFieldsReadonly,
			"lock rewrite changed other frontmatter fields",
		)
	}
	_, beforeBody, beforeFM := splitFrontmatter(string(before))
	_, afterBody, afterFM := splitFrontmatter(string(after))
	if !beforeFM || !afterFM || beforeBody != afterBody {
		return errors.Wrap(ctx, ErrLockFieldsReadonly, "lock rewrite changed the body")
	}
	return nil
}

// lockFieldsPresentFive reports whether any of the five lock fields is set.
func lockFieldsPresentFive(fields LockFields) bool {
	return fields.LockCluster != "" ||
		fields.LockJob != "" ||
		fields.LockID != "" ||
		fields.LockValidUntil != "" ||
		len(fields.LockKeys) > 0
}

// sameLockFields reports whether two parsed field sets carry the same five
// lock values.
func sameLockFields(a, b LockFields) bool {
	return a.LockCluster == b.LockCluster &&
		a.LockJob == b.LockJob &&
		a.LockID == b.LockID &&
		a.LockValidUntil == b.LockValidUntil &&
		slices.Equal(a.LockKeys, b.LockKeys)
}

// nonLockFrontmatterFields decodes the frontmatter into a map and drops the
// five known lock fields, leaving every other field for comparison.
func nonLockFrontmatterFields(content []byte) (map[string]any, bool) {
	frontmatter, _, ok := splitFrontmatter(string(content))
	if !ok {
		return nil, false
	}
	out := map[string]any{}
	if err := yaml.Unmarshal([]byte(frontmatter), &out); err != nil {
		return nil, false
	}
	for _, key := range lockFieldKeys {
		delete(out, key)
	}
	return out, true
}

// validateLockRequest validates the caller-visible fields of a take request.
func validateLockRequest(ctx context.Context, request LockRequest, now time.Time) error {
	if request.LockCluster == "" {
		return errors.Wrap(ctx, ErrInvalidLockRequest, "lock_cluster must not be empty")
	}
	if request.LockJob == "" {
		return errors.Wrap(ctx, ErrInvalidLockRequest, "lock_job must not be empty")
	}
	if request.LockID == "" {
		return errors.Wrap(ctx, ErrInvalidLockRequest, "lock_id must not be empty")
	}
	validUntil, err := time.Parse(time.RFC3339, request.LockValidUntil)
	if err != nil {
		return errors.Wrapf(ctx, ErrInvalidLockRequest, "lock_valid_until must be RFC3339: %v", err)
	}
	if !validUntil.After(now) {
		return errors.Wrap(ctx, ErrInvalidLockRequest, "lock_valid_until must be in the future")
	}
	if len(request.LockKeys) == 0 {
		return errors.Wrap(ctx, ErrInvalidLockRequest, "lock_keys must not be empty")
	}
	for _, key := range request.LockKeys {
		if key == "" {
			return errors.Wrap(ctx, ErrInvalidLockRequest, "lock_keys entries must not be empty")
		}
	}
	return nil
}

// servedBranch resolves the branch git-rest serves from the repository's
// current branch.
func (g *git) servedBranch(ctx context.Context) (string, error) {
	out, err := g.runCmdOutput(ctx, g.repoPath, "symbolic-ref", "--short", "HEAD")
	if err != nil {
		return "", errors.Wrapf(ctx, ErrLockUnavailable, "resolve served branch: %v", err)
	}
	branch := strings.TrimSpace(string(out))
	if branch == "" {
		return "", errors.Wrap(ctx, ErrLockUnavailable, "served branch is empty")
	}
	return branch, nil
}

// fetchServedBranch fetches the served branch from origin bounded by the lock
// fetch timeout and returns the fetched remote head.
func (g *git) fetchServedBranch(ctx context.Context, branch string) (string, error) {
	fetchCtx, cancel := context.WithTimeout(ctx, g.lockFetchTimeoutOrDefault().Duration())
	defer cancel()
	if err := g.runCmd(fetchCtx, g.repoPath, "fetch", "--no-tags", "origin", branch); err != nil {
		slog.WarnContext(
			ctx,
			"git-rest: lock fetch failed",
			"branch",
			branch,
			"error",
			err.Error(),
		)
		return "", errors.Wrapf(ctx, ErrLockUnavailable, "fetch origin %s: %v", branch, err)
	}
	out, err := g.runCmdOutput(ctx, g.repoPath, "rev-parse", "refs/remotes/origin/"+branch)
	if err != nil {
		return "", errors.Wrapf(ctx, ErrLockUnavailable, "rev-parse origin/%s: %v", branch, err)
	}
	head := strings.TrimSpace(string(out))
	g.recordRemoteHead(head)
	return head, nil
}

// showFileAt returns the content of path at the given commit.
func (g *git) showFileAt(ctx context.Context, head, path string) ([]byte, error) {
	out, err := g.runCmdRaw(ctx, g.repoPath, "show", head+":"+path)
	if err != nil {
		text := string(out)
		if strings.Contains(text, "does not exist") || strings.Contains(text, "exists on disk") {
			return nil, errors.Wrapf(ctx, ErrNotFound, "file %s not found at %s", path, head)
		}
		return nil, errors.Wrapf(
			ctx,
			ErrLockUnavailable,
			"show %s at %s: %s",
			path,
			head,
			strings.TrimSpace(text),
		)
	}
	return out, nil
}

// liveFolder returns the directory of path.
func liveFolder(path string) string {
	return filepath.Dir(path)
}

// listLiveFolderFiles lists the direct *.md children of folder at head as
// repo-relative paths. The listing uses -z so unusual names (spaces,
// non-ASCII) are emitted verbatim instead of C-quoted.
func (g *git) listLiveFolderFiles(ctx context.Context, head, folder string) ([]string, error) {
	tree := head
	if folder != "." && folder != "" {
		tree = head + ":" + folder
	}
	out, err := g.runCmdOutput(ctx, g.repoPath, "ls-tree", "--name-only", "-z", tree)
	if err != nil {
		return nil, errors.Wrapf(
			ctx,
			ErrLockUnavailable,
			"list live folder %s at %s: %v",
			folder,
			head,
			err,
		)
	}
	names := make([]string, 0)
	for _, part := range strings.Split(string(out), "\x00") {
		if part == "" || !strings.HasSuffix(part, ".md") {
			continue
		}
		if folder != "." && folder != "" {
			names = append(names, path.Join(folder, part))
			continue
		}
		names = append(names, part)
	}
	return names, nil
}

// liveLocksInFolder returns the lock fields of every direct *.md child of
// folder at head that carries lock fields, keyed by repo-relative path. The
// result comes from the per-folder in-memory lock index: a full read on the
// first check or when the old checked head is unusable, otherwise only the
// files changed since the last checked head are read.
func (g *git) liveLocksInFolder(
	ctx context.Context,
	head, folder string,
) (map[string]LockFields, error) {
	return g.lockIndexOrInit().check(ctx, g.lockIndexDeps(), head, folder)
}

// fileModeAt returns the tree entry mode of path at parent, defaulting to
// 100644.
func (g *git) fileModeAt(ctx context.Context, parent, path string) string {
	out, err := g.runCmdOutput(ctx, g.repoPath, "ls-tree", parent, "--", path)
	if err != nil {
		return "100644"
	}
	fields := strings.Fields(strings.TrimSpace(string(out)))
	if len(fields) == 0 {
		return "100644"
	}
	return fields[0]
}

// commitOnHead creates one commit whose parent is parent carrying path's new
// content, without touching the working tree, local branch or main index.
func (g *git) commitOnHead(
	ctx context.Context,
	parent, path string,
	content []byte,
	message string,
) (string, error) {
	blobOut, err := g.runCmdInput(ctx, g.repoPath, content, "hash-object", "-w", "--stdin")
	if err != nil {
		return "", errors.Wrap(ctx, err, "hash lock blob")
	}
	blob := strings.TrimSpace(string(blobOut))
	mode := g.fileModeAt(ctx, parent, path)
	indexFile, err := os.CreateTemp("", "git-rest-lock-index-*")
	if err != nil {
		return "", errors.Wrap(ctx, err, "create temp index")
	}
	indexPath := indexFile.Name()
	_ = indexFile.Close()
	_ = os.Remove(indexPath)
	defer func() { _ = os.Remove(indexPath) }()
	env := []string{"GIT_INDEX_FILE=" + indexPath}
	if err := g.runCmdEnv(ctx, g.repoPath, env, "read-tree", parent); err != nil {
		return "", errors.Wrap(ctx, err, "read tree for lock commit")
	}
	cacheInfo := mode + "," + blob + "," + path
	if err := g.runCmdEnv(
		ctx,
		g.repoPath,
		env,
		"update-index",
		"--add",
		"--cacheinfo",
		cacheInfo,
	); err != nil {
		return "", errors.Wrap(ctx, err, "update temp index for lock commit")
	}
	treeOut, err := g.runCmdOutputEnv(ctx, g.repoPath, env, "write-tree")
	if err != nil {
		return "", errors.Wrap(ctx, err, "write tree for lock commit")
	}
	tree := strings.TrimSpace(string(treeOut))
	commitOut, err := g.runCmdOutput(
		ctx,
		g.repoPath,
		"commit-tree",
		tree,
		"-p",
		parent,
		"-m",
		message,
	)
	if err != nil {
		return "", errors.Wrap(ctx, err, "commit tree for lock commit")
	}
	return strings.TrimSpace(string(commitOut)), nil
}

// pushLockCommit pushes commit to the served branch without force.
func (g *git) pushLockCommit(ctx context.Context, branch, commit string) ([]byte, error) {
	pushCtx, cancel := context.WithTimeout(
		context.WithoutCancel(ctx),
		lockPushTimeout.Duration(),
	)
	defer cancel()
	return g.runPushOnce(pushCtx, "push", "origin", commit+":refs/heads/"+branch)
}

// isDefiniteLockPushRejection reports whether push output is a definite
// rejection rather than a lost reply.
func isDefiniteLockPushRejection(output string) bool {
	for _, marker := range []string{
		"[rejected]",
		"[remote rejected]",
		"non-fast-forward",
		"cannot lock ref",
	} {
		if strings.Contains(output, marker) {
			return true
		}
	}
	return false
}

// lockKeysIntersect reports whether two key lists share any equal string.
func lockKeysIntersect(a, b []string) bool {
	for _, left := range a {
		for _, right := range b {
			if left == right {
				return true
			}
		}
	}
	return false
}

// sleepLockBackoff waits for the lock-path retry backoff, using the injected
// lockBackoff override when set and pushBackoff otherwise.
func (g *git) sleepLockBackoff(ctx context.Context, attempt int) error {
	delay := pushBackoff(attempt)
	if g.lockBackoff != nil {
		delay = g.lockBackoff(attempt)
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// TakeLock takes a lock on path by committing the five lock fields on the
// fetched remote head and pushing without force.
func (g *git) TakeLock(ctx context.Context, path string, request LockRequest) (LockResult, error) {
	ctx, _ = withPushTiming(ctx)
	if !g.lockEnabled {
		return LockResult{}, errors.Wrap(ctx, ErrLockUnavailable, "lock path disabled")
	}
	if err := validatePath(ctx, path); err != nil {
		return LockResult{}, err
	}
	if err := validateLockRequest(ctx, request, g.now()); err != nil {
		return LockResult{}, err
	}
	if !g.hasRemote(ctx) {
		return LockResult{}, errors.Wrap(ctx, ErrNoRemote, "no origin remote configured")
	}
	// servedBranch only reads the current branch (symbolic-ref --short HEAD),
	// so it is resolved once before the attempt loop without the mutex.
	branch, err := g.servedBranch(ctx)
	if err != nil {
		return LockResult{}, err
	}
	return g.takeLockAttempts(ctx, branch, path, request)
}

// takeLockAttempts runs the bounded take attempt loop. The repository mutex is
// held only for one attempt's local work (the fetch and commit construction),
// not across the push; the backoff sleep between attempts happens outside it,
// and now is re-read at the start of every attempt.
func (g *git) takeLockAttempts(
	ctx context.Context,
	branch, path string,
	request LockRequest,
) (LockResult, error) {
	for attempt := 1; attempt <= lockPushMaxAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return LockResult{}, errors.Wrap(ctx, err, "take lock cancelled")
		}
		result, retry, err := g.takeLockAttemptLocked(ctx, branch, path, request, attempt)
		if err != nil {
			return LockResult{}, err
		}
		if !retry {
			return result, nil
		}
		if attempt < lockPushMaxAttempts {
			if err := g.sleepLockBackoff(ctx, attempt+1); err != nil {
				return LockResult{}, errors.Wrap(ctx, err, "take lock backoff cancelled")
			}
		}
	}
	g.recordLockOutcome(ctx, lockResultExhausted)
	return LockResult{}, errors.Wrap(ctx, ErrLockConflict, "lock attempts exhausted")
}

// lockPrepared is the local work of one lock attempt: the commit built on the
// fetched head and the task file's status and phase at that head.
type lockPrepared struct {
	commit string
	status string
	phase  string
}

// takeLockAttemptLocked runs one take attempt. The repository mutex is held
// only for the local work (the fetch, the blocker check and the commit
// construction) and is released before the push, so a waiting flush, pull or
// ordinary write acquires it while the push is in flight.
func (g *git) takeLockAttemptLocked(
	ctx context.Context,
	branch, path string,
	request LockRequest,
	attempt int,
) (LockResult, bool, error) {
	if err := g.lockPushGate.Lock(ctx); err != nil {
		return LockResult{}, false, errors.Wrap(ctx, err, "take lock push gate")
	}
	defer g.lockPushGate.Unlock()
	contended, err := g.lockPriorityWithContextContended(ctx)
	if err != nil {
		return LockResult{}, false, errors.Wrap(ctx, err, "take lock repository lock")
	}
	if contended {
		slog.InfoContext(ctx, "lock re-check after merge", "path", path)
	}
	// Re-read the clock after the mutex is held: the wait for an ordinary push
	// can outlast lock_valid_until, and an already-expired lock must not be
	// committed.
	now := g.now()
	validUntil, parseErr := time.Parse(time.RFC3339, request.LockValidUntil)
	if parseErr != nil || !validUntil.After(now) {
		g.mu.Unlock()
		return LockResult{}, false, errors.Wrap(ctx, ErrLockConflict, "lock_valid_until has passed")
	}
	result, prepared, proceed, prepareErr := g.takeLockPrepareLocked(
		ctx,
		branch,
		path,
		request,
		now,
	)
	g.mu.Unlock()
	if prepareErr != nil || !proceed {
		return result, false, prepareErr
	}
	out, pushErr := g.pushLockCommit(ctx, branch, prepared.commit)
	if pushErr == nil {
		// recordRemoteHead takes remoteHeadMu; no repository mutex is held across the push.
		g.recordRemoteHead(prepared.commit)
		g.recordLockOutcome(ctx, lockResultWon)
		return LockResult{
			LockID:         request.LockID,
			LockValidUntil: request.LockValidUntil,
			Status:         prepared.status,
			Phase:          prepared.phase,
			HeadSHA:        prepared.commit,
		}, false, nil
	}
	return g.resolveTakePushFailure(ctx, branch, path, request, attempt, out, pushErr)
}

// takeLockPrepareLocked performs one take attempt's local work under the
// repository mutex: fetch the served branch, read and check the task file,
// check the blockers, and build the lock commit on the fetched head. It returns
// proceed=false with a terminal result when the attempt needs no push (an
// idempotent repeat or a blocking lock). The caller holds the repository mutex.
func (g *git) takeLockPrepareLocked(
	ctx context.Context,
	branch, path string,
	request LockRequest,
	now time.Time,
) (LockResult, lockPrepared, bool, error) {
	head, err := g.fetchServedBranch(ctx, branch)
	if err != nil {
		return LockResult{}, lockPrepared{}, false, err
	}
	content, err := g.showFileAt(ctx, head, path)
	if err != nil {
		return LockResult{}, lockPrepared{}, false, err
	}
	fields, hasFM, err := parseLockFields(content)
	if err != nil {
		return LockResult{}, lockPrepared{}, false, errors.Wrap(ctx, err, "parse lock fields")
	}
	if !hasFM {
		return LockResult{}, lockPrepared{}, false, errors.Wrap(
			ctx,
			ErrMissingFrontmatter,
			"task file has no frontmatter",
		)
	}
	if simple, _ := lockGuardSimpleForm(content); !simple {
		return LockResult{}, lockPrepared{}, false, errors.Wrapf(
			ctx,
			ErrLockFieldsReadonly,
			"lock fields on %s are not in simple form",
			path,
		)
	}
	result, proceed, err := g.checkTakeBlockers(ctx, head, path, fields, request, now)
	if err != nil || !proceed {
		return result, lockPrepared{}, false, err
	}
	intended := LockFields{
		LockCluster:    request.LockCluster,
		LockJob:        request.LockJob,
		LockID:         request.LockID,
		LockValidUntil: request.LockValidUntil,
		LockKeys:       request.LockKeys,
	}
	newContent, err := withLockFields(content, intended)
	if err != nil {
		return LockResult{}, lockPrepared{}, false, errors.Wrap(ctx, err, "apply lock fields")
	}
	if err := verifyLockRewrite(ctx, content, newContent, &intended); err != nil {
		return LockResult{}, lockPrepared{}, false, err
	}
	commit, err := g.commitOnHead(ctx, head, path, newContent, "git-rest: lock "+path)
	if err != nil {
		return LockResult{}, lockPrepared{}, false, err
	}
	return LockResult{}, lockPrepared{
		commit: commit,
		status: fields.Status,
		phase:  fields.Phase,
	}, true, nil
}

// checkTakeBlockers checks the task file's own lock and the live folder's locks.
// It returns proceed=true when the take may write its lock commit.
func (g *git) checkTakeBlockers(
	ctx context.Context,
	head, path string,
	own LockFields,
	request LockRequest,
	now time.Time,
) (LockResult, bool, error) {
	if isLockLive(own, now) {
		if own.LockID == request.LockID {
			g.recordLockOutcome(ctx, lockResultWon)
			slog.InfoContext(
				ctx,
				"git-rest: lock already held by this request",
				"path",
				path,
				"lock_id",
				own.LockID,
			)
			return LockResult{
				LockID:         own.LockID,
				LockValidUntil: own.LockValidUntil,
				Status:         own.Status,
				Phase:          own.Phase,
				HeadSHA:        head,
			}, false, nil
		}
		g.recordLockOutcome(ctx, lockResultHeld)
		return LockResult{}, false, &LockHeldError{
			LockID:         own.LockID,
			LockValidUntil: own.LockValidUntil,
			LockKeys:       own.LockKeys,
		}
	}
	locks, err := g.liveLocksInFolder(ctx, head, liveFolder(path))
	if err != nil {
		return LockResult{}, false, err
	}
	for filePath, lock := range locks {
		if filePath == path {
			continue
		}
		if indexedLockLive(lock, now) && lockKeysIntersect(lock.LockKeys, request.LockKeys) {
			g.recordLockOutcome(ctx, lockResultHeld)
			return LockResult{}, false, &LockHeldError{
				LockID:         lock.LockID,
				LockValidUntil: lock.LockValidUntil,
				LockKeys:       lock.LockKeys,
			}
		}
	}
	return LockResult{}, true, nil
}

// resolveTakePushFailure classifies a failed lock push and either retries or
// returns the outcome.
func (g *git) resolveTakePushFailure(
	ctx context.Context,
	branch, path string,
	request LockRequest,
	attempt int,
	out []byte,
	pushErr error,
) (LockResult, bool, error) {
	if isDefiniteLockPushRejection(string(out)) {
		slog.WarnContext(
			ctx,
			"git-rest: lock push rejected",
			"attempt",
			attempt,
			"path",
			path,
			"output",
			strings.TrimSpace(string(out)),
			"error",
			pushErr.Error(),
		)
		g.recordLockOutcome(ctx, lockResultRejected)
		if attempt >= lockPushMaxAttempts {
			g.recordLockOutcome(ctx, lockResultExhausted)
			return LockResult{}, false, errors.Wrapf(
				ctx,
				ErrLockConflict,
				"lock push rejected after %d attempts",
				attempt,
			)
		}
		return LockResult{}, true, nil
	}
	slog.WarnContext(
		ctx,
		"git-rest: lock push reply lost; checking remote",
		"attempt",
		attempt,
		"path",
		path,
		"error",
		pushErr.Error(),
		"output",
		strings.TrimSpace(string(out)),
	)
	g.recordLockOutcome(ctx, lockResultLostReply)
	return g.resolveLostLockReply(ctx, branch, path, request)
}

// resolveLostLockReply fetches the served branch and inspects the task file for
// the caller's own lock id.
func (g *git) resolveLostLockReply(
	ctx context.Context,
	branch, path string,
	request LockRequest,
) (LockResult, bool, error) {
	if _, err := g.lockPriorityWithContextContended(ctx); err != nil {
		return LockResult{}, false, errors.Wrap(ctx, err, "lock lost-reply repository lock")
	}
	defer g.mu.Unlock()
	head, err := g.fetchServedBranch(ctx, branch)
	if err != nil {
		return LockResult{}, false, err
	}
	content, err := g.showFileAt(ctx, head, path)
	if err != nil {
		return LockResult{}, false, err
	}
	fields, _, err := parseLockFields(content)
	if err != nil {
		return LockResult{}, false, errors.Wrap(ctx, err, "parse lock fields after lost reply")
	}
	if fields.LockID == request.LockID && fields.LockID != "" {
		slog.WarnContext(
			ctx,
			"git-rest: lost push reply resolved: own lock id present",
			"path",
			path,
			"lock_id",
			fields.LockID,
			"head",
			head,
		)
		g.recordRemoteHead(head)
		g.recordLockOutcome(ctx, lockResultWon)
		return LockResult{
			LockID:         request.LockID,
			LockValidUntil: request.LockValidUntil,
			Status:         fields.Status,
			Phase:          fields.Phase,
			HeadSHA:        head,
		}, false, nil
	}
	if fields.LockID != "" {
		slog.WarnContext(
			ctx,
			"git-rest: lost push reply resolved: another lock landed",
			"path",
			path,
			"lock_id",
			fields.LockID,
		)
	} else {
		slog.WarnContext(
			ctx,
			"git-rest: lost push reply resolved: commit did not land; retrying",
			"path",
			path,
		)
	}
	return LockResult{}, true, nil
}

// ReleaseLock removes the five lock fields from path when its lock_id matches
// lockID.
func (g *git) ReleaseLock(
	ctx context.Context,
	path string,
	lockID string,
) (LockReleaseResult, error) {
	ctx, _ = withPushTiming(ctx)
	if !g.lockEnabled {
		return LockReleaseResult{}, errors.Wrap(ctx, ErrLockUnavailable, "lock path disabled")
	}
	if err := validatePath(ctx, path); err != nil {
		return LockReleaseResult{}, err
	}
	if lockID == "" {
		return LockReleaseResult{}, errors.Wrap(
			ctx,
			ErrInvalidLockRequest,
			"lock_id must not be empty",
		)
	}
	if !g.hasRemote(ctx) {
		return LockReleaseResult{}, errors.Wrap(ctx, ErrNoRemote, "no origin remote configured")
	}
	// servedBranch only reads the current branch (symbolic-ref --short HEAD),
	// so it is resolved once before the attempt loop without the mutex.
	branch, err := g.servedBranch(ctx)
	if err != nil {
		return LockReleaseResult{}, err
	}
	return g.releaseLockAttempts(ctx, branch, path, lockID)
}

// releaseLockAttempts runs the bounded release attempt loop. The repository
// mutex is held only for one attempt's local work (the fetch and commit
// construction), not across the push; the backoff sleep between attempts
// happens outside it.
func (g *git) releaseLockAttempts(
	ctx context.Context,
	branch, path, lockID string,
) (LockReleaseResult, error) {
	for attempt := 1; attempt <= lockPushMaxAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return LockReleaseResult{}, errors.Wrap(ctx, err, "release lock cancelled")
		}
		result, retry, err := g.releaseLockAttemptLocked(ctx, branch, path, lockID, attempt)
		if err != nil {
			return LockReleaseResult{}, err
		}
		if !retry {
			return result, nil
		}
		if attempt < lockPushMaxAttempts {
			if err := g.sleepLockBackoff(ctx, attempt+1); err != nil {
				return LockReleaseResult{}, errors.Wrap(ctx, err, "release lock backoff cancelled")
			}
		}
	}
	return LockReleaseResult{}, errors.Wrap(ctx, ErrLockConflict, "release attempts exhausted")
}

// releaseLockAttemptLocked runs one release attempt. The repository mutex is
// held only for the local work (the fetch, the lock-id check and the commit
// construction) and is released before the push, so a waiting flush, pull or
// ordinary write acquires it while the push is in flight.
func (g *git) releaseLockAttemptLocked(
	ctx context.Context,
	branch, path, lockID string,
	attempt int,
) (LockReleaseResult, bool, error) {
	if err := g.lockPushGate.Lock(ctx); err != nil {
		return LockReleaseResult{}, false, errors.Wrap(ctx, err, "release lock push gate")
	}
	defer g.lockPushGate.Unlock()
	contended, err := g.lockPriorityWithContextContended(ctx)
	if err != nil {
		return LockReleaseResult{}, false, errors.Wrap(ctx, err, "release lock repository lock")
	}
	if contended {
		slog.InfoContext(ctx, "lock re-check after merge", "path", path)
	}
	prepared, prepareErr := g.releaseLockPrepareLocked(ctx, branch, path, lockID)
	g.mu.Unlock()
	if prepareErr != nil {
		return LockReleaseResult{}, false, prepareErr
	}
	out, pushErr := g.pushLockCommit(ctx, branch, prepared.commit)
	if pushErr == nil {
		g.recordRemoteHead(prepared.commit)
		return LockReleaseResult{HeadSHA: prepared.commit}, false, nil
	}
	if isDefiniteLockPushRejection(string(out)) {
		slog.WarnContext(
			ctx,
			"git-rest: release push rejected",
			"attempt",
			attempt,
			"path",
			path,
			"output",
			strings.TrimSpace(string(out)),
			"error",
			pushErr.Error(),
		)
		if attempt >= lockPushMaxAttempts {
			return LockReleaseResult{}, false, errors.Wrapf(
				ctx,
				ErrLockConflict,
				"release push rejected after %d attempts",
				attempt,
			)
		}
		return LockReleaseResult{}, true, nil
	}
	slog.WarnContext(
		ctx,
		"git-rest: release push reply lost; checking remote",
		"attempt",
		attempt,
		"path",
		path,
		"error",
		pushErr.Error(),
		"output",
		strings.TrimSpace(string(out)),
	)
	return g.resolveLostReleaseReply(ctx, branch, path, lockID)
}

// releaseLockPrepareLocked performs one release attempt's local work under the
// repository mutex: fetch the served branch, validate the lock id and simple
// form, rewrite the content without the lock fields, and build the release
// commit on the fetched head. The caller holds the repository mutex.
func (g *git) releaseLockPrepareLocked(
	ctx context.Context,
	branch, path, lockID string,
) (lockPrepared, error) {
	head, err := g.fetchServedBranch(ctx, branch)
	if err != nil {
		return lockPrepared{}, err
	}
	content, err := g.showFileAt(ctx, head, path)
	if err != nil {
		return lockPrepared{}, err
	}
	fields, hasFM, err := parseLockFields(content)
	if err != nil {
		return lockPrepared{}, errors.Wrap(ctx, err, "parse lock fields")
	}
	if !hasFM || fields.LockID != lockID {
		return lockPrepared{}, errors.Wrap(ctx, ErrLockIDMismatch, "lock id mismatch")
	}
	if simple, _ := lockGuardSimpleForm(content); !simple {
		return lockPrepared{}, errors.Wrapf(
			ctx,
			ErrLockFieldsReadonly,
			"lock fields on %s are not in simple form",
			path,
		)
	}
	newContent, err := rewriteReleasedContent(ctx, content)
	if err != nil {
		return lockPrepared{}, err
	}
	commit, err := g.commitOnHead(ctx, head, path, newContent, "git-rest: release "+path)
	if err != nil {
		return lockPrepared{}, err
	}
	return lockPrepared{commit: commit}, nil
}

// resolveLostReleaseReply fetches the served branch and decides whether the
// release landed.
func (g *git) resolveLostReleaseReply(
	ctx context.Context,
	branch, path, lockID string,
) (LockReleaseResult, bool, error) {
	if _, err := g.lockPriorityWithContextContended(ctx); err != nil {
		return LockReleaseResult{}, false, errors.Wrap(
			ctx,
			err,
			"release lock lost-reply repository lock",
		)
	}
	defer g.mu.Unlock()
	head, err := g.fetchServedBranch(ctx, branch)
	if err != nil {
		return LockReleaseResult{}, false, err
	}
	content, err := g.showFileAt(ctx, head, path)
	if err != nil {
		return LockReleaseResult{}, false, err
	}
	fields, _, err := parseLockFields(content)
	if err != nil {
		return LockReleaseResult{}, false, errors.Wrap(
			ctx,
			err,
			"parse lock fields after lost release reply",
		)
	}
	if fields.LockID == lockID {
		slog.WarnContext(
			ctx,
			"git-rest: lost release reply: release did not land; retrying",
			"path",
			path,
			"lock_id",
			lockID,
		)
		return LockReleaseResult{}, true, nil
	}
	g.recordRemoteHead(head)
	return LockReleaseResult{HeadSHA: head}, false, nil
}

// lockReadRefPrefix is the private ref namespace ReadLock fetches into. Each
// read uses a unique ref under it and deletes it after the read, so parallel
// reads never share a ref and never touch shared repository refs.
const lockReadRefPrefix = "refs/git-rest/lock-read/"

// newLockReadID returns a random per-call id for the private read ref.
func newLockReadID() (string, error) {
	var buf [8]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf[:]), nil
}

// deleteLockReadRef deletes the private read ref, logging a warning on failure.
// The delete is best effort and never changes the read response.
func (g *git) deleteLockReadRef(ctx context.Context, ref string) {
	cleanupCtx, cancel := context.WithTimeout(
		context.WithoutCancel(ctx),
		g.lockFetchTimeoutOrDefault().Duration(),
	)
	defer cancel()
	if _, err := g.runCmdOutput(cleanupCtx, g.repoPath, "update-ref", "-d", ref); err != nil {
		slog.WarnContext(
			ctx,
			"git-rest: delete lock read ref failed",
			"ref",
			ref,
			"error",
			err.Error(),
		)
	}
}

// ReadLock fetches the served branch into a private per-call ref and returns
// the lock state of path at that fetched commit. It takes no repository mutex
// and writes no shared ref, so it answers while a push or pull holds the
// repository mutex and parallel reads do not serialize against each other.
func (g *git) ReadLock(ctx context.Context, path string) (LockState, error) {
	if !g.lockEnabled {
		return LockState{}, errors.Wrap(ctx, ErrLockUnavailable, "lock path disabled")
	}
	if err := validatePath(ctx, path); err != nil {
		return LockState{}, err
	}
	if !g.hasRemote(ctx) {
		return LockState{}, errors.Wrap(ctx, ErrNoRemote, "no origin remote configured")
	}
	branch, err := g.servedBranch(ctx)
	if err != nil {
		return LockState{}, err
	}
	readID, err := newLockReadID()
	if err != nil {
		return LockState{}, errors.Wrap(
			ctx,
			ErrLockUnavailable,
			"generate lock read id: "+err.Error(),
		)
	}
	ref := lockReadRefPrefix + readID
	fetchCtx, cancel := context.WithTimeout(ctx, g.lockFetchTimeoutOrDefault().Duration())
	_, fetchErr := g.runCmdOutput(
		fetchCtx,
		g.repoPath,
		"fetch",
		"--no-tags",
		"--no-write-fetch-head",
		"--refmap=",
		"origin",
		"+"+branch+":"+ref,
	)
	cancel()
	if fetchErr != nil {
		slog.WarnContext(
			ctx,
			"git-rest: lock fetch failed",
			"branch",
			branch,
			"error",
			fetchErr.Error(),
		)
		return LockState{}, errors.Wrapf(
			ctx,
			ErrLockUnavailable,
			"fetch origin %s: %v",
			branch,
			fetchErr,
		)
	}
	defer g.deleteLockReadRef(ctx, ref)
	headOut, err := g.runCmdOutput(ctx, g.repoPath, "rev-parse", ref)
	if err != nil {
		return LockState{}, errors.Wrapf(ctx, ErrLockUnavailable, "rev-parse %s: %v", ref, err)
	}
	head := strings.TrimSpace(string(headOut))
	g.recordRemoteHead(head)
	content, err := g.showFileAt(ctx, head, path)
	if err != nil {
		return LockState{}, err
	}
	fields, _, err := parseLockFields(content)
	if err != nil {
		return LockState{}, errors.Wrap(ctx, err, "parse lock fields")
	}
	return LockState{
		LockID:         fields.LockID,
		LockValidUntil: fields.LockValidUntil,
		LockJob:        fields.LockJob,
		Status:         fields.Status,
		Phase:          fields.Phase,
		HeadSHA:        head,
	}, nil
}
