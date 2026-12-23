// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package git

import (
	"context"
	stderrors "errors"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/bborbe/errors"
	libtime "github.com/bborbe/time"
	"gopkg.in/yaml.v3"
)

// LockFields are the five lock fields stored in a task file's YAML frontmatter.
type LockFields struct {
	LockCluster    string   `json:"lock_cluster"     yaml:"lock_cluster"`
	LockJob        string   `json:"lock_job"         yaml:"lock_job"`
	LockID         string   `json:"lock_id"          yaml:"lock_id"`
	LockValidUntil string   `json:"lock_valid_until" yaml:"lock_valid_until"`
	LockKeys       []string `json:"lock_keys"        yaml:"lock_keys"`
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
	HeadSHA        string `json:"head_sha"`
}

// Lock path sentinel errors.
var (
	ErrLockHeld           = stderrors.New("lock held")
	ErrLockConflict       = stderrors.New("lock conflict")
	ErrLockIDMismatch     = stderrors.New("lock id mismatch")
	ErrInvalidLockRequest = stderrors.New("invalid lock request")
	ErrLockUnavailable    = stderrors.New("lock unavailable")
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

// Lock-attempt outcome label values for the lock-attempt counter.
const (
	lockResultWon       = "won"
	lockResultRejected  = "rejected"
	lockResultHeld      = "held"
	lockResultExhausted = "exhausted"
	lockResultLostReply = "lost_reply"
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
// counter. Prompt 5 wires git_rest_lock_attempts_total; until then it is a
// no-op.
func (g *git) recordLockOutcome(_ context.Context, _ string) {}

// recordRemoteHead records the last known served branch head.
func (g *git) recordRemoteHead(sha string) {
	if sha == "" {
		return
	}
	g.remoteHeadMu.Lock()
	g.lastRemoteHead = sha
	g.remoteHeadMu.Unlock()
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

// lockFieldKeyOf reports whether line is a top-level lock field key line.
func lockFieldKeyOf(line string) (string, bool) {
	lineNoCR := strings.TrimSuffix(line, "\r")
	if len(lineNoCR) == 0 || lineNoCR[0] == ' ' || lineNoCR[0] == '\t' {
		return "", false
	}
	idx := strings.Index(lineNoCR, ":")
	if idx < 0 {
		return "", false
	}
	key := strings.TrimSpace(lineNoCR[:idx])
	for _, candidate := range lockFieldKeys {
		if key == candidate {
			return key, true
		}
	}
	return "", false
}

// isLockFieldContinuation reports whether line continues a block value of the
// preceding lock field key.
func isLockFieldContinuation(line string) bool {
	if len(line) == 0 {
		return false
	}
	if line[0] == ' ' || line[0] == '\t' {
		return true
	}
	return line == "-" || strings.HasPrefix(line, "- ")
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
	default:
		if strings.HasPrefix(key, "lock_") {
			slog.Warn("git-rest: unknown lock field ignored", "key", key)
		}
	}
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
	validUntil, err := time.Parse(time.RFC3339, fields.LockValidUntil)
	if err != nil {
		return true
	}
	return !validUntil.Add(lockSkewMargin).Before(now)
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
// keys and their continuations removed, plus the index of the first removal.
func removeLockFieldLines(lines []string, closing int) ([]string, int) {
	fm := make([]string, 0, closing-1)
	insertAt := -1
	i := 1
	for i < closing {
		if _, isLock := lockFieldKeyOf(lines[i]); isLock {
			if insertAt < 0 {
				insertAt = len(fm)
			}
			i++
			for i < closing && isLockFieldContinuation(lines[i]) {
				i++
			}
			continue
		}
		fm = append(fm, lines[i])
		i++
	}
	return fm, insertAt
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
	if err := g.runCmd(fetchCtx, g.repoPath, "fetch", "origin", branch); err != nil {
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

// listLiveFolderFiles lists the direct *.md children of folder at head.
func (g *git) listLiveFolderFiles(ctx context.Context, head, folder string) ([]string, error) {
	tree := head
	if folder != "." && folder != "" {
		tree = head + ":" + folder
	}
	out, err := g.runCmdOutput(ctx, g.repoPath, "ls-tree", "--name-only", tree)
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
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		name := strings.TrimSpace(line)
		if name == "" || !strings.HasSuffix(name, ".md") {
			continue
		}
		names = append(names, name)
	}
	return names, nil
}

// liveLocksInFolder returns the lock fields of every direct *.md child of
// folder at head, keyed by path.
func (g *git) liveLocksInFolder(
	ctx context.Context,
	head, folder string,
) (map[string]LockFields, error) {
	names, err := g.listLiveFolderFiles(ctx, head, folder)
	if err != nil {
		return nil, err
	}
	locks := make(map[string]LockFields, len(names))
	for _, name := range names {
		filePath := name
		if folder != "." && folder != "" {
			filePath = folder + "/" + name
		}
		content, showErr := g.showFileAt(ctx, head, filePath)
		if showErr != nil {
			if errors.Is(showErr, ErrNotFound) {
				continue
			}
			return nil, showErr
		}
		fields, hasFM, parseErr := parseLockFields(content)
		if parseErr != nil {
			return nil, errors.Wrapf(ctx, parseErr, "parse lock fields of %s", filePath)
		}
		if hasFM {
			locks[filePath] = fields
		}
	}
	return locks, nil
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

// lockWithContextContended acquires g.mu unless ctx ends first and reports
// whether the lock was contended.
func (g *git) lockWithContextContended(ctx context.Context) (bool, error) {
	contended := false
	for {
		if g.mu.TryLock() {
			return contended, nil
		}
		contended = true
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-time.After(5 * time.Millisecond):
		}
	}
}

// TakeLock takes a lock on path by committing the five lock fields on the
// fetched remote head and pushing without force.
func (g *git) TakeLock(ctx context.Context, path string, request LockRequest) (LockResult, error) {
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
	contended, err := g.lockWithContextContended(ctx)
	if err != nil {
		return LockResult{}, errors.Wrap(ctx, err, "take lock repository lock")
	}
	defer g.mu.Unlock()
	if contended {
		slog.InfoContext(ctx, "lock re-check after merge", "path", path)
	}
	branch, err := g.servedBranch(ctx)
	if err != nil {
		return LockResult{}, err
	}
	return g.takeLockAttempts(ctx, branch, path, request)
}

// takeLockAttempts runs the bounded take attempt loop.
func (g *git) takeLockAttempts(
	ctx context.Context,
	branch, path string,
	request LockRequest,
) (LockResult, error) {
	now := g.now()
	for attempt := 1; attempt <= lockPushMaxAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return LockResult{}, errors.Wrap(ctx, err, "take lock cancelled")
		}
		result, retry, err := g.takeLockAttempt(ctx, branch, path, request, attempt, now)
		if err != nil {
			return LockResult{}, err
		}
		if !retry {
			return result, nil
		}
		if attempt < lockPushMaxAttempts {
			if err := sleepPushBackoff(ctx, attempt+1); err != nil {
				return LockResult{}, errors.Wrap(ctx, err, "take lock backoff cancelled")
			}
		}
	}
	g.recordLockOutcome(ctx, lockResultExhausted)
	return LockResult{}, errors.Wrap(ctx, ErrLockConflict, "lock attempts exhausted")
}

// takeLockAttempt performs one fetch-check-commit-push attempt. The boolean
// result reports whether the caller should retry with a fresh fetch.
func (g *git) takeLockAttempt(
	ctx context.Context,
	branch, path string,
	request LockRequest,
	attempt int,
	now time.Time,
) (LockResult, bool, error) {
	head, err := g.fetchServedBranch(ctx, branch)
	if err != nil {
		return LockResult{}, false, err
	}
	content, err := g.showFileAt(ctx, head, path)
	if err != nil {
		return LockResult{}, false, err
	}
	fields, hasFM, err := parseLockFields(content)
	if err != nil {
		return LockResult{}, false, errors.Wrap(ctx, err, "parse lock fields")
	}
	if !hasFM {
		return LockResult{}, false, errors.Wrap(
			ctx,
			ErrMissingFrontmatter,
			"task file has no frontmatter",
		)
	}
	result, proceed, err := g.checkTakeBlockers(ctx, head, path, fields, request, now)
	if err != nil || !proceed {
		return result, false, err
	}
	newContent, err := withLockFields(content, LockFields(request))
	if err != nil {
		return LockResult{}, false, errors.Wrap(ctx, err, "apply lock fields")
	}
	commit, err := g.commitOnHead(ctx, head, path, newContent, "git-rest: lock "+path)
	if err != nil {
		return LockResult{}, false, err
	}
	out, pushErr := g.pushLockCommit(ctx, branch, commit)
	if pushErr == nil {
		g.recordRemoteHead(commit)
		g.recordLockOutcome(ctx, lockResultWon)
		return LockResult{
			LockID:         request.LockID,
			LockValidUntil: request.LockValidUntil,
			HeadSHA:        commit,
		}, false, nil
	}
	return g.resolveTakePushFailure(ctx, branch, path, request, attempt, out, pushErr)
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
	for filePath, fields := range locks {
		if filePath == path {
			continue
		}
		if isLockLive(fields, now) && lockKeysIntersect(fields.LockKeys, request.LockKeys) {
			g.recordLockOutcome(ctx, lockResultHeld)
			return LockResult{}, false, &LockHeldError{
				LockID:         fields.LockID,
				LockValidUntil: fields.LockValidUntil,
				LockKeys:       fields.LockKeys,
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
	if err := g.lockWithContext(ctx); err != nil {
		return LockReleaseResult{}, errors.Wrap(ctx, err, "release lock repository lock")
	}
	defer g.mu.Unlock()
	branch, err := g.servedBranch(ctx)
	if err != nil {
		return LockReleaseResult{}, err
	}
	return g.releaseLockAttempts(ctx, branch, path, lockID)
}

// releaseLockAttempts runs the bounded release attempt loop.
func (g *git) releaseLockAttempts(
	ctx context.Context,
	branch, path, lockID string,
) (LockReleaseResult, error) {
	for attempt := 1; attempt <= lockPushMaxAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return LockReleaseResult{}, errors.Wrap(ctx, err, "release lock cancelled")
		}
		result, retry, err := g.releaseLockAttempt(ctx, branch, path, lockID, attempt)
		if err != nil {
			return LockReleaseResult{}, err
		}
		if !retry {
			return result, nil
		}
		if attempt < lockPushMaxAttempts {
			if err := sleepPushBackoff(ctx, attempt+1); err != nil {
				return LockReleaseResult{}, errors.Wrap(ctx, err, "release lock backoff cancelled")
			}
		}
	}
	return LockReleaseResult{}, errors.Wrap(ctx, ErrLockConflict, "release attempts exhausted")
}

// releaseLockAttempt performs one fetch-check-commit-push release attempt.
func (g *git) releaseLockAttempt(
	ctx context.Context,
	branch, path, lockID string,
	attempt int,
) (LockReleaseResult, bool, error) {
	head, err := g.fetchServedBranch(ctx, branch)
	if err != nil {
		return LockReleaseResult{}, false, err
	}
	content, err := g.showFileAt(ctx, head, path)
	if err != nil {
		return LockReleaseResult{}, false, err
	}
	fields, hasFM, err := parseLockFields(content)
	if err != nil {
		return LockReleaseResult{}, false, errors.Wrap(ctx, err, "parse lock fields")
	}
	if !hasFM || fields.LockID != lockID {
		return LockReleaseResult{}, false, errors.Wrap(
			ctx,
			ErrLockIDMismatch,
			"lock id mismatch",
		)
	}
	newContent, err := withoutLockFields(content)
	if err != nil {
		return LockReleaseResult{}, false, errors.Wrap(ctx, err, "remove lock fields")
	}
	commit, err := g.commitOnHead(ctx, head, path, newContent, "git-rest: release "+path)
	if err != nil {
		return LockReleaseResult{}, false, err
	}
	out, pushErr := g.pushLockCommit(ctx, branch, commit)
	if pushErr == nil {
		g.recordRemoteHead(commit)
		return LockReleaseResult{HeadSHA: commit}, false, nil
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

// resolveLostReleaseReply fetches the served branch and decides whether the
// release landed.
func (g *git) resolveLostReleaseReply(
	ctx context.Context,
	branch, path, lockID string,
) (LockReleaseResult, bool, error) {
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

// ReadLock fetches the served branch and returns the lock state of path at the
// fetched remote head.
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
	if err := g.lockWithContext(ctx); err != nil {
		return LockState{}, errors.Wrap(ctx, err, "read lock repository lock")
	}
	defer g.mu.Unlock()
	branch, err := g.servedBranch(ctx)
	if err != nil {
		return LockState{}, err
	}
	head, err := g.fetchServedBranch(ctx, branch)
	if err != nil {
		return LockState{}, err
	}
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
		HeadSHA:        head,
	}, nil
}
