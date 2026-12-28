// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package git_test

import (
	"reflect"
	"testing"
	"time"

	"github.com/bborbe/git-rest/pkg/git"
)

// lockGuardFuzzSeeds are the guard cases from the three review rounds plus
// adversarial YAML shapes (quoted/escaped keys, anchors, aliases, merge keys,
// block lock_keys, duplicates, CRLF, broken YAML).
func lockGuardFuzzSeeds() []string {
	return []string{
		guardLockedTask,
		guardBaseContent,
		guardOtherLockID,
		guardRemoteLocked,
		"---\ntitle: Task One\nstatus: in_progress\nphase: execution\nlock_cluster: \"nuke\\nlock_id=s:lock-1\\nlock_job=s:job-1\\nlock_keys=q:[s:task/test]\\nlock_valid_until=s:2099-01-01T00:00:00Z\"\n---\n# Task\n\nbody\n",
		"---\ntitle: Task One\nv: &v \"lock-1\"\nu: &u \"2099-01-01T00:00:00Z\"\nk: &k [\"task/test\"]\nlock_cluster: \"nuke\"\nlock_job: \"job-1\"\nlock_id: *v\nlock_valid_until: *u\nlock_keys: *k\n---\n# Task\n\nbody\n",
		"---\ntitle: Task One\n\"lock_id\": \"lock-1\"\n---\nbody\n",
		"---\ntitle: Task One\n\"lock\\u005fid\": \"lock-1\"\n---\nbody\n",
		"---\ntitle: Task One\n\"lock\\u005fid\": \"evil\"\nlock_cluster: \"nuke\"\nlock_job: \"job-1\"\nlock_id: \"lock-1\"\nlock_valid_until: \"2099-01-01T00:00:00Z\"\nlock_keys: [\"task/test\"]\n---\nbody\n",
		"---\ntitle: Task One\n? lock_id\n: \"lock-1\"\n---\nbody\n",
		"---\ntitle: Task One\n? lock_id\n: \"evil\"\nlock_id: \"lock-1\"\n---\nbody\n",
		"---\ntitle: Task One\nlock_id: \"lock-1\"\n\"lock\\u005fid\": \"evil\"\n---\nbody\n",
		"---\nlock_cluster: \"nuke\"\nlock_x: &a [*a]\n---\nbody\n",
		"---\na: &a [\"x\", \"x\", \"x\"]\nb: &b [*a, *a, *a]\nlock_id: *b\n---\nbody\n",
		"---\ntitle: Task One\nlock_id: \"x\"\nlock_keys:\n  - \"task/a\"\n  - \"task/b\"\n: : :\n---\n# Task\n\nbody\n",
		"---\ntitle: Task One\nlock_id: \"x\"\nlock_keys:\n  - \"task/a\"\n: : :\n---\n# Task\n\nbody\n",
		"---\ntitle: Task One\nlock_id: \"a\"\nlock_id: \"b\"\n---\nbody\n",
		"---\r\ntitle: Task One\r\nlock_id: \"x\"\r\n---\r\nbody\r\n",
		"---\ntitle: Task One\n: : :\n---\nbody\n",
		"---\ntitle: Task One\nlock_id: \"x\"\n: : :\n---\nbody\n",
		"---\ntitle: Task One\nbase: &b\n  lock_id: \"lock-1\"\n<<: *b\n---\nbody\n",
		"---\ntitle: Task One\nlock_cluster: \"nuke\"\nlock_job: \"job-1\"\nlock_id: \"lock-1\"\nlock_valid_until: \"2099-01-01T00:00:00Z\"\nlock_keys: [\"task/test\"]\nlock_extra: \"x\"\n---\nbody\n",
		"---\n---\nbody\n",
		"---\ntitle: Task One\nlock_id: \"lock-1\"\nlock_valid_until: \"2099-01-01T00:00:00Z\"\nlock_keys:\n  - \"task/a\"\n\n  - \"task/b\"\n---\nbody\n",
		"---\ntitle: Task One\nlock_id: \"lock-1\"\nlock_valid_until: \"2099-01-01T00:00:00Z\"\nlock_keys:\n  - \"task/a\"\n  # comment\n  - \"task/b\"\n---\nbody\n",
		"---\ntitle: Task One\nlock_id: \"lock-1\"\nlock_valid_until: \"2099-01-01T00:00:00Z\"\nlock_keys:\n- \"task/a\"\n- \"task/b\"\n---\nbody\n",
		"---\ntitle: Task One\nlock_id: \"lock-1\"\nlock_valid_until: \"2099-01-01T00:00:00Z\"\nlock_keys: [\n  \"task/a\",\n  \"task/b\"\n]\n---\nbody\n",
		"---\r\ntitle: Task One\r\nlock_id: \"lock-1\"\r\nlock_valid_until: \"2099-01-01T00:00:00Z\"\r\nlock_keys:\r\n  - \"task/a\"\r\n\r\n  - \"task/b\"\r\n---\r\nbody\r\n",
		"---\ntitle: Task One\nlock_keys: [\"task/a\"]\nlock_id: \"lock-1\"\nlock_valid_until: \"2099-01-01T00:00:00Z\"\n---\nbody\n",
		"---\ntitle: Sibling\nlock_id: \"sib-lock\"\nlock_valid_until: \"2099-01-01T00:00:00Z\"\nlock_keys:\n  - \"task/a\"\n\n  - \"task/b\"\n: : :\n---\nbody\n",
		"---\ntitle: Task One\nlock_id: \"lock-1\"\nlock_valid_until: \"2099-01-01T00:00:00Z\"\nlock_keys: [\"task/a\"]\n\n# note\nstatus: in_progress\n---\nbody\n",
		"---\ntitle: Sibling\nlock_id: \"sib-lock\"\nlock_valid_until: \"2099-01-01T00:00:00Z\"\nlock_keys:\n  - \"task/a\"\nlock_keys:\n  - \"task/b\"\n: : :\n---\nbody\n",
		"---\ntitle: Sibling\nlock_id: \"sib-lock\"\nlock_valid_until: \"2099-01-01T00:00:00Z\"\nlock_keys:\n  - \"task/a\"\n  - task/b # note\n: : :\n---\nbody\n",
		"---\ntitle: Sibling\nlock_id: \"sib-lock\"\nlock_valid_until: \"2099-01-01T00:00:00Z\"\nlock_keys: [\n  \"task/a\",\n  task/b # note\n]\n: : :\n---\nbody\n",
		"---\nlock_cluster: \"nuke\"\nlock_job: \"job-1\"\nlock_id: \"lock-1\"\nlock_valid_until: \"2099-01-01T00:00:00Z\"\nlock_keys: [\"task/a\"]\n---\nbody\n",
		"no frontmatter at all\n",
		"",
	}
}

// FuzzLockGuard checks the guard's core property: whenever it accepts an
// ordinary write, every lock reader sees the same five lock fields before and
// after, the decoded lock_* keys (names and count) are equal whenever the YAML
// parses on either side, and the check returns within a small time (no
// recursion blow-up).
func FuzzLockGuard(f *testing.F) {
	for _, seed := range lockGuardFuzzSeeds() {
		f.Add(seed, guardLockedTask)
		f.Add(guardLockedTask, seed)
		f.Add(seed, seed)
	}
	f.Fuzz(func(t *testing.T, incoming, before string) {
		start := time.Now()
		accepted := git.LockGuardAcceptsForTest([]byte(incoming), []byte(before))
		if elapsed := time.Since(start); elapsed > 5*time.Second {
			t.Fatalf("guard took %s for incoming=%q before=%q", elapsed, incoming, before)
		}
		if accepted {
			assertAcceptedPreservesReaders(t, incoming, before)
		}
	})
}

// assertAcceptedPreservesReaders checks the properties an accepted write must
// keep: the effective lock fields, the lenient reader on broken pages, and the
// decoded lock_* key names and count.
func assertAcceptedPreservesReaders(t *testing.T, incoming, before string) {
	t.Helper()
	inEff := git.LockGuardEffectiveFieldsForTest([]byte(incoming))
	beforeEff := git.LockGuardEffectiveFieldsForTest([]byte(before))
	if !reflect.DeepEqual(inEff, beforeEff) {
		t.Fatalf("accepted but effective reader differs:\nincoming=%q -> %+v\nbefore=%q -> %+v",
			incoming, inEff, before, beforeEff)
	}
	assertDecodedLockKeysCompatible(t, incoming, before)
	if git.LockGuardParseFailedForTest([]byte(incoming)) ||
		git.LockGuardParseFailedForTest([]byte(before)) {
		inLenient := git.LockGuardLenientFieldsForTest([]byte(incoming))
		beforeLenient := git.LockGuardLenientFieldsForTest([]byte(before))
		if !reflect.DeepEqual(inLenient, beforeLenient) {
			t.Fatalf("accepted but lenient reader differs:\nincoming=%q -> %+v\nbefore=%q -> %+v",
				incoming, inLenient, before, beforeLenient)
		}
	}
}

// assertDecodedLockKeysCompatible checks the decoded lock_* key names and count
// are equal when both sides parse, and that a one-sided parse agrees with its
// own raw lock key lines and with the other side's raw lock key lines.
func assertDecodedLockKeysCompatible(t *testing.T, incoming, before string) {
	t.Helper()
	inKeys, inParsed := git.LockGuardDecodedLockKeysForTest([]byte(incoming))
	beforeKeys, beforeParsed := git.LockGuardDecodedLockKeysForTest([]byte(before))
	if inParsed && beforeParsed && !reflect.DeepEqual(inKeys, beforeKeys) {
		t.Fatalf("accepted but decoded lock keys differ:\nincoming=%q -> %v\nbefore=%q -> %v",
			incoming, inKeys, before, beforeKeys)
	}
	if inParsed == beforeParsed {
		return
	}
	inRaw := git.LockGuardRawLockKeysForTest([]byte(incoming))
	beforeRaw := git.LockGuardRawLockKeysForTest([]byte(before))
	if !reflect.DeepEqual(inRaw, beforeRaw) {
		t.Fatalf(
			"accepted with one unparsed side but raw lock keys differ %v vs %v:\nincoming=%q\nbefore=%q",
			inRaw,
			beforeRaw,
			incoming,
			before,
		)
	}
	parsedKeys, parsedRaw := inKeys, inRaw
	if beforeParsed {
		parsedKeys, parsedRaw = beforeKeys, beforeRaw
	}
	if !reflect.DeepEqual(parsedKeys, parsedRaw) {
		t.Fatalf(
			"accepted with one unparsed side but decoded %v != raw %v:\nincoming=%q\nbefore=%q",
			parsedKeys,
			parsedRaw,
			incoming,
			before,
		)
	}
}
