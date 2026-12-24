// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package git

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/bborbe/errors"
	"gopkg.in/yaml.v3"
)

// guardLockFields runs the ordinary-write lock-field guard when the lock path
// is enabled. It returns a wrapped ErrLockFieldsReadonly when the write would
// change a lock_* field relative to both disk and remote.
func (g *git) guardLockFields(
	ctx context.Context,
	path string,
	incoming []byte,
	fileExists bool,
) error {
	if !g.lockEnabled {
		return nil
	}
	if err := g.checkLockFieldsUnchanged(ctx, path, incoming, fileExists); err != nil {
		return errors.Wrap(ctx, err, "lock fields readonly")
	}
	return nil
}

// checkLockFieldsUnchanged refuses an ordinary write that would set, change or
// remove a lock_* frontmatter field relative to both the file on disk and the
// last fetched remote head's copy. A write whose lock_* fields equal either is
// accepted, which covers the two lag windows after a take and after a release.
func (g *git) checkLockFieldsUnchanged(
	ctx context.Context,
	path string,
	incoming []byte,
	fileExists bool,
) error {
	incomingSig := lockFieldSignature(incoming)
	if diskSig, ok := g.diskTaskFileLockSignature(ctx, path, fileExists); ok &&
		incomingSig == diskSig {
		return nil
	}
	if remoteSig, ok := g.remoteTaskFileLockSignature(ctx, path); ok &&
		incomingSig == remoteSig {
		return nil
	}
	return errors.Wrapf(ctx, ErrLockFieldsReadonly, "lock fields changed on %s", path)
}

// diskTaskFileLockSignature returns the canonical lock-field signature of the
// working-tree copy of path and whether that signature is known. A missing
// file is a known empty signature (ok true); an unreadable file is unknown
// (ok false, logged WARN), so a caller cannot mistake it for "no lock fields".
func (g *git) diskTaskFileLockSignature(
	ctx context.Context,
	path string,
	fileExists bool,
) (string, bool) {
	if !fileExists {
		return "", true
	}
	data, err := os.ReadFile(filepath.Join(g.repoPath, path))
	if err != nil {
		if os.IsNotExist(err) {
			return "", true
		}
		slog.WarnContext(
			ctx,
			"git-rest: read disk task file for lock guard failed",
			"path",
			path,
			"error",
			err.Error(),
		)
		return "", false
	}
	return lockFieldSignature(data), true
}

// remoteTaskFileLockSignature returns the canonical lock-field signature of
// the task file at the last known remote head and whether that signature is
// known. A file absent at that head is unknown (ok false): the known head may
// be stale — older than the page's creation — so "absent at the head" must not
// be read as "no lock fields" while the disk copy carries some. An unknown
// remote head or a read failure is unknown too (ok false, logged WARN).
func (g *git) remoteTaskFileLockSignature(
	ctx context.Context,
	path string,
) (string, bool) {
	head, err := g.lastKnownRemoteHead(ctx)
	if err != nil {
		return "", false
	}
	content, err := g.showFileAt(ctx, head, path)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return "", false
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
		return "", false
	}
	return lockFieldSignature(content), true
}

// lockFieldSignature returns a canonical representation of every top-level
// frontmatter key whose name starts with "lock_", including unknown lock_*
// keys. Keys are sorted; scalar values compare as strings and sequence values
// compare in order. A document with no frontmatter or unparseable YAML has an
// empty signature.
func lockFieldSignature(content []byte) string {
	frontmatter, _, ok := splitFrontmatter(string(content))
	if !ok {
		return ""
	}
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(frontmatter), &doc); err != nil {
		slog.Warn("git-rest: lock field signature parse failed", "error", err.Error())
		return ""
	}
	if doc.Kind == 0 || len(doc.Content) == 0 {
		return ""
	}
	mapping := doc.Content[0]
	if mapping.Kind != yaml.MappingNode {
		return ""
	}
	entries := make([]string, 0)
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		key := mapping.Content[i].Value
		if !strings.HasPrefix(key, "lock_") {
			continue
		}
		entries = append(entries, key+"="+yamlNodeSignature(mapping.Content[i+1]))
	}
	sort.Strings(entries)
	return strings.Join(entries, "\n")
}

// yamlNodeSignature renders one YAML value node canonically: scalars by their
// string value, sequences in order, and any other node by kind.
func yamlNodeSignature(node *yaml.Node) string {
	switch node.Kind {
	case yaml.ScalarNode:
		return "s:" + node.Value
	case yaml.SequenceNode:
		parts := make([]string, 0, len(node.Content))
		for _, item := range node.Content {
			parts = append(parts, yamlNodeSignature(item))
		}
		return "q:[" + strings.Join(parts, ",") + "]"
	case yaml.MappingNode:
		parts := make([]string, 0, len(node.Content)/2)
		for i := 0; i+1 < len(node.Content); i += 2 {
			parts = append(
				parts,
				node.Content[i].Value+"="+yamlNodeSignature(node.Content[i+1]),
			)
		}
		sort.Strings(parts)
		return "m:{" + strings.Join(parts, ",") + "}"
	default:
		return "k:" + strconv.Itoa(int(node.Kind)) + ":" + node.Value
	}
}
