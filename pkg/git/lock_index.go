// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package git

import (
	"bytes"
	"context"
	"log/slog"
	"path"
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
	now          func() time.Time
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
		now:          func() time.Time { return time.Time(g.currentDateTimeGetter.Now()) },
	}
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
// fetchedHead. It lists the folder once and reads all paths through one batch
// process. On any error the previous entry is left untouched.
func (idx *lockIndex) fullRead(
	ctx context.Context,
	deps lockIndexDeps,
	fetchedHead, folder string,
) (map[string]LockFields, error) {
	start := deps.now()
	paths, err := deps.listFolder(ctx, fetchedHead, folder)
	if err != nil {
		return nil, errors.Wrap(ctx, err, "lock index list folder")
	}
	contents, err := deps.readFiles(ctx, fetchedHead, paths)
	if err != nil {
		return nil, errors.Wrap(ctx, err, "lock index read folder files")
	}
	newLocks, skipped, unreadableKeysPaths := indexFolderContents(paths, contents)
	entry := idx.folders[folder]
	if entry == nil {
		entry = &folderLockIndex{}
		idx.folders[folder] = entry
	}
	entry.locks = newLocks
	entry.head = fetchedHead
	elapsed := deps.now().Sub(start)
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

// indexFolderContents parses the present files in paths into lock fields.
// Absent paths (omitted from contents, the batch equivalent of ErrNotFound)
// are skipped. It returns the lock map and the skipped and unreadable-keys
// paths needed for the warnings.
func indexFolderContents(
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

// readFolderFiles reads every path at head through one `git cat-file --batch`
// process. Object ids are resolved once via ls-tree because git resolves a
// `<head>:<path>` object name by scanning the folder tree linearly, which is
// quadratic for a folder holding tens of thousands of files. A path absent
// from the folder listing is omitted from the result, matching ErrNotFound.
// runCmdInput buffers the whole stdout, which is bounded by the folder's
// small task pages (about 40,000 small files in one folder); the returned
// content slices that same buffer, so no second full copy is held.
func (g *git) readFolderFiles(
	ctx context.Context,
	head string,
	paths []string,
) (map[string][]byte, error) {
	if len(paths) == 0 {
		return map[string][]byte{}, nil
	}
	oids, err := g.resolveFolderBlobOIDs(ctx, head, paths)
	if err != nil {
		return nil, errors.Wrap(ctx, err, "resolve folder file oids")
	}
	presentPaths := make([]string, 0, len(paths))
	var request bytes.Buffer
	for _, filePath := range paths {
		oid, ok := oids[filePath]
		if !ok {
			continue
		}
		presentPaths = append(presentPaths, filePath)
		request.WriteString(oid)
		request.WriteByte('\n')
	}
	if len(presentPaths) == 0 {
		return map[string][]byte{}, nil
	}
	out, err := g.runCmdInput(
		ctx,
		g.repoPath,
		request.Bytes(),
		"cat-file",
		"--batch",
	)
	if err != nil {
		return nil, errors.Wrap(ctx, err, "cat-file batch read folder files")
	}
	return parseCatFileBatchOutput(ctx, head, presentPaths, out)
}

// resolveFolderBlobOIDs maps each path to its tree entry object id by listing
// each distinct parent directory once with ls-tree.
func (g *git) resolveFolderBlobOIDs(
	ctx context.Context,
	head string,
	paths []string,
) (map[string]string, error) {
	byDir := make(map[string][]string)
	dirs := make([]string, 0, 1)
	for _, filePath := range paths {
		dir := path.Dir(filePath)
		if dir == "." {
			dir = ""
		}
		if _, ok := byDir[dir]; !ok {
			dirs = append(dirs, dir)
		}
		byDir[dir] = append(byDir[dir], filePath)
	}
	oids := make(map[string]string, len(paths))
	for _, dir := range dirs {
		tree := head
		if dir != "" {
			tree = head + ":" + dir
		}
		out, err := g.runCmdOutput(ctx, g.repoPath, "ls-tree", "-z", tree)
		if err != nil {
			return nil, errors.Wrapf(
				ctx,
				ErrLockUnavailable,
				"list folder tree %q at %s: %v",
				dir,
				head,
				err,
			)
		}
		entries := parseLsTreeOIDs(out)
		for _, filePath := range byDir[dir] {
			base := filePath
			if dir != "" {
				base = strings.TrimPrefix(filePath, dir+"/")
			}
			if oid, ok := entries[base]; ok {
				oids[filePath] = oid
			}
		}
	}
	return oids, nil
}

// parseLsTreeOIDs parses `git ls-tree -z` output into name -> object id.
func parseLsTreeOIDs(out []byte) map[string]string {
	entries := make(map[string]string)
	for _, record := range bytes.Split(out, []byte{0}) {
		if len(record) == 0 {
			continue
		}
		meta, name, ok := bytes.Cut(record, []byte{'\t'})
		if !ok {
			continue
		}
		fields := bytes.Fields(meta)
		if len(fields) < 3 || string(fields[1]) != "blob" {
			continue
		}
		entries[string(name)] = string(fields[2])
	}
	return entries
}

// parseCatFileBatchOutput parses the responses to paths in request order. Each
// response is `<oid> <type> <size>\n<size bytes>\n` or `<object> missing\n`.
func parseCatFileBatchOutput(
	ctx context.Context,
	head string,
	paths []string,
	out []byte,
) (map[string][]byte, error) {
	files := make(map[string][]byte, len(paths))
	rest := out
	for _, filePath := range paths {
		header, after, ok := cutBatchLine(rest)
		if !ok {
			return nil, errors.Wrapf(
				ctx,
				ErrLockUnavailable,
				"cat-file batch %s at %s: missing response header",
				filePath,
				head,
			)
		}
		rest = after
		if strings.HasSuffix(header, " missing") {
			continue
		}
		size, parseErr := parseBatchBlobHeader(ctx, header)
		if parseErr != nil {
			return nil, errors.Wrapf(
				ctx,
				ErrLockUnavailable,
				"cat-file batch %s at %s: %v",
				filePath,
				head,
				parseErr,
			)
		}
		if len(rest) < size+1 {
			return nil, errors.Wrapf(
				ctx,
				ErrLockUnavailable,
				"cat-file batch %s at %s: short read: got %d bytes, want %d",
				filePath,
				head,
				len(rest),
				size+1,
			)
		}
		if rest[size] != '\n' {
			return nil, errors.Wrapf(
				ctx,
				ErrLockUnavailable,
				"cat-file batch %s at %s: malformed content terminator",
				filePath,
				head,
			)
		}
		files[filePath] = rest[:size]
		rest = rest[size+1:]
	}
	return files, nil
}

// cutBatchLine splits the first newline-terminated line off data.
func cutBatchLine(data []byte) (string, []byte, bool) {
	idx := bytes.IndexByte(data, '\n')
	if idx < 0 {
		return "", nil, false
	}
	return string(data[:idx]), data[idx+1:], true
}

// parseBatchBlobHeader parses `<oid> <type> <size>` and reports an error for
// any malformed header or non-blob type.
func parseBatchBlobHeader(ctx context.Context, header string) (int, error) {
	fields := strings.Fields(header)
	if len(fields) != 3 || fields[0] == "" {
		return 0, errors.Errorf(ctx, "malformed response header %q", header)
	}
	if fields[1] != "blob" {
		return 0, errors.Errorf(ctx, "object type %q is not blob", fields[1])
	}
	size, err := strconv.Atoi(fields[2])
	if err != nil || size < 0 {
		return 0, errors.Errorf(ctx, "invalid content size %q", fields[2])
	}
	return size, nil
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
