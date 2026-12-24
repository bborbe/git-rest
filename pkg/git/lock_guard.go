// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package git

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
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

// lockFieldSignature returns a canonical JSON encoding of every top-level
// frontmatter entry whose key starts with "lock_" (including unknown lock_*
// keys) plus the YAML merge key "<<", which can introduce lock fields. Every
// key and value is JSON-quoted, so no value can forge the encoding of other
// fields; duplicate keys, merge keys and alias nodes are all encoded, and
// entries are sorted by their canonical encoding. A document with no
// frontmatter or with no such entry has an empty signature.
//
// When the frontmatter YAML does not parse, the raw frontmatter lines whose
// key starts with lock_ are encoded under a distinct "raw" form: none → empty
// (a broken page without lock fields stays writable); some → a signature that
// can never equal a parsed one, so raw lock fields can neither be planted,
// changed nor removed by an ordinary write.
func lockFieldSignature(content []byte) string {
	frontmatter, _, ok := splitFrontmatter(string(content))
	if !ok {
		return ""
	}
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(frontmatter), &doc); err != nil {
		lines := rawLockFieldLines(frontmatter)
		if len(lines) == 0 {
			return ""
		}
		return marshalSignature(map[string]any{"raw": lines})
	}
	if doc.Kind == 0 || len(doc.Content) == 0 {
		return ""
	}
	mapping := doc.Content[0]
	if mapping.Kind != yaml.MappingNode {
		return ""
	}
	entries := make([][]any, 0)
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		key := mapping.Content[i].Value
		if !strings.HasPrefix(key, "lock_") && key != "<<" {
			continue
		}
		entries = append(entries, []any{key, yamlNodeSignature(mapping.Content[i+1])})
	}
	if len(entries) == 0 {
		return ""
	}
	sort.Slice(entries, func(i, j int) bool {
		return marshalSignature(entries[i]) < marshalSignature(entries[j])
	})
	return marshalSignature(map[string]any{"fields": entries})
}

// rawLockFieldLines returns the raw frontmatter lines whose key (quoted or
// unquoted, indented or not) starts with lock_. Used only when the YAML does
// not parse.
func rawLockFieldLines(frontmatter string) []string {
	lines := make([]string, 0)
	for _, line := range strings.Split(frontmatter, "\n") {
		key, ok := rawFrontmatterKey(line)
		if !ok || !strings.HasPrefix(key, "lock_") {
			continue
		}
		lines = append(lines, strings.TrimRight(line, "\r"))
	}
	return lines
}

// rawFrontmatterKey extracts a line's key before the colon, accepting an
// indented or quoted key.
func rawFrontmatterKey(line string) (string, bool) {
	s := strings.TrimLeft(line, " \t")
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

// yamlNodeSignature renders one YAML value node as a JSON-encodable structure:
// scalars carry their tag and value, sequences keep their order, mappings keep
// their sorted key/value pairs (duplicates preserved), and alias nodes are
// resolved through their target.
func yamlNodeSignature(node *yaml.Node) any {
	switch node.Kind {
	case yaml.AliasNode:
		if node.Alias != nil {
			return yamlNodeSignature(node.Alias)
		}
		return []any{"a", nil}
	case yaml.ScalarNode:
		// Compare scalars by value only, never by resolved tag: the tag depends
		// on quoting (a quoted timestamp is !!str, an unquoted one is
		// !!timestamp), and another frontmatter writer re-quoting the same value
		// must not change the signature. The JSON encoding keeps the value
		// unambiguous, so a changed value still differs.
		return []any{"s", node.Value}
	case yaml.SequenceNode:
		items := make([]any, 0, len(node.Content))
		for _, item := range node.Content {
			items = append(items, yamlNodeSignature(item))
		}
		return []any{"q", items}
	case yaml.MappingNode:
		pairs := make([][]any, 0, len(node.Content)/2)
		for i := 0; i+1 < len(node.Content); i += 2 {
			pairs = append(
				pairs,
				[]any{node.Content[i].Value, yamlNodeSignature(node.Content[i+1])},
			)
		}
		sort.Slice(pairs, func(i, j int) bool {
			return marshalSignature(pairs[i]) < marshalSignature(pairs[j])
		})
		return []any{"m", pairs}
	default:
		return []any{"k", int(node.Kind), node.Value}
	}
}

// marshalSignature JSON-encodes a signature structure. The structure contains
// only strings, ints, slices and maps, so marshalling cannot fail.
func marshalSignature(v any) string {
	out, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	return string(out)
}
