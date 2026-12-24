// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package git

import (
	"bytes"
	"context"
	"log/slog"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bborbe/errors"
)

// lockIndex keeps an in-memory index of each live folder's task-file lock
// fields. Its own mutex guards the folder map; production callers hold the
// repository mutex.
type lockIndex struct {
	mu      sync.Mutex
	folders map[string]*folderLockIndex
}

// folderLockIndex is one live folder's checked head and stored locks. Only
// files carrying lock fields are stored, so memory is bounded by the number of
// locked task files.
type folderLockIndex struct {
	head                       string                // last checked fetched head SHA
	locks                      map[string]LockFields // repo-relative path -> lock fields
	lastSkipWarnHead           string                // last head that logged the skipped-pages warning
	lastUnreadableKeysWarnHead string                // last head that logged the unreadable-keys warning
}

// lockIndexDeps are the injectable dependencies of a lock index check, so tests
// can count reads and inject failures without a process-wide hook.
type lockIndexDeps struct {
	readFile     func(ctx context.Context, head, path string) ([]byte, error)
	readFiles    func(ctx context.Context, head string, paths []string) (map[string][]byte, error)
	listFolder   func(ctx context.Context, head, folder string) ([]string, error)
	changedPaths func(ctx context.Context, from, to string) ([]string, error)
	headUsable   func(ctx context.Context, oldHead, newHead string) bool
}

// indexedLockParse is the result of parsing one sibling page for the index.
type indexedLockParse struct {
	fields         LockFields
	hasLock        bool
	skipped        bool
	unreadableKeys bool
}

// newLockIndex returns an empty lock index.
func newLockIndex() *lockIndex {
	return &lockIndex{folders: make(map[string]*folderLockIndex)}
}

// lockIndexOrInit returns the git's lock index, creating it lazily when nil.
// Production callers hold g.mu, so no extra mutex guards the field.
func (g *git) lockIndexOrInit() *lockIndex {
	if g.lockIndex == nil {
		g.lockIndex = newLockIndex()
	}
	return g.lockIndex
}

// lockIndexDeps returns the production git-backed dependencies for the lock
// index.
func (g *git) lockIndexDeps() lockIndexDeps {
	return lockIndexDeps{
		readFile:     g.showFileAt,
		readFiles:    g.readFolderFiles,
		listFolder:   g.listLiveFolderFiles,
		changedPaths: g.lockIndexChangedPaths,
		headUsable:   g.lockIndexHeadUsable,
	}
}

// readFolderFiles reads every path at head through one `git cat-file --batch`
// subprocess and returns each present path's content. A path the batch reports
// as missing is omitted from the returned map; the caller treats an omitted
// path as ErrNotFound.
//
// A full read resolves every path to its object id first with one `git ls-tree`
// of the folder, because `git cat-file --batch` scans a tree linearly for each
// `<head>:<path>` request (quadratic over a 40,000-file folder). The single
// cat-file process is then fed the object ids in the order of paths.
//
// Memory: runCmdInput buffers the whole stdout, which for a live folder of
// small task pages stays small (about 40,496 files of a few hundred bytes
// each); every returned value is a subslice of that one buffer, so the contents
// are not copied a second time.
func (g *git) readFolderFiles(
	ctx context.Context,
	head string,
	paths []string,
) (map[string][]byte, error) {
	if len(paths) == 0 {
		return map[string][]byte{}, nil
	}
	objectNames, presentPaths, err := g.folderObjectNames(ctx, head, paths)
	if err != nil {
		return nil, err
	}
	if len(objectNames) == 0 {
		return map[string][]byte{}, nil
	}
	var input bytes.Buffer
	for _, name := range objectNames {
		_, _ = input.WriteString(name)
		_ = input.WriteByte('\n')
	}
	out, err := g.runCmdInput(ctx, g.repoPath, input.Bytes(), "cat-file", "--batch")
	if err != nil {
		return nil, errors.Wrapf(ctx, err, "cat-file batch %d files at %s", len(paths), head)
	}
	return parseCatFileBatch(ctx, presentPaths, out)
}

// folderObjectNames resolves each path to an object name for cat-file. When
// all paths are direct children of one folder (the production shape), one
// `git ls-tree` of that folder supplies the object ids; a path absent from the
// listing is omitted as missing. For paths spread across folders it falls back
// to the `<head>:<path>` object names showFileAt uses.
func (g *git) folderObjectNames(
	ctx context.Context,
	head string,
	paths []string,
) ([]string, []string, error) {
	folder, shared := folderOfPaths(paths)
	if !shared {
		return pathObjectNames(head, paths), paths, nil
	}
	treeSpec := head
	if folder != "." && folder != "" {
		treeSpec = head + ":" + folder
	}
	out, err := g.runCmdOutput(ctx, g.repoPath, "ls-tree", "-z", treeSpec)
	if err != nil {
		return nil, nil, errors.Wrapf(
			ctx,
			err,
			"list folder %s at %s for batch read",
			folder,
			head,
		)
	}
	oids := parseLsTreeOIDs(out)
	names := make([]string, 0, len(paths))
	present := make([]string, 0, len(paths))
	for _, filePath := range paths {
		name := filePath
		if folder != "." && folder != "" {
			name = strings.TrimPrefix(filePath, folder+"/")
		}
		oid, ok := oids[name]
		if !ok {
			continue
		}
		names = append(names, oid)
		present = append(present, filePath)
	}
	return names, present, nil
}

// pathObjectNames returns the `<head>:<path>` object names showFileAt uses.
func pathObjectNames(head string, paths []string) []string {
	names := make([]string, len(paths))
	for i, filePath := range paths {
		names[i] = head + ":" + filePath
	}
	return names
}

// folderOfPaths reports whether paths are all direct children of one folder
// and returns that folder ("." for the repository root).
func folderOfPaths(paths []string) (string, bool) {
	if len(paths) == 0 {
		return ".", true
	}
	folder := filepath.Dir(paths[0])
	for _, filePath := range paths[1:] {
		if filepath.Dir(filePath) != folder {
			return "", false
		}
	}
	return folder, true
}

// parseLsTreeOIDs parses `git ls-tree -z` output into a name->object-id map.
func parseLsTreeOIDs(out []byte) map[string]string {
	oids := make(map[string]string)
	for _, entry := range bytes.Split(out, []byte{0}) {
		if len(entry) == 0 {
			continue
		}
		meta, name, found := strings.Cut(string(entry), "\t")
		if !found {
			continue
		}
		fields := strings.Fields(meta)
		if len(fields) != 3 {
			continue
		}
		oids[name] = fields[2]
	}
	return oids
}

// parseCatFileBatch parses the stdout of `git cat-file --batch` for paths
// requested in the same order. Each response is either "<oid> <type> <size>\n"
// followed by size bytes and one newline, or "<name> missing\n".
func parseCatFileBatch(
	ctx context.Context,
	paths []string,
	out []byte,
) (map[string][]byte, error) {
	contents := make(map[string][]byte, len(paths))
	pos := 0
	for _, filePath := range paths {
		newline := bytes.IndexByte(out[pos:], '\n')
		if newline < 0 {
			return nil, errors.Errorf(ctx, "cat-file batch: missing header for %s", filePath)
		}
		header := string(out[pos : pos+newline])
		pos += newline + 1
		if strings.HasSuffix(header, " missing") {
			continue
		}
		fields := strings.Fields(header)
		if len(fields) != 3 {
			return nil, errors.Errorf(
				ctx,
				"cat-file batch: malformed header %q for %s",
				header,
				filePath,
			)
		}
		if fields[1] != "blob" {
			return nil, errors.Errorf(
				ctx,
				"cat-file batch: object for %s is %s, not blob",
				filePath,
				fields[1],
			)
		}
		size, convErr := strconv.Atoi(fields[2])
		if convErr != nil {
			return nil, errors.Wrapf(
				ctx,
				convErr,
				"cat-file batch: malformed size in %q for %s",
				header,
				filePath,
			)
		}
		if size < 0 || size >= len(out)-pos || out[pos+size] != '\n' {
			return nil, errors.Errorf(ctx, "cat-file batch: short read for %s", filePath)
		}
		contents[filePath] = out[pos : pos+size]
		pos += size + 1
	}
	return contents, nil
}

// lockIndexChangedPaths lists the repo-relative paths changed between two
// commits. -z avoids C-quoting non-ASCII names and --no-renames lists both
// sides of a move.
func (g *git) lockIndexChangedPaths(
	ctx context.Context,
	from, to string,
) ([]string, error) {
	out, err := g.runCmdOutput(
		ctx,
		g.repoPath,
		"diff",
		"--name-only",
		"--no-renames",
		"-z",
		from,
		to,
	)
	if err != nil {
		return nil, errors.Wrapf(ctx, ErrLockUnavailable, "diff %s %s: %v", from, to, err)
	}
	parts := strings.Split(string(out), "\x00")
	paths := make([]string, 0, len(parts))
	for _, part := range parts {
		if part != "" {
			paths = append(paths, part)
		}
	}
	return paths, nil
}

// lockIndexHeadUsable reports whether oldHead is a commit in the object store
// and an ancestor of newHead. Any failure returns false.
func (g *git) lockIndexHeadUsable(
	ctx context.Context,
	oldHead, newHead string,
) bool {
	if oldHead == "" {
		return false
	}
	if _, err := g.runCmdOutput(ctx, g.repoPath, "cat-file", "-e", oldHead+"^{commit}"); err != nil {
		return false
	}
	if _, err := g.runCmdOutput(
		ctx,
		g.repoPath,
		"merge-base",
		"--is-ancestor",
		oldHead,
		newHead,
	); err != nil {
		return false
	}
	return true
}

// check returns the folder's path->lock-fields map at fetchedHead. It does a
// full read on the first check or when the previously checked head is gone or
// not an ancestor of fetchedHead, and an incremental read otherwise.
func (idx *lockIndex) check(
	ctx context.Context,
	deps lockIndexDeps,
	fetchedHead, folder string,
) (map[string]LockFields, error) {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	entry := idx.folders[folder]
	if entry == nil || entry.head == "" || !deps.headUsable(ctx, entry.head, fetchedHead) {
		return idx.fullRead(ctx, deps, fetchedHead, folder)
	}
	return idx.incrementalRead(ctx, deps, fetchedHead, folder, entry)
}

// fullRead rebuilds the folder's lock map from every direct *.md child at
// fetchedHead, listing the folder once and reading all paths in one batch. On
// any error the previous entry is left untouched.
func (idx *lockIndex) fullRead(
	ctx context.Context,
	deps lockIndexDeps,
	fetchedHead, folder string,
) (map[string]LockFields, error) {
	start := time.Now()
	paths, err := deps.listFolder(ctx, fetchedHead, folder)
	if err != nil {
		return nil, errors.Wrap(ctx, err, "lock index list folder")
	}
	contents, err := deps.readFiles(ctx, fetchedHead, paths)
	if err != nil {
		return nil, errors.Wrap(ctx, err, "lock index read folder")
	}
	newLocks, skipped, unreadableKeysPaths := parseFolderContents(paths, contents)
	elapsed := time.Since(start)
	entry := idx.folders[folder]
	if entry == nil {
		entry = &folderLockIndex{}
		idx.folders[folder] = entry
	}
	entry.locks = newLocks
	entry.head = fetchedHead
	slog.InfoContext(
		ctx,
		"git-rest: lock index rebuilt",
		"folder",
		folder,
		"files",
		len(paths),
		"head",
		fetchedHead,
		"duration",
		elapsed.String(),
	)
	warnIndexSkippedPages(ctx, entry, fetchedHead, folder, skipped)
	for _, filePath := range unreadableKeysPaths {
		warnIndexUnreadableKeys(ctx, entry, fetchedHead, filePath)
	}
	return copyLockMap(newLocks), nil
}

// parseFolderContents parses every present path's content for the index.
// Paths absent from contents (a missing object) are skipped.
func parseFolderContents(
	paths []string,
	contents map[string][]byte,
) (map[string]LockFields, int, []string) {
	newLocks := make(map[string]LockFields)
	skipped := 0
	var unreadableKeysPaths []string
	for _, filePath := range paths {
		content, ok := contents[filePath]
		if !ok {
			continue
		}
		parsed := parseIndexedLock(content)
		if parsed.skipped {
			skipped++
			continue
		}
		if parsed.unreadableKeys {
			unreadableKeysPaths = append(unreadableKeysPaths, filePath)
		}
		if parsed.hasLock {
			newLocks[filePath] = parsed.fields
		}
	}
	return newLocks, skipped, unreadableKeysPaths
}

// incrementalRead updates the folder's lock map from the direct *.md children
// changed between the last checked head and fetchedHead. Files changed outside
// the folder are never read.
func (idx *lockIndex) incrementalRead(
	ctx context.Context,
	deps lockIndexDeps,
	fetchedHead, folder string,
	entry *folderLockIndex,
) (map[string]LockFields, error) {
	changed, err := deps.changedPaths(ctx, entry.head, fetchedHead)
	if err != nil {
		return nil, errors.Wrap(ctx, err, "lock index changed paths")
	}
	updates := make(map[string]LockFields)
	deletes := make(map[string]struct{})
	skipped := 0
	var unreadableKeysPaths []string
	for _, filePath := range changed {
		if !isDirectMDChild(filePath, folder) {
			continue
		}
		content, readErr := deps.readFile(ctx, fetchedHead, filePath)
		if readErr != nil {
			if errors.Is(readErr, ErrNotFound) {
				deletes[filePath] = struct{}{}
				continue
			}
			return nil, errors.Wrapf(ctx, readErr, "lock index read %s", filePath)
		}
		parsed := parseIndexedLock(content)
		if parsed.skipped {
			skipped++
			deletes[filePath] = struct{}{}
			continue
		}
		if parsed.unreadableKeys {
			unreadableKeysPaths = append(unreadableKeysPaths, filePath)
		}
		if parsed.hasLock {
			updates[filePath] = parsed.fields
			continue
		}
		deletes[filePath] = struct{}{}
	}
	if entry.locks == nil {
		entry.locks = make(map[string]LockFields)
	}
	for filePath := range deletes {
		delete(entry.locks, filePath)
	}
	for filePath, fields := range updates {
		entry.locks[filePath] = fields
	}
	entry.head = fetchedHead
	warnIndexSkippedPages(ctx, entry, fetchedHead, folder, skipped)
	for _, filePath := range unreadableKeysPaths {
		warnIndexUnreadableKeys(ctx, entry, fetchedHead, filePath)
	}
	return copyLockMap(entry.locks), nil
}

// parseIndexedLock parses one sibling page for the index. A sibling whose
// frontmatter YAML does not parse is never an error: pages without a lock_id
// line are skipped, while a page with a lock_id line is stored as a lenient
// (fail-closed) lock.
func parseIndexedLock(content []byte) indexedLockParse {
	fields, hasFM, err := parseLockFields(content)
	if err == nil {
		if !hasFM || !lockFieldsPresent(fields) {
			return indexedLockParse{}
		}
		return indexedLockParse{fields: fields, hasLock: true}
	}
	lenientFields, lenientHasFM, hasLockIDLine := parseLockFieldsLenient(content)
	if !lenientHasFM || !hasLockIDLine {
		return indexedLockParse{skipped: lenientHasFM}
	}
	lenientFields.lenient = true
	return indexedLockParse{
		fields:         lenientFields,
		hasLock:        true,
		unreadableKeys: len(lenientFields.LockKeys) == 0,
	}
}

// lockFieldsPresent reports whether fields carry any lock field (status and
// phase alone do not make a file a lock holder).
func lockFieldsPresent(fields LockFields) bool {
	if fields.lenient {
		return true
	}
	return fields.LockCluster != "" ||
		fields.LockJob != "" ||
		fields.LockID != "" ||
		fields.LockValidUntil != "" ||
		len(fields.LockKeys) > 0
}

// isDirectMDChild reports whether path is a direct *.md child of folder. For a
// root folder ("." or "") it accepts paths with no slash.
func isDirectMDChild(filePath, folder string) bool {
	if !strings.HasSuffix(filePath, ".md") {
		return false
	}
	if folder == "." || folder == "" {
		return !strings.Contains(filePath, "/")
	}
	return filepath.Dir(filePath) == folder
}

// copyLockMap returns a shallow copy of src.
func copyLockMap(src map[string]LockFields) map[string]LockFields {
	dst := make(map[string]LockFields, len(src))
	for filePath, fields := range src {
		dst[filePath] = fields
	}
	return dst
}

// warnIndexSkippedPages logs one warning per (head, folder) for unreadable
// sibling pages that carry no lock fields.
func warnIndexSkippedPages(
	ctx context.Context,
	entry *folderLockIndex,
	head, folder string,
	count int,
) {
	if count == 0 || entry.lastSkipWarnHead == head {
		return
	}
	entry.lastSkipWarnHead = head
	slog.WarnContext(
		ctx,
		"git-rest: unreadable task pages without lock fields skipped",
		"folder",
		folder,
		"head",
		head,
		"count",
		count,
	)
}

// warnIndexUnreadableKeys logs one warning per (head, folder) for a sibling
// page whose lock_id line is present but whose lock_keys could not be read.
func warnIndexUnreadableKeys(
	ctx context.Context,
	entry *folderLockIndex,
	head, filePath string,
) {
	if entry.lastUnreadableKeysWarnHead == head {
		return
	}
	entry.lastUnreadableKeysWarnHead = head
	slog.WarnContext(
		ctx,
		"git-rest: sibling page with unreadable lock keys blocks only itself",
		"path",
		filePath,
	)
}
