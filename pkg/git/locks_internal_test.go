// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package git

import (
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestLockWithLockFieldsPreservesRest(t *testing.T) {
	original := "---\ntitle: Task One\nphase: execution\n---\n# Body\n\ntext\n"
	fields := LockFields{
		LockCluster:    "nuke",
		LockJob:        "job-1",
		LockID:         "lock-1",
		LockValidUntil: "2026-12-23T18:00:00Z",
		LockKeys:       []string{"task/one", "pr/o/r/1"},
	}
	updated, err := withLockFields([]byte(original), fields)
	if err != nil {
		t.Fatalf("withLockFields: %v", err)
	}
	got := string(updated)
	if !strings.HasPrefix(got, "---\ntitle: Task One\nphase: execution\n") {
		t.Fatalf("frontmatter changed unexpectedly:\n%s", got)
	}
	if !strings.HasSuffix(got, "---\n# Body\n\ntext\n") {
		t.Fatalf("body changed unexpectedly:\n%s", got)
	}
	if !strings.Contains(got, "lock_cluster: \"nuke\"\n") {
		t.Fatalf("missing quoted lock_cluster:\n%s", got)
	}
	if !strings.Contains(got, "lock_valid_until: \"2026-12-23T18:00:00Z\"\n") {
		t.Fatalf("missing quoted lock_valid_until:\n%s", got)
	}
	if !strings.Contains(got, "lock_keys: [\"task/one\", \"pr/o/r/1\"]\n") {
		t.Fatalf("missing flow lock_keys:\n%s", got)
	}
	parsed, hasFM, err := parseLockFields(updated)
	if err != nil || !hasFM {
		t.Fatalf("parseLockFields: hasFM=%v err=%v", hasFM, err)
	}
	if parsed.LockID != fields.LockID || parsed.LockCluster != fields.LockCluster ||
		parsed.LockJob != fields.LockJob || parsed.LockValidUntil != fields.LockValidUntil {
		t.Fatalf("parsed fields mismatch: %+v", parsed)
	}
	if strings.Join(parsed.LockKeys, ",") != "task/one,pr/o/r/1" {
		t.Fatalf("parsed lock_keys mismatch: %v", parsed.LockKeys)
	}
}

func TestLockWithLockFieldsReplacesExistingAndBlockList(t *testing.T) {
	original := "---\ntitle: T\nlock_id: old\nlock_keys:\n  - old-key\n  - other\nphase: execution\n---\nbody\n"
	fields := LockFields{
		LockCluster:    "c",
		LockJob:        "j",
		LockID:         "new",
		LockValidUntil: "2026-12-23T18:00:00Z",
		LockKeys:       []string{},
	}
	updated, err := withLockFields([]byte(original), fields)
	if err != nil {
		t.Fatalf("withLockFields: %v", err)
	}
	got := string(updated)
	if strings.Contains(got, "old-key") || strings.Contains(got, "lock_id: old") {
		t.Fatalf("old lock fields not removed:\n%s", got)
	}
	if !strings.Contains(got, "lock_keys: []\n") {
		t.Fatalf("empty lock_keys not rendered as []:\n%s", got)
	}
	if !strings.Contains(got, "title: T\n") || !strings.Contains(got, "phase: execution\n") {
		t.Fatalf("other frontmatter lost:\n%s", got)
	}
	if strings.Count(got, "lock_id:") != 1 {
		t.Fatalf("expected exactly one lock_id line:\n%s", got)
	}
}

func TestLockWithLockFieldsInjection(t *testing.T) {
	original := "---\ntitle: T\n---\nbody\n"
	fields := LockFields{
		LockCluster:    "c\ninjected: yes",
		LockJob:        "---\nlock_id: evil",
		LockID:         "id: \"quoted\"",
		LockValidUntil: "2026-12-23T18:00:00Z",
		LockKeys:       []string{"a\nb", "c: d", "---"},
	}
	updated, err := withLockFields([]byte(original), fields)
	if err != nil {
		t.Fatalf("withLockFields: %v", err)
	}
	parsed, hasFM, err := parseLockFields(updated)
	if err != nil || !hasFM {
		t.Fatalf("parseLockFields: hasFM=%v err=%v", hasFM, err)
	}
	if parsed.LockCluster != fields.LockCluster || parsed.LockJob != fields.LockJob ||
		parsed.LockID != fields.LockID {
		t.Fatalf("injection altered fields: %+v", parsed)
	}
	if len(parsed.LockKeys) != 3 || parsed.LockKeys[0] != "a\nb" ||
		parsed.LockKeys[1] != "c: d" || parsed.LockKeys[2] != "---" {
		t.Fatalf("lock_keys did not round-trip: %#v", parsed.LockKeys)
	}
	if strings.Contains(string(updated), "\ninjected:") {
		t.Fatalf("value injected a frontmatter key:\n%s", updated)
	}
}

func TestLockWithLockFieldsMissingFrontmatter(t *testing.T) {
	_, err := withLockFields([]byte("no frontmatter\n"), LockFields{LockID: "x"})
	if !errors.Is(err, ErrMissingFrontmatter) {
		t.Fatalf("expected ErrMissingFrontmatter, got %v", err)
	}
}

func TestLockWithoutLockFields(t *testing.T) {
	original := "---\ntitle: T\nlock_cluster: \"c\"\nlock_job: \"j\"\nlock_id: \"id\"\nlock_valid_until: \"2026-12-23T18:00:00Z\"\nlock_keys: [\"a\"]\nlock_extra: keep\nphase: execution\n---\nbody\n"
	updated, err := withoutLockFields([]byte(original))
	if err != nil {
		t.Fatalf("withoutLockFields: %v", err)
	}
	want := "---\ntitle: T\nlock_extra: keep\nphase: execution\n---\nbody\n"
	if string(updated) != want {
		t.Fatalf("got:\n%q\nwant:\n%q", string(updated), want)
	}
}

func TestLockWithoutLockFieldsNoFrontmatterUnchanged(t *testing.T) {
	original := "plain body\n"
	updated, err := withoutLockFields([]byte(original))
	if err != nil {
		t.Fatalf("withoutLockFields: %v", err)
	}
	if string(updated) != original {
		t.Fatalf("expected unchanged content, got %q", string(updated))
	}
}

func TestLockIsLockLive(t *testing.T) {
	now := time.Date(2026, 12, 23, 18, 0, 0, 0, time.UTC)
	tests := []struct {
		name   string
		fields LockFields
		want   bool
	}{
		{
			name: "valid until plus margin equals now is live",
			fields: LockFields{
				LockID:         "id",
				LockValidUntil: now.Add(-lockSkewMargin).Format(time.RFC3339),
			},
			want: true,
		},
		{
			name: "one second past margin is expired",
			fields: LockFields{
				LockID:         "id",
				LockValidUntil: now.Add(-lockSkewMargin - time.Second).Format(time.RFC3339),
			},
			want: false,
		},
		{
			name:   "missing lock id is not live",
			fields: LockFields{LockValidUntil: now.Add(time.Hour).Format(time.RFC3339)},
			want:   false,
		},
		{
			name:   "unparseable lock_valid_until is live",
			fields: LockFields{LockID: "id", LockValidUntil: "not-a-time"},
			want:   true,
		},
		{
			name:   "empty lock_valid_until is live",
			fields: LockFields{LockID: "id"},
			want:   true,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := isLockLive(test.fields, now); got != test.want {
				t.Fatalf("isLockLive(%+v) = %v, want %v", test.fields, got, test.want)
			}
		})
	}
}

func TestLockParseInvalidFrontmatterYAML(t *testing.T) {
	_, hasFM, err := parseLockFields([]byte("---\n: : :\n---\nbody\n"))
	if !hasFM {
		t.Fatalf("expected hasFrontmatter true")
	}
	if !errors.Is(err, ErrMissingFrontmatter) {
		t.Fatalf("expected ErrMissingFrontmatter, got %v", err)
	}
}

func TestLockParseLockFieldsLenient(t *testing.T) {
	for _, test := range lockLenientCases {
		t.Run(test.name, func(t *testing.T) {
			fields, hasFM, hasLockID := parseLockFieldsLenient([]byte(test.content))
			if hasFM != test.wantHasFM {
				t.Fatalf("hasFrontmatter = %v, want %v", hasFM, test.wantHasFM)
			}
			if hasLockID != test.wantHasLockID {
				t.Fatalf("hasLockIDLine = %v, want %v", hasLockID, test.wantHasLockID)
			}
			if !reflect.DeepEqual(fields, test.wantFields) {
				t.Fatalf("fields = %+v, want %+v", fields, test.wantFields)
			}
		})
	}
}

type lockLenientCase struct {
	name          string
	content       string
	wantFields    LockFields
	wantHasFM     bool
	wantHasLockID bool
}

var lockLenientCases = []lockLenientCase{
	{
		name: "quoted and unquoted scalars with status and phase",
		content: "---\n" +
			"title: broken: [\n" +
			"lock_cluster: nuke\n" +
			"lock_job: \"job-1\"\n" +
			"lock_id: 'lock-1'\n" +
			"lock_valid_until: 2099-01-01T00:00:00Z\n" +
			"lock_keys: [\"task/one\", 'pr/o/r/1']\n" +
			"status: in_progress\n" +
			"phase: \"execution\"\n" +
			"---\nbody\n",
		wantFields: LockFields{
			LockCluster:    "nuke",
			LockJob:        "job-1",
			LockID:         "lock-1",
			LockValidUntil: "2099-01-01T00:00:00Z",
			LockKeys:       []string{"task/one", "pr/o/r/1"},
			Status:         "in_progress",
			Phase:          "execution",
		},
		wantHasFM:     true,
		wantHasLockID: true,
	},
	{
		name: "block list",
		content: "---\n" +
			"title: [unclosed\n" +
			"lock_id: \"lock-2\"\n" +
			"lock_valid_until: \"2099-01-01T00:00:00Z\"\n" +
			"lock_keys:\n" +
			"  - \"task/two\"\n" +
			"  - pr/o/r/2\n" +
			"status: in_progress\n" +
			"---\nbody\n",
		wantFields: LockFields{
			LockID:         "lock-2",
			LockValidUntil: "2099-01-01T00:00:00Z",
			LockKeys:       []string{"task/two", "pr/o/r/2"},
			Status:         "in_progress",
		},
		wantHasFM:     true,
		wantHasLockID: true,
	},
	{
		name: "CRLF lines",
		content: "---\r\n" +
			"title: [unclosed\r\n" +
			"lock_id: \"lock-3\"\r\n" +
			"lock_valid_until: \"2099-01-01T00:00:00Z\"\r\n" +
			"lock_keys:\r\n" +
			"  - \"task/three\"\r\n" +
			"status: done\r\n" +
			"phase: execution\r\n" +
			"---\r\nbody\r\n",
		wantFields: LockFields{
			LockID:         "lock-3",
			LockValidUntil: "2099-01-01T00:00:00Z",
			LockKeys:       []string{"task/three"},
			Status:         "done",
			Phase:          "execution",
		},
		wantHasFM:     true,
		wantHasLockID: true,
	},
	{
		name: "unknown lock key ignored",
		content: "---\n" +
			"title: [unclosed\n" +
			"lock_id: \"lock-4\"\n" +
			"lock_extra: ignore-me\n" +
			"lock_valid_until: \"2099-01-01T00:00:00Z\"\n" +
			"lock_keys: [\"task/four\"]\n" +
			"---\nbody\n",
		wantFields: LockFields{
			LockID:         "lock-4",
			LockValidUntil: "2099-01-01T00:00:00Z",
			LockKeys:       []string{"task/four"},
		},
		wantHasFM:     true,
		wantHasLockID: true,
	},
	{
		name:          "no lock line",
		content:       "---\ntitle: [unclosed\nstatus: in_progress\n---\nbody\n",
		wantFields:    LockFields{Status: "in_progress", LockKeys: []string{}},
		wantHasFM:     true,
		wantHasLockID: false,
	},
	{
		name:          "empty quoted lock id",
		content:       "---\ntitle: [unclosed\nlock_id: \"\"\n---\nbody\n",
		wantFields:    LockFields{LockKeys: []string{}},
		wantHasFM:     true,
		wantHasLockID: true,
	},
	{
		name:          "bare lock id line",
		content:       "---\ntitle: [unclosed\nlock_id:\n---\nbody\n",
		wantFields:    LockFields{LockKeys: []string{}},
		wantHasFM:     true,
		wantHasLockID: true,
	},
	{
		name:          "garbled lock id value",
		content:       "---\ntitle: [unclosed\nlock_id: [unclosed\n---\nbody\n",
		wantFields:    LockFields{LockID: "[unclosed", LockKeys: []string{}},
		wantHasFM:     true,
		wantHasLockID: true,
	},
	{
		name:          "no frontmatter",
		content:       "plain body\n",
		wantFields:    LockFields{LockKeys: []string{}},
		wantHasFM:     false,
		wantHasLockID: false,
	},
}
