// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package git_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// frontmatterMap parses a document's frontmatter into a map. yaml.Unmarshal
// rejects duplicate mapping keys, so a duplicated key fails the test here.
func frontmatterMap(t *testing.T, content string) map[string]interface{} {
	t.Helper()
	lines := strings.Split(content, "\n")
	if len(lines) == 0 || strings.TrimRight(lines[0], "\r") != "---" {
		t.Fatalf("missing opening frontmatter delimiter:\n%s", content)
	}
	end := -1
	for i := 1; i < len(lines); i++ {
		if strings.TrimRight(lines[i], "\r") == "---" {
			end = i
			break
		}
	}
	if end < 0 {
		t.Fatalf("missing closing frontmatter delimiter:\n%s", content)
	}
	parsed := map[string]interface{}{}
	if err := yaml.Unmarshal(
		[]byte(strings.Join(lines[1:end], "\n")), &parsed,
	); err != nil {
		t.Fatalf("frontmatter must unmarshal: %v\n%s", err, content)
	}
	return parsed
}

// duplicateMergeFixture builds a bare origin and a work clone with two
// diverged commits across several files: ours committed in work, theirs pushed
// from another clone. versions holds base, ours and theirs for each path.
func duplicateMergeFixture(
	t *testing.T,
	versions map[string][3]string,
	oursDate, theirsDate string,
) (bare, work string) {
	t.Helper()
	root := t.TempDir()
	bare = filepath.Join(root, "origin.git")
	mustGit(t, root, "init", "--bare", "--initial-branch=main", bare)

	seed := filepath.Join(root, "seed")
	mustGit(t, root, "init", "-q", "-b", "main", seed)
	mustGit(t, seed, "config", "user.email", "test@example.com")
	mustGit(t, seed, "config", "user.name", "Test")
	for rel, contents := range versions {
		abs := filepath.Join(seed, rel)
		if err := os.MkdirAll(filepath.Dir(abs), 0o750); err != nil {
			t.Fatalf("mkdir %s: %v", rel, err)
		}
		if err := os.WriteFile(abs, []byte(contents[0]), 0o600); err != nil {
			t.Fatalf("write base %s: %v", rel, err)
		}
	}
	mustGit(t, seed, "add", "-A")
	mustGit(t, seed, "commit", "-q", "-m", "create")
	mustGit(t, seed, "remote", "add", "origin", bare)
	mustGit(t, seed, "push", "origin", "main")
	mustGit(t, bare, "symbolic-ref", "HEAD", "refs/heads/main")

	work = filepath.Join(root, "work")
	other := filepath.Join(root, "other")
	mustGit(t, root, "clone", bare, work)
	mustGit(t, root, "clone", bare, other)
	for _, dir := range []string{work, other} {
		mustGit(t, dir, "config", "user.email", "test@example.com")
		mustGit(t, dir, "config", "user.name", "Test")
	}

	for rel, contents := range versions {
		if err := os.WriteFile(filepath.Join(work, rel), []byte(contents[1]), 0o600); err != nil {
			t.Fatalf("write ours %s: %v", rel, err)
		}
	}
	mustGitDate(t, work, oursDate, "add", "-A")
	mustGitDate(t, work, oursDate, "commit", "-q", "-m", "git-rest: update tasks")

	for rel, contents := range versions {
		if err := os.WriteFile(filepath.Join(other, rel), []byte(contents[2]), 0o600); err != nil {
			t.Fatalf("write theirs %s: %v", rel, err)
		}
	}
	mustGitDate(t, other, theirsDate, "add", "-A")
	mustGitDate(t, other, theirsDate, "commit", "-q", "-m", "git-rest: release tasks")
	mustGit(t, other, "push", "origin", "main")
	return bare, work
}

// TestCleanMergeNoDuplicateFrontmatterKey replays the clean-merge shape of
// merges 1fec7461237 and 6774767eea4: both sides add the same key at different
// positions, git merges cleanly, and the merge result must not carry the key
// twice. The duplicate collapses to the newer side's value.
func TestCleanMergeNoDuplicateFrontmatterKey(t *testing.T) {
	const taskRel = "tasks/Clean Merge Duplicate.md"
	base := "---\nassignee: pr-reviewer-agent\ntitle: Clean merge duplicate\n" +
		"queued_at: \"2026-12-29T17:00:00Z\"\nlast_result_status: done\n---\n# Clean merge duplicate\n"
	ours := "---\nassignee: pr-reviewer-agent\ntitle: Clean merge duplicate\n" +
		"queued_at: \"2026-12-29T17:00:00Z\"\ncurrent_job: \"ours-job\"\n" +
		"last_result_status: done\n---\n# Clean merge duplicate\n"
	theirs := "---\nassignee: pr-reviewer-agent\ntitle: Clean merge duplicate\n" +
		"queued_at: \"2026-12-29T17:00:00Z\"\nlast_result_status: done\n" +
		"current_job: \"theirs-job\"\n---\n# Clean merge duplicate\n"

	bare, work := lockReleaseRaceFixture(
		t, base, ours, theirs, taskRel,
		"2026-12-29T18:00:00Z", "2026-12-29T19:00:00Z",
	)
	if err := pullWithRealResolver(t, work); err != nil {
		t.Fatalf("Pull: %v", err)
	}
	assertNoQuarantine(t, bare)
	remote := mustGit(t, bare, "show", "refs/heads/main:"+taskRel)
	if count := strings.Count(remote, "\ncurrent_job:"); count != 1 {
		t.Fatalf("want one current_job key, got %d:\n%s", count, remote)
	}
	parsed := frontmatterMap(t, remote)
	if parsed["current_job"] != "theirs-job" {
		t.Fatalf("duplicate did not collapse to the newer side's value: %v\n%s",
			parsed["current_job"], remote)
	}
	parents := strings.Fields(
		mustGit(t, bare, "rev-list", "--parents", "-n", "1", "refs/heads/main"),
	)
	if len(parents) != 3 {
		t.Fatalf("want a two-parent merge commit, got %d fields: %v", len(parents), parents)
	}
}

// TestResolverMergeNoDuplicateFrontmatterKey replays the resolver-merge shape
// of merge 43e38a588c3: a file the resolver never touched auto-merges cleanly
// with a duplicated key while another file conflicts and takes the resolver
// path. The resolver merge commit must not carry the duplicate.
func TestResolverMergeNoDuplicateFrontmatterKey(t *testing.T) {
	const conflictRel = "tasks/Conflict.md"
	const duplicateRel = "tasks/Duplicate.md"
	conflictBase := "---\ntitle: Conflict\nstatus: in_progress\n---\n# Conflict\n"
	conflictOurs := "---\ntitle: Conflict\nstatus: done\n---\n# Conflict\n"
	conflictTheirs := "---\ntitle: Conflict\nstatus: completed\n---\n# Conflict\n"

	duplicateBase := "---\nassignee: pr-reviewer-agent\n" +
		"queued_at: \"2026-12-29T17:00:00Z\"\nlast_result_status: needs_input\n" +
		"previous_assignee: github-update-go-agent\n---\n# Duplicate\n"
	duplicateOurs := "---\nassignee: pr-reviewer-agent\n" +
		"queued_at: \"2026-12-29T17:00:00Z\"\ncurrent_job: \"ours-job\"\n" +
		"last_result_status: needs_input\n" +
		"previous_assignee: github-update-go-agent\n---\n# Duplicate\n"
	duplicateTheirs := "---\nassignee: pr-reviewer-agent\n" +
		"queued_at: \"2026-12-29T17:00:00Z\"\nlast_result_status: needs_input\n" +
		"previous_assignee: github-update-go-agent\n" +
		"claude_session_id: 17e8a48b-b900-425c-9112-59af08dca6db\n" +
		"current_job: \"theirs-job\"\n" +
		"job_started_at: \"2026-12-29T18:00:00Z\"\n---\n# Duplicate\n"

	bare, work := duplicateMergeFixture(
		t,
		map[string][3]string{
			conflictRel:  {conflictBase, conflictOurs, conflictTheirs},
			duplicateRel: {duplicateBase, duplicateOurs, duplicateTheirs},
		},
		"2026-12-29T18:00:00Z", "2026-12-29T19:00:00Z",
	)
	if err := pullWithRealResolver(t, work); err != nil {
		t.Fatalf("Pull: %v", err)
	}
	assertNoQuarantine(t, bare)
	subject := strings.TrimSpace(mustGit(t, bare, "log", "-1", "--format=%s", "refs/heads/main"))
	if !strings.HasPrefix(subject, "merge: resolved=[") {
		t.Fatalf("want resolver merge commit, got %q", subject)
	}
	conflict := mustGit(t, bare, "show", "refs/heads/main:"+conflictRel)
	if strings.Contains(conflict, "<<<<<<<") ||
		!strings.Contains(conflict, "status: completed") {
		t.Fatalf("conflict file was not resolved to the newer side:\n%s", conflict)
	}
	duplicate := mustGit(t, bare, "show", "refs/heads/main:"+duplicateRel)
	if count := strings.Count(duplicate, "\ncurrent_job:"); count != 1 {
		t.Fatalf("want one current_job key, got %d:\n%s", count, duplicate)
	}
	parsed := frontmatterMap(t, duplicate)
	if parsed["current_job"] != "theirs-job" {
		t.Fatalf("duplicate did not collapse to the newer side's value: %v\n%s",
			parsed["current_job"], duplicate)
	}
}

const nukeDevH3LockBlock = "lock_cluster: \"nukedev\"\n" +
	"lock_job: \"sentry-analyzer-agent-9fd20601-20261229180846\"\n" +
	"lock_id: \"c0f01171-4b9d-4468-942f-0f5656bbdf5d\"\n" +
	"lock_valid_until: \"2026-12-29T18:40:46Z\"\n" +
	"lock_keys: [\"task/9fd20601-2ece-5d74-b623-cccd19737842\"]\n"

const nukeDevH3Base = "---\nassignee: sentry-analyzer-agent\ndate: \"2026-12-29\"\n" +
	"issue_url: https://bborbe.sentry.io/issues/7859800152/\n" +
	"phase: execution\nproject: nuke-dev\nshort_id: NUKE-DEV-H3\nstage: dev\n" +
	"status: in_progress\ntarget_vault: openclaw\n" +
	"task_identifier: 9fd20601-2ece-5d74-b623-cccd19737842\n" +
	"task_type: sentry-issue-analyzer\n" +
	"title: Analyze Sentry issue NUKE-DEV-H3 - 2026-12-29\n" +
	"trigger_count: 1\ntrigger_scope: 'planning:'\nlast_result_status: done\n" +
	"metrics_agent_turns: 63\nmetrics_cache_creation_tokens: 79872\n" +
	"metrics_cache_read_tokens: 2.370304e+06\nmetrics_input_tokens: 2574\n" +
	"metrics_interaction_count: 0\nmetrics_output_tokens: 17683\n" +
	"metrics_runs:\n" +
	"    - cache_creation_tokens: 79872\n" +
	"      cache_read_tokens: 2.370304e+06\n" +
	"      completed_at: \"2026-12-29T18:04:34Z\"\n" +
	"      input_tokens: 2574\n" +
	"      output_tokens: 17683\n" +
	"---\n# Analyze Sentry issue NUKE-DEV-H3 - 2026-12-29\n"

const nukeDevH3Ours = "---\nassignee: sentry-analyzer-agent\ndate: \"2026-12-29\"\n" +
	"issue_url: https://bborbe.sentry.io/issues/7859800152/\n" +
	"phase: execution\nproject: nuke-dev\nshort_id: NUKE-DEV-H3\nstage: dev\n" +
	"status: in_progress\ntarget_vault: openclaw\n" +
	"task_identifier: 9fd20601-2ece-5d74-b623-cccd19737842\n" +
	"task_type: sentry-deep-analyzer\n" +
	"title: Analyze Sentry issue NUKE-DEV-H3 - 2026-12-29\n" +
	"trigger_count: 1\ntrigger_scope: 'execution:'\nlast_result_status: failed\n" +
	"metrics_agent_turns: 63\nmetrics_cache_creation_tokens: 79872\n" +
	"metrics_cache_read_tokens: 2.370304e+06\nmetrics_input_tokens: 2574\n" +
	"metrics_interaction_count: 0\nmetrics_output_tokens: 17683\n" +
	"metrics_runs:\n" +
	"    - cache_creation_tokens: 79872\n" +
	"      cache_read_tokens: 2.370304e+06\n" +
	"      completed_at: \"2026-12-29T18:04:34Z\"\n" +
	"      input_tokens: 2574\n" +
	"      output_tokens: 17683\n" +
	"current_job: \"\"\n" +
	"queued_at: \"2026-12-29T18:05:12Z\"\n" +
	"claude_session_id: 6d8a1045-fed0-4ed2-9eca-f63efbc0a798\n" +
	"job_started_at: \"2026-12-29T18:09:25Z\"\n" +
	"spawn_notification: true\n" + nukeDevH3LockBlock +
	"---\n# Analyze Sentry issue NUKE-DEV-H3 - 2026-12-29\n"

const nukeDevH3Theirs = "---\nassignee: sentry-analyzer-agent\ndate: \"2026-12-29\"\n" +
	"issue_url: https://bborbe.sentry.io/issues/7859800152/\n" +
	"phase: execution\nproject: nuke-dev\nshort_id: NUKE-DEV-H3\nstage: dev\n" +
	"status: in_progress\ntarget_vault: openclaw\n" +
	"task_identifier: 9fd20601-2ece-5d74-b623-cccd19737842\n" +
	"task_type: sentry-issue-analyzer\n" +
	"title: Analyze Sentry issue NUKE-DEV-H3 - 2026-12-29\n" +
	"trigger_count: 1\ntrigger_scope: 'planning:'\nlast_result_status: done\n" +
	"metrics_agent_turns: 63\nmetrics_cache_creation_tokens: 79872\n" +
	"metrics_cache_read_tokens: 2.370304e+06\nmetrics_input_tokens: 2574\n" +
	"metrics_interaction_count: 0\nmetrics_output_tokens: 17683\n" +
	"metrics_runs:\n" +
	"    - cache_creation_tokens: 79872\n" +
	"      cache_read_tokens: 2.370304e+06\n" +
	"      completed_at: \"2026-12-29T18:04:34Z\"\n" +
	"      input_tokens: 2574\n" +
	"      output_tokens: 17683\n" + nukeDevH3LockBlock +
	"---\n# Analyze Sentry issue NUKE-DEV-H3 - 2026-12-29\n"

// TestEmptySideAddedKeysRegionResolves replays b95f9cb4bc3: the merge base
// lacks the lock block and five run fields, the local side adds the five run
// fields plus the lock block, and the remote side adds only the lock block.
// The region is ours-only additions against an empty theirs side and must
// resolve, keeping the added keys, instead of quarantining.
func TestEmptySideAddedKeysRegionResolves(t *testing.T) {
	const taskRel = "tasks/Analyze Sentry issue NUKE-DEV-H3 - 2026-11-21.md"
	bare, work := lockReleaseRaceFixture(
		t, nukeDevH3Base, nukeDevH3Ours, nukeDevH3Theirs, taskRel,
		"2026-12-29T18:09:25Z", "2026-12-29T18:09:10Z",
	)
	if err := pullWithRealResolver(t, work); err != nil {
		t.Fatalf("Pull: %v", err)
	}
	assertNoQuarantine(t, bare)
	remote := mustGit(t, bare, "show", "refs/heads/main:"+taskRel)
	if strings.Contains(remote, "<<<<<<<") || strings.Contains(remote, ">>>>>>>") {
		t.Fatalf("conflict markers left in merged file:\n%s", remote)
	}
	for _, added := range []string{
		"current_job: \"\"",
		"queued_at: \"2026-12-29T18:05:12Z\"",
		"claude_session_id: 6d8a1045-fed0-4ed2-9eca-f63efbc0a798",
		"job_started_at: \"2026-12-29T18:09:25Z\"",
		"spawn_notification: true",
	} {
		if !strings.Contains(remote, added) {
			t.Fatalf("added key %q was lost:\n%s", added, remote)
		}
	}
	parsed := frontmatterMap(t, remote)
	if parsed["lock_id"] != "c0f01171-4b9d-4468-942f-0f5656bbdf5d" {
		t.Fatalf("lock_id changed: %v\n%s", parsed["lock_id"], remote)
	}
	subject := strings.TrimSpace(mustGit(t, bare, "log", "-1", "--format=%s", "refs/heads/main"))
	if !strings.HasPrefix(subject, "merge: resolved=[") ||
		!strings.HasSuffix(subject, "quarantined=[]") {
		t.Fatalf("want resolved merge with no quarantine, got %q", subject)
	}
}

// TestCleanMergeUncollapsibleDuplicateQuarantines proves the quarantine
// fallback: when the newer side itself carries the duplicated key twice the
// duplicate cannot be collapsed, so the merged content is quarantined, the
// canonical copy is restored from the local side, and the remote side's lock
// fields are preserved on the canonical copy.
func TestCleanMergeUncollapsibleDuplicateQuarantines(t *testing.T) {
	const taskRel = "tasks/Uncollapsible duplicate.md"
	base := "---\ntitle: Uncollapsible duplicate\n" +
		"queued_at: \"2026-12-29T17:00:00Z\"\nlast_result_status: done\n" +
		"---\n# Uncollapsible duplicate\n"
	ours := "---\ntitle: Uncollapsible duplicate\n" +
		"current_job: \"ours-job\"\n" +
		"queued_at: \"2026-12-29T17:00:00Z\"\nlast_result_status: done\n" +
		"---\n# Uncollapsible duplicate\n"
	theirs := "---\ntitle: Uncollapsible duplicate\n" +
		"queued_at: \"2026-12-29T17:00:00Z\"\nlast_result_status: done\n" +
		"current_job: \"theirs-a\"\ncurrent_job: \"theirs-b\"\n" +
		"lock_cluster: \"nukedev\"\nlock_job: \"job-1\"\n" +
		"lock_id: \"lock-1\"\nlock_valid_until: \"2026-12-29T18:40:46Z\"\n" +
		"lock_keys: [\"task/abc\"]\n---\n# Uncollapsible duplicate\n"

	bare, work := lockReleaseRaceFixture(
		t, base, ours, theirs, taskRel,
		"2026-12-29T18:00:00Z", "2026-12-29T19:00:00Z",
	)
	if err := pullWithRealResolver(t, work); err != nil {
		t.Fatalf("Pull: %v", err)
	}
	tree := mustGit(t, bare, "ls-tree", "-r", "--name-only", "refs/heads/main")
	qpath := ""
	for _, line := range strings.Split(tree, "\n") {
		if strings.HasPrefix(line, "_conflicts/tasks/") {
			qpath = line
			break
		}
	}
	if qpath == "" {
		t.Fatalf("want a quarantine copy under _conflicts/, tree:\n%s", tree)
	}
	quarantined := mustGit(t, bare, "show", "refs/heads/main:"+qpath)
	if count := strings.Count(quarantined, "\ncurrent_job:"); count != 3 {
		t.Fatalf("want 3 current_job keys in quarantine copy, got %d:\n%s", count, quarantined)
	}
	canonical := mustGit(t, bare, "show", "refs/heads/main:"+taskRel)
	parsed := frontmatterMap(t, canonical)
	if parsed["current_job"] != "ours-job" {
		t.Fatalf("canonical was not restored from the local side: %v\n%s",
			parsed["current_job"], canonical)
	}
	if parsed["lock_id"] != "lock-1" {
		t.Fatalf("remote lock fields were not preserved on the canonical: %v\n%s",
			parsed["lock_id"], canonical)
	}
	parents := strings.Fields(
		mustGit(t, bare, "rev-list", "--parents", "-n", "1", "refs/heads/main"),
	)
	if len(parents) != 3 {
		t.Fatalf("want a two-parent merge commit, got %d fields: %v", len(parents), parents)
	}
}
