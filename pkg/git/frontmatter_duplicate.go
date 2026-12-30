// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package git

import (
	"strings"

	"gopkg.in/yaml.v3"
)

// keyBlock is one top-level frontmatter key entry: its key line plus any
// continuation lines up to the next top-level key or the closing delimiter.
type keyBlock struct {
	key   string
	start int // line index of the key line within the full document
	end   int // inclusive line index of the block's last line
}

// frontmatterTopKey returns the key of a top-level frontmatter key line.
// Indented lines, comments, list items and collection closers are not keys.
func frontmatterTopKey(line string) (string, bool) {
	lineNoCR := strings.TrimSuffix(line, "\r")
	if !isTopLevelKeyLine(lineNoCR) {
		return "", false
	}
	key, _, ok := frontmatterKeyLine(lineNoCR)
	if !ok {
		return "", false
	}
	return key, true
}

// frontmatterKeyBlocks returns every top-level key block in lines. ok is false
// when lines has no frontmatter block. A block starts at its key line and runs
// through the line before the next top-level key (or the closing delimiter),
// so block scalars and nested mappings stay attached to their key.
func frontmatterKeyBlocks(lines []string) ([]keyBlock, bool) {
	closeIndex, ok := frontmatterBounds(lines)
	if !ok {
		return nil, false
	}
	type keyStart struct {
		index int
		key   string
	}
	starts := make([]keyStart, 0)
	for i := 1; i < closeIndex; i++ {
		if key, isKey := frontmatterTopKey(lines[i]); isKey {
			starts = append(starts, keyStart{index: i, key: key})
		}
	}
	blocks := make([]keyBlock, 0, len(starts))
	for i, start := range starts {
		end := closeIndex - 1
		if i+1 < len(starts) {
			end = starts[i+1].index - 1
		}
		blocks = append(blocks, keyBlock{key: start.key, start: start.index, end: end})
	}
	return blocks, true
}

// duplicateFrontmatterKeys returns the top-level frontmatter keys that appear
// more than once in content, in first-seen order. It returns nil when content
// has no frontmatter block or no duplicated key.
func duplicateFrontmatterKeys(content string) []string {
	lines := strings.Split(content, "\n")
	blocks, ok := frontmatterKeyBlocks(lines)
	if !ok {
		return nil
	}
	counts := make(map[string]int, len(blocks))
	order := make([]string, 0, len(blocks))
	for _, block := range blocks {
		if counts[block.key] == 0 {
			order = append(order, block.key)
		}
		counts[block.key]++
	}
	var duplicates []string
	for _, key := range order {
		if counts[key] > 1 {
			duplicates = append(duplicates, key)
		}
	}
	return duplicates
}

// frontmatterParses reports whether content's frontmatter unmarshals into a
// YAML mapping. yaml.v3 rejects duplicate mapping keys, so this also proves
// the collapse left no duplicate top-level key behind.
func frontmatterParses(content string) bool {
	frontmatter, _, ok := splitFrontmatter(content)
	if !ok {
		return false
	}
	parsed := map[string]interface{}{}
	return yaml.Unmarshal([]byte(frontmatter), &parsed) == nil
}

// collapseDuplicateFrontmatterKeys collapses every duplicated top-level
// frontmatter key in merged to the newer merge-parent side's value. newer is
// ours when newerTheirs is false and theirs otherwise. The newer side's block
// is kept at its merged position and the other occurrences are removed; the
// result must still unmarshal as YAML. ok is false when a duplicate cannot be
// collapsed safely (the newer side has no unique block for the key, the block
// is absent from the merge result, or the result does not parse), so the
// caller can quarantine the file instead.
func collapseDuplicateFrontmatterKeys(
	merged, ours, theirs string,
	newerTheirs bool,
) (string, bool) {
	duplicates := duplicateFrontmatterKeys(merged)
	if len(duplicates) == 0 {
		return merged, true
	}
	newer := ours
	if newerTheirs {
		newer = theirs
	}
	mergedLines := strings.Split(merged, "\n")
	mergedBlocks, ok := frontmatterKeyBlocks(mergedLines)
	if !ok {
		return "", false
	}
	newerLines := strings.Split(newer, "\n")
	newerBlocks, ok := frontmatterKeyBlocks(newerLines)
	if !ok {
		return "", false
	}
	remove := make([]bool, len(mergedLines))
	for _, duplicate := range duplicates {
		if !markOlderDuplicateBlocks(
			duplicate, mergedBlocks, mergedLines, newerBlocks, newerLines, remove,
		) {
			return "", false
		}
	}
	out := make([]string, 0, len(mergedLines))
	for i, line := range mergedLines {
		if !remove[i] {
			out = append(out, line)
		}
	}
	result := strings.Join(out, "\n")
	if !frontmatterParses(result) {
		return "", false
	}
	return result, true
}

// markOlderDuplicateBlocks marks every merged block for duplicate except the
// one matching the newer side's block. It reports false when the newer side
// has no unique block for duplicate or no merged block matches it.
func markOlderDuplicateBlocks(
	duplicate string,
	mergedBlocks []keyBlock,
	mergedLines []string,
	newerBlocks []keyBlock,
	newerLines []string,
	remove []bool,
) bool {
	newerBlock, found := singleKeyBlock(newerBlocks, duplicate)
	if !found {
		return false
	}
	keepIndex, mergedDupBlocks, found := matchNewerBlock(
		mergedBlocks,
		mergedLines,
		duplicate,
		newerLines[newerBlock.start:newerBlock.end+1],
	)
	if !found {
		return false
	}
	for _, blockIndex := range mergedDupBlocks {
		if blockIndex == keepIndex {
			continue
		}
		block := mergedBlocks[blockIndex]
		for line := block.start; line <= block.end; line++ {
			remove[line] = true
		}
	}
	return true
}

// singleKeyBlock returns the one block for key in blocks. It reports false when
// blocks carries no block or more than one block for key — an ambiguous newer
// side cannot be collapsed safely.
func singleKeyBlock(blocks []keyBlock, key string) (keyBlock, bool) {
	var found keyBlock
	matches := 0
	for _, block := range blocks {
		if block.key != key {
			continue
		}
		found = block
		matches++
	}
	if matches != 1 {
		return keyBlock{}, false
	}
	return found, true
}

// matchNewerBlock finds the merged block for key whose lines equal the newer
// side's block lines, and returns that block's index plus every merged block
// index for key. found is false when merged carries fewer than two blocks for
// key or none matches the newer side's block.
func matchNewerBlock(
	mergedBlocks []keyBlock,
	mergedLines []string,
	key string,
	newerBlockLines []string,
) (keepIndex int, dupBlocks []int, found bool) {
	keepIndex = -1
	dupBlocks = make([]int, 0, 2)
	for i, block := range mergedBlocks {
		if block.key != key {
			continue
		}
		dupBlocks = append(dupBlocks, i)
		if keepIndex < 0 &&
			blockLinesEqual(mergedLines[block.start:block.end+1], newerBlockLines) {
			keepIndex = i
		}
	}
	if len(dupBlocks) < 2 || keepIndex < 0 {
		return -1, nil, false
	}
	return keepIndex, dupBlocks, true
}

// blockLinesEqual compares two frontmatter blocks, tolerating a trailing
// carriage return on either side.
func blockLinesEqual(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	for i := range left {
		if strings.TrimSuffix(left[i], "\r") != strings.TrimSuffix(right[i], "\r") {
			return false
		}
	}
	return true
}
