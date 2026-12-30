// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package git

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"time"
)

const (
	// staleLockCopyTTL bounds how long a pre-merge working-tree copy is kept
	// after a pull merge or fast-forward that changed only its lock fields. A
	// write that read the working tree before the merge waits on the repository
	// mutex only until the merge's local work finishes, so one minute is far
	// longer than the wait it must cover and short enough that an old read
	// cannot be accepted much later.
	staleLockCopyTTL = time.Minute
	// staleLockCopyMaxEntries bounds how many paths the cache keeps at once;
	// when full the entry that expires first is evicted.
	staleLockCopyMaxEntries = 256
)

// staleLockCopyEntry is one path's working-tree copy from before a merge or
// fast-forward that changed only its lock fields, and the instant it expires.
type staleLockCopyEntry struct {
	content   []byte
	expiresAt time.Time
}

// staleLockCopyCache keeps the pre-merge working-tree copies of the paths whose
// lock fields a pull merge or fast-forward changed. A write whose read predates
// the merge is accepted against this copy and rewritten to carry the remote
// head's lock fields, the same carry the stale-disk rule applies. The cache is
// bounded in time (ttl) and number (maxEntries).
type staleLockCopyCache struct {
	mu         sync.Mutex
	entries    map[string]staleLockCopyEntry
	ttl        time.Duration
	maxEntries int
}

func newStaleLockCopyCache() *staleLockCopyCache {
	return &staleLockCopyCache{
		entries:    map[string]staleLockCopyEntry{},
		ttl:        staleLockCopyTTL,
		maxEntries: staleLockCopyMaxEntries,
	}
}

// remember stores content as the pre-merge copy of path until now+ttl. When
// the cache is full and path is not already present, the entry that expires
// first is evicted.
func (c *staleLockCopyCache) remember(path string, content []byte, now time.Time) {
	if c == nil || path == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.dropExpiredLocked(now)
	if _, exists := c.entries[path]; !exists && len(c.entries) >= c.maxEntries {
		c.evictEarliestLocked()
	}
	c.entries[path] = staleLockCopyEntry{
		content:   append([]byte(nil), content...),
		expiresAt: now.Add(c.ttl),
	}
}

// lookup returns path's unexpired pre-merge copy. An expired entry is dropped
// and reported as absent.
func (c *staleLockCopyCache) lookup(path string, now time.Time) ([]byte, bool) {
	if c == nil {
		return nil, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[path]
	if !ok {
		return nil, false
	}
	if !now.Before(entry.expiresAt) {
		delete(c.entries, path)
		return nil, false
	}
	return entry.content, true
}

// dropExpiredLocked removes every entry whose expiry has passed.
func (c *staleLockCopyCache) dropExpiredLocked(now time.Time) {
	for path, entry := range c.entries {
		if !now.Before(entry.expiresAt) {
			delete(c.entries, path)
		}
	}
}

// evictEarliestLocked removes the entry with the earliest expiry.
func (c *staleLockCopyCache) evictEarliestLocked() {
	earliestPath := ""
	var earliest time.Time
	for path, entry := range c.entries {
		if earliestPath == "" || entry.expiresAt.Before(earliest) {
			earliestPath = path
			earliest = entry.expiresAt
		}
	}
	if earliestPath != "" {
		delete(c.entries, earliestPath)
	}
}

// recordLockOnlyAdvance records the pre-advance working-tree copy of every path
// that oldHead..HEAD changed only in its lock fields, so a write whose read
// predates a pull merge or fast-forward is still accepted and carries the
// remote head's lock fields. A merge that changed any other field or the body
// records nothing, so a stale write against that path is still refused.
func (g *git) recordLockOnlyAdvance(ctx context.Context, oldHead string) {
	if !g.lockEnabled || oldHead == "" || g.staleLockCopies == nil {
		return
	}
	newHead := g.headCommitSHA(ctx)
	if newHead == "" || newHead == oldHead {
		return
	}
	out, err := g.runCmdOutput(
		ctx, g.repoPath, "diff", "--name-only", "-z", oldHead, newHead,
	)
	if err != nil {
		slog.WarnContext(
			ctx,
			"git-rest: list lock-advance paths for stale-copy cache failed",
			"old_head",
			oldHead,
			"new_head",
			newHead,
			"error",
			err.Error(),
		)
		return
	}
	now := time.Time(g.currentDateTimeGetter.Now())
	for _, path := range splitNULPaths(string(out)) {
		g.recordLockOnlyPath(ctx, path, oldHead, newHead, now)
	}
}

// recordLockOnlyPath remembers path's pre-advance copy when the advance changed
// only its lock fields.
func (g *git) recordLockOnlyPath(
	ctx context.Context,
	path string,
	oldHead string,
	newHead string,
	now time.Time,
) {
	pre, err := g.showFileAt(ctx, oldHead, path)
	if err != nil {
		return
	}
	post, err := g.showFileAt(ctx, newHead, path)
	if err != nil {
		return
	}
	if !lockFieldsChangedOnly(pre, post) {
		return
	}
	g.staleLockCopies.remember(path, pre, now)
}

// headCommitSHA returns the current HEAD commit, or "" when it cannot be read.
func (g *git) headCommitSHA(ctx context.Context) string {
	out, err := g.runCmdOutput(ctx, g.repoPath, "rev-parse", "HEAD")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// firstParentSHA returns HEAD's first parent commit, or "" when HEAD has none
// or cannot be read. After a merge commit it is the local branch head from
// before the merge.
func (g *git) firstParentSHA(ctx context.Context) string {
	out, err := g.runCmdOutput(ctx, g.repoPath, "rev-parse", "HEAD^1")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}
