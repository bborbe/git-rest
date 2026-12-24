// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package git

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// newClaimMirrorTestRepo creates a temp git repository with one commit and
// returns its path and HEAD sha.
func newClaimMirrorTestRepo(t *testing.T) (string, string) {
	t.Helper()
	repo := t.TempDir()
	claimMirrorGit(t, repo, "init")
	claimMirrorGit(t, repo, "config", "user.name", "Test")
	claimMirrorGit(t, repo, "config", "user.email", "test@example.com")
	claimMirrorGit(t, repo, "config", "commit.gpgsign", "false")
	if err := os.WriteFile(filepath.Join(repo, "f.txt"), []byte("x\n"), 0600); err != nil {
		t.Fatalf("write fixture file: %v", err)
	}
	claimMirrorGit(t, repo, "add", "f.txt")
	claimMirrorGit(t, repo, "commit", "-m", "init")
	sha := strings.TrimSpace(claimMirrorGit(t, repo, "rev-parse", "HEAD"))
	return repo, sha
}

func claimMirrorGitOutput(t *testing.T, repo string, args ...string) (string, error) {
	t.Helper()
	// #nosec G204 -- binary is hardcoded to "git"; args are internal test commands
	cmd := exec.Command("git", args...)
	cmd.Dir = repo
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func claimMirrorGit(t *testing.T, repo string, args ...string) string {
	t.Helper()
	out, err := claimMirrorGitOutput(t, repo, args...)
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return out
}

func captureClaimMirrorSlogLogs() (*bytes.Buffer, func()) {
	buf := &bytes.Buffer{}
	prev := slog.Default()
	slog.SetDefault(
		slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelInfo})),
	)
	return buf, func() { slog.SetDefault(prev) }
}

// mustLockRepoForTest holds g's repository mutex for the rest of the test.
func mustLockRepoForTest(t *testing.T, g *git) {
	t.Helper()
	if err := g.mu.Lock(context.Background()); err != nil {
		t.Fatalf("lock repo: %v", err)
	}
}

func TestClaimMirrorUpdateWaitsForRepoLock(t *testing.T) {
	repo, sha := newClaimMirrorTestRepo(t)
	g := newTestGitWithRepo(repo)
	ctx := context.Background()
	ref := "refs/claim-mirror/task/lock-update"

	mustLockRepoForTest(t, g)
	started := make(chan struct{})
	done := make(chan struct{})
	go func() {
		close(started)
		g.updateClaimMirrorRef(ctx, "claims/task/lock-update", sha)
		close(done)
	}()
	<-started
	select {
	case <-done:
		g.mu.Unlock()
		t.Fatalf("updateClaimMirrorRef returned while the repository lock was held")
	case <-time.After(500 * time.Millisecond):
	}
	if _, err := claimMirrorGitOutput(t, repo, "rev-parse", "--verify", ref); err == nil {
		g.mu.Unlock()
		t.Fatalf("mirror ref %s exists while the repository lock is held", ref)
	}
	g.mu.Unlock()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatalf("updateClaimMirrorRef did not finish after unlocking")
	}
	got := strings.TrimSpace(claimMirrorGit(t, repo, "rev-parse", "--verify", ref))
	if got != sha {
		t.Fatalf("mirror ref %s = %q, want %q", ref, got, sha)
	}
}

func TestClaimMirrorRemoveWaitsForRepoLock(t *testing.T) {
	repo, sha := newClaimMirrorTestRepo(t)
	g := newTestGitWithRepo(repo)
	ctx := context.Background()
	ref := "refs/claim-mirror/task/lock-remove"
	claimMirrorGit(t, repo, "update-ref", ref, sha)

	mustLockRepoForTest(t, g)
	started := make(chan struct{})
	done := make(chan struct{})
	go func() {
		close(started)
		g.removeClaimMirrorRef(ctx, "claims/task/lock-remove")
		close(done)
	}()
	<-started
	select {
	case <-done:
		g.mu.Unlock()
		t.Fatalf("removeClaimMirrorRef returned while the repository lock was held")
	case <-time.After(500 * time.Millisecond):
	}
	if _, err := claimMirrorGitOutput(t, repo, "rev-parse", "--verify", ref); err != nil {
		g.mu.Unlock()
		t.Fatalf("mirror ref %s missing while the repository lock is held: %v", ref, err)
	}
	g.mu.Unlock()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatalf("removeClaimMirrorRef did not finish after unlocking")
	}
	if _, err := claimMirrorGitOutput(t, repo, "rev-parse", "--verify", ref); err == nil {
		t.Fatalf("mirror ref %s still exists after removeClaimMirrorRef", ref)
	}
}

func TestClaimMirrorLockFailureLeavesRefUntouched(t *testing.T) {
	repo, sha := newClaimMirrorTestRepo(t)
	tests := []struct {
		name      string
		key       string
		ref       string
		wantLog   string
		preCreate bool
		call      func(g *git, ctx context.Context)
	}{
		{
			name:    "update",
			key:     "claims/task/lock-update-timeout",
			ref:     "refs/claim-mirror/task/lock-update-timeout",
			wantLog: "updating the local claim mirror after a write failed",
			call: func(g *git, ctx context.Context) {
				g.updateClaimMirrorRef(ctx, "claims/task/lock-update-timeout", sha)
			},
		},
		{
			name:      "remove",
			key:       "claims/task/lock-remove-timeout",
			ref:       "refs/claim-mirror/task/lock-remove-timeout",
			wantLog:   "removing the local claim mirror ref after a delete failed",
			preCreate: true,
			call: func(g *git, ctx context.Context) {
				g.removeClaimMirrorRef(ctx, "claims/task/lock-remove-timeout")
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if test.preCreate {
				claimMirrorGit(t, repo, "update-ref", test.ref, sha)
			}
			buf, restore := captureClaimMirrorSlogLogs()
			defer restore()
			g := newTestGitWithRepo(repo)
			mustLockRepoForTest(t, g)
			ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
			defer cancel()
			done := make(chan struct{})
			go func() {
				test.call(g, ctx)
				close(done)
			}()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				g.mu.Unlock()
				t.Fatalf("%s did not return after the context deadline", test.name)
			}
			g.mu.Unlock()
			if test.preCreate {
				got := strings.TrimSpace(claimMirrorGit(t, repo, "rev-parse", "--verify", test.ref))
				if got != sha {
					t.Fatalf("mirror ref %s = %q, want %q", test.ref, got, sha)
				}
			} else if _, err := claimMirrorGitOutput(
				t, repo, "rev-parse", "--verify", test.ref,
			); err == nil {
				t.Fatalf("mirror ref %s exists after a lock timeout", test.ref)
			}
			if !strings.Contains(buf.String(), test.wantLog) {
				t.Fatalf("logs %q do not contain %q", buf.String(), test.wantLog)
			}
		})
	}
}
