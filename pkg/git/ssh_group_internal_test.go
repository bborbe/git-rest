// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package git

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestRunCmdKillsSSHTransportGrandchild proves that cancelling a git command
// tears down the whole process group, so the ssh transport git spawned from
// GIT_SSH_COMMAND does not outlive the command's context deadline.
//
// The fake transport is a shell script that records its own pid and then
// execs sleep, so the recorded pid is the process git is waiting on. Before
// the process-group fix only the direct git process was killed, leaving the
// transport (and the server-side pack chain it pipes) alive.
func TestRunCmdKillsSSHTransportGrandchild(t *testing.T) {
	repoDir := t.TempDir()
	runGit(t, repoDir, "init")
	runGit(t, repoDir, "config", "user.email", "test@example.com")
	runGit(t, repoDir, "config", "user.name", "Test")
	if err := os.WriteFile(filepath.Join(repoDir, "file.txt"), []byte("hi\n"), 0o600); err != nil {
		t.Fatalf("write file: %v", err)
	}
	runGit(t, repoDir, "add", "file.txt")
	runGit(t, repoDir, "commit", "-m", "initial")
	runGit(t, repoDir, "remote", "add", "origin", "ssh://example.invalid/repo.git")

	pidFile := filepath.Join(t.TempDir(), "transport.pid")
	scriptPath := filepath.Join(t.TempDir(), "fake-ssh.sh")
	script := "#!/bin/sh\n" +
		"echo $$ > " + pidFile + "\n" +
		"exec sleep 300\n"
	if err := os.WriteFile(scriptPath, []byte(script), 0o600); err != nil {
		t.Fatalf("write fake ssh script: %v", err)
	}
	if err := os.Chmod(scriptPath, 0o755); err != nil { //nolint:gosec
		t.Fatalf("chmod fake ssh script: %v", err)
	}
	t.Setenv("GIT_SSH_COMMAND", scriptPath)

	g := newTestGit()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	// The error is expected: the push cannot complete against the fake
	// transport. Only the process teardown is under test.
	_ = g.runCmd(ctx, repoDir, "push", "origin", "HEAD")

	pid := waitForTransportPID(t, pidFile)
	if pid <= 0 {
		t.Fatalf("transport never recorded its pid in %s", pidFile)
	}

	deadline := time.Now().Add(3 * time.Second)
	for {
		if processGone(pid) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("ssh transport pid %d survived the cancelled git command", pid)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// runGit runs a local-only git command in dir and fails the test on error.
func runGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
}

// waitForTransportPID polls for the pid file the fake transport writes and
// returns the recorded pid, or 0 when it never appears.
func waitForTransportPID(t *testing.T, path string) int {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		data, err := os.ReadFile(path)
		if err == nil {
			pid, convErr := strconv.Atoi(strings.TrimSpace(string(data)))
			if convErr == nil {
				return pid
			}
		}
		if time.Now().After(deadline) {
			return 0
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// processGone reports whether pid has terminated: either the kernel no longer
// knows it (ESRCH, reaped) or it is a zombie waiting to be reaped by PID 1.
func processGone(pid int) bool {
	if err := syscall.Kill(pid, 0); err != nil {
		return err == syscall.ESRCH
	}
	data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return true
	}
	fields := strings.Fields(string(data))
	return len(fields) > 2 && fields[2] == "Z"
}
