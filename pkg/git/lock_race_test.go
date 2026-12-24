// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package git_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/bborbe/git-rest/pkg/git"
)

// raceRuns is the number of iterations every race subtest performs.
const raceRuns = 20

var (
	raceBinaryOnce sync.Once
	raceBinaryPath string
	raceBinaryDir  string
	errRaceBinary  error
)

// TestMain owns the single built git-rest binary directory for the package.
func TestMain(m *testing.M) {
	code := m.Run()
	if raceBinaryDir != "" {
		_ = os.RemoveAll(raceBinaryDir)
	}
	os.Exit(code)
}

// lockRaceBinary builds the git-rest binary once per test binary under the
// package directory (os.TempDir may be mounted noexec) and returns its path.
func lockRaceBinary(t *testing.T) string {
	t.Helper()
	raceBinaryOnce.Do(buildLockRaceBinary)
	if errRaceBinary != nil {
		t.Fatalf("build git-rest binary: %v", errRaceBinary)
	}
	return raceBinaryPath
}

// buildLockRaceBinary builds the git-rest binary into a package-local temp dir.
func buildLockRaceBinary() {
	dir, err := os.MkdirTemp(".", ".gitrest-testbin-")
	if err != nil {
		errRaceBinary = fmt.Errorf("create binary dir: %w", err)
		return
	}
	dir, err = filepath.Abs(dir)
	if err != nil {
		errRaceBinary = fmt.Errorf("resolve binary dir: %w", err)
		return
	}
	raceBinaryDir = dir
	repoRoot, err := filepath.Abs("../..")
	if err != nil {
		errRaceBinary = fmt.Errorf("resolve repository root: %w", err)
		return
	}
	if _, err := os.Stat(filepath.Join(repoRoot, "go.mod")); err != nil {
		errRaceBinary = fmt.Errorf("go.mod not found in %s: %w", repoRoot, err)
		return
	}
	bin := filepath.Join(dir, "git-rest")
	cmd := exec.Command("go", "build", "-mod=mod", "-o", bin, ".")
	cmd.Dir = repoRoot
	out, err := cmd.CombinedOutput()
	if err != nil {
		errRaceBinary = fmt.Errorf("go build: %w: %s", err, out)
		return
	}
	raceBinaryPath = bin
}

// TestLockRace runs the two-instance lock race harness. Each subtest performs
// raceRuns iterations and prints one line per run.
//
// The spec's "paused" scenario is interpreted as the coalesce pause: an
// instance runs with a long coalesce delay and max-delay, ordinary writes stay
// queued (staged, not flushed) while lock take and release commits reach the
// remote, and the shutdown flusher delivers the queued writes on SIGTERM.
func TestLockRace(t *testing.T) {
	t.Run("SameTask", testLockRaceSameTask)
	t.Run("SamePRKey", testLockRaceSamePRKey)
	t.Run("LostReply", testLockRaceLostReply)
	t.Run("ConcurrentOrdinaryWrite", testLockRaceConcurrentOrdinaryWrite)
	t.Run("Paused", testLockRacePaused)
}

// lockRaceFixture is one bare remote with a seed clone, two served clones and
// a competing-writer clone.
type lockRaceFixture struct {
	bare      string
	seed      string
	cloneA    string
	cloneB    string
	competing string
	branch    string
}

// newLockRaceFixture creates the shared bare remote and clones.
func newLockRaceFixture(t *testing.T) *lockRaceFixture {
	t.Helper()
	root := t.TempDir()
	bare := filepath.Join(root, "origin.git")
	mustGit(t, root, "init", "--bare", bare)
	seed := filepath.Join(root, "seed")
	mustGit(t, root, "init", seed)
	configureClaimIdentity(t, seed)
	mustGit(t, seed, "checkout", "-b", "main")
	writeRaceFile(t, seed, "25 Tasks/task.md", taskFileContent("Task", "task body"))
	writeRaceFile(t, seed, "25 Tasks/other.md", taskFileContent("Other", "other body"))
	mustGit(t, seed, "add", "-A")
	mustGit(t, seed, "commit", "-m", "init")
	mustGit(t, seed, "remote", "add", "origin", bare)
	mustGit(t, seed, "push", "origin", "main")
	mustGit(t, bare, "symbolic-ref", "HEAD", "refs/heads/main")
	fx := &lockRaceFixture{
		bare:      bare,
		seed:      seed,
		cloneA:    filepath.Join(root, "clone-a"),
		cloneB:    filepath.Join(root, "clone-b"),
		competing: filepath.Join(root, "clone-competing"),
	}
	for _, clone := range []string{fx.cloneA, fx.cloneB, fx.competing} {
		mustGit(t, root, "clone", bare, clone)
		configureClaimIdentity(t, clone)
	}
	fx.branch = strings.TrimSpace(mustGit(t, fx.cloneA, "symbolic-ref", "--short", "HEAD"))
	return fx
}

// taskFileContent renders a task file with frontmatter and a body.
func taskFileContent(title, body string) string {
	return "---\ntitle: " + title +
		"\nstatus: in_progress\nphase: execution\n---\n\n# " + title +
		"\n\nintro line\n\n" + body + "\n"
}

// writeRaceFile writes content to path under dir, creating parent directories.
func writeRaceFile(t *testing.T, dir, path, content string) {
	t.Helper()
	fullPath := filepath.Join(dir, path)
	if err := os.MkdirAll(filepath.Dir(fullPath), 0o750); err != nil {
		t.Fatalf("mkdir %s: %v", path, err)
	}
	if err := os.WriteFile(fullPath, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

// pushRemoteFile syncs the seed clone to the remote head, then writes,
// commits and pushes path. Every lock take advances the remote branch, so the
// seed must sync first or its push is rejected as non-fast-forward.
func pushRemoteFile(t *testing.T, seed, bare, path, content string) {
	t.Helper()
	branch := strings.TrimSpace(mustGit(t, bare, "symbolic-ref", "--short", "HEAD"))
	mustGit(t, seed, "fetch", "origin")
	mustGit(t, seed, "reset", "--hard", "origin/"+branch)
	writeRaceFile(t, seed, path, content)
	mustGit(t, seed, "add", "-A")
	mustGit(t, seed, "commit", "-m", "test: add "+path)
	mustGit(t, seed, "push", "origin", branch)
}

// syncCloneToRemote fast-forwards clone's branch and working tree to the
// remote head.
func syncCloneToRemote(t *testing.T, clone, branch string) {
	t.Helper()
	mustGit(t, clone, "fetch", "origin")
	mustGit(t, clone, "reset", "--hard", "origin/"+branch)
}

// branchHead returns the clone's local branch head SHA.
func branchHead(t *testing.T, clone, branch string) string {
	t.Helper()
	return strings.TrimSpace(mustGit(t, clone, "rev-parse", branch))
}

// remoteLockFields reads and parses the lock fields of path on the remote.
func remoteLockFields(t *testing.T, fx *lockRaceFixture, path string) git.LockFields {
	t.Helper()
	content := mustGit(t, fx.bare, "show", fx.branch+":"+path)
	fields, _, err := git.ParseLockFieldsForTest([]byte(content))
	if err != nil {
		t.Fatalf("parse remote %s: %v", path, err)
	}
	return fields
}

// branchFileContains reports whether path on clone's branch contains needle.
func branchFileContains(clone, branch, path, needle string) bool {
	cmd := exec.Command("git", "-C", clone, "show", branch+":"+path)
	out, err := cmd.Output()
	if err != nil {
		return false
	}
	return strings.Contains(string(out), needle)
}

// remoteFileExists reports whether path exists at branch on the remote.
func remoteFileExists(bare, branch, path string) bool {
	return exec.Command("git", "-C", bare, "cat-file", "-e", branch+":"+path).Run() == nil
}

// gitShim installs a PATH-first git wrapper that logs every push invocation
// and its exit status, and supports the LostReply interception modes.
type gitShim struct {
	dir      string
	pushLog  string
	modeFile string
}

// newGitShim writes the shim script into a package-local temp directory.
func newGitShim(t *testing.T) *gitShim {
	t.Helper()
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatalf("locate git: %v", err)
	}
	dir, err := os.MkdirTemp(".", ".gitrest-shim-")
	if err != nil {
		t.Fatalf("create shim dir: %v", err)
	}
	dir, err = filepath.Abs(dir)
	if err != nil {
		t.Fatalf("resolve shim dir: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	shim := &gitShim{
		dir:      dir,
		pushLog:  filepath.Join(dir, "push.log"),
		modeFile: filepath.Join(dir, "mode.sh"),
	}
	script := "#!/bin/sh\n" +
		"REAL_GIT=" + shellQuote(realGit) + "\n" +
		"PUSH_LOG=" + shellQuote(shim.pushLog) + "\n" +
		"MODE_FILE=" + shellQuote(shim.modeFile) + "\n" +
		"if [ \"$1\" != \"push\" ]; then\n" +
		"  exec \"$REAL_GIT\" \"$@\"\n" +
		"fi\n" +
		"MODE=pass\n" +
		"if [ -f \"$MODE_FILE\" ]; then\n" +
		"  . \"$MODE_FILE\"\n" +
		"fi\n" +
		"if [ \"$MODE\" = \"own-landed\" ]; then\n" +
		"  \"$REAL_GIT\" \"$@\"\n" +
		"  status=$?\n" +
		"  printf 'status=%s %s\\n' \"$status\" \"$*\" >> \"$PUSH_LOG\"\n" +
		"  echo \"fatal: the remote end hung up unexpectedly\" >&2\n" +
		"  exit 1\n" +
		"fi\n" +
		"if [ \"$MODE\" = \"competing\" ]; then\n" +
		"  \"$REAL_GIT\" -C \"$COMPETING_CLONE\" push origin " +
		"\"$COMPETING_SHA:refs/heads/$BRANCH\" >/dev/null 2>&1\n" +
		"  printf 'status=1 push %s\\n' \"$*\" >> \"$PUSH_LOG\"\n" +
		"  echo \"fatal: the remote end hung up unexpectedly\" >&2\n" +
		"  exit 1\n" +
		"fi\n" +
		"if [ \"$MODE\" = \"no-lock-fields\" ]; then\n" +
		"  printf 'status=1 push %s\\n' \"$*\" >> \"$PUSH_LOG\"\n" +
		"  echo \"fatal: the remote end hung up unexpectedly\" >&2\n" +
		"  exit 1\n" +
		"fi\n" +
		"\"$REAL_GIT\" \"$@\"\n" +
		"status=$?\n" +
		"printf 'status=%s %s\\n' \"$status\" \"$*\" >> \"$PUSH_LOG\"\n" +
		"exit $status\n"
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0o755); err != nil {
		t.Fatalf("write git shim: %v", err)
	}
	return shim
}

// setMode rewrites the shim's mode file.
func (s *gitShim) setMode(t *testing.T, content string) {
	t.Helper()
	if err := os.WriteFile(s.modeFile, []byte(content), 0o600); err != nil {
		t.Fatalf("write shim mode file: %v", err)
	}
}

// truncatePushLog resets the shim push log.
func truncatePushLog(t *testing.T, shim *gitShim) {
	t.Helper()
	if err := os.WriteFile(shim.pushLog, nil, 0o600); err != nil {
		t.Fatalf("reset push log: %v", err)
	}
}

// readPushLogLines returns the shim push log lines.
func readPushLogLines(t *testing.T, shim *gitShim) []string {
	t.Helper()
	data, err := os.ReadFile(shim.pushLog)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatalf("read push log: %v", err)
	}
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" {
		return nil
	}
	return strings.Split(trimmed, "\n")
}

// pushInvocationCount returns the number of push invocations logged.
func pushInvocationCount(t *testing.T, shim *gitShim) int {
	t.Helper()
	return len(readPushLogLines(t, shim))
}

// rejectedPushCount returns the number of push invocations with a non-zero
// exit status.
func rejectedPushCount(t *testing.T, shim *gitShim) int {
	t.Helper()
	count := 0
	for _, line := range readPushLogLines(t, shim) {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		if fields[0] != "status=0" {
			count++
		}
	}
	return count
}

var pushRefspecSHA = regexp.MustCompile(`([0-9a-f]{40}):refs/heads/`)

// rejectedSHA returns the commit SHA from the first rejected push log line.
func rejectedSHA(t *testing.T, shim *gitShim) string {
	t.Helper()
	for _, line := range readPushLogLines(t, shim) {
		fields := strings.Fields(line)
		if len(fields) == 0 || fields[0] == "status=0" {
			continue
		}
		if match := pushRefspecSHA.FindStringSubmatch(line); match != nil {
			return match[1]
		}
	}
	t.Fatalf("no rejected push SHA in %s", shim.pushLog)
	return ""
}

// gitRestInstance is one running git-rest binary.
type gitRestInstance struct {
	cluster string
	branch  string
	baseURL string
	client  *http.Client
	logs    *syncBuffer
	cmd     *exec.Cmd
	done    chan error
	waitMu  sync.Mutex
	waited  bool
	exitErr error
	kill    sync.Once
}

// gitRestInstanceOptions configures one git-rest process.
type gitRestInstanceOptions struct {
	clone         string
	cluster       string
	coalesce      bool
	coalesceDelay string
	coalesceMax   string
	shim          *gitShim
}

// startGitRestInstance starts git-rest against opts.clone and waits for /healthz.
func startGitRestInstance(t *testing.T, opts gitRestInstanceOptions) *gitRestInstance {
	t.Helper()
	bin := lockRaceBinary(t)
	port := freePort(t)
	cmd := exec.Command(bin, buildInstanceArgs(t, opts, port)...)
	env := os.Environ()
	if opts.shim != nil {
		env = withPathPrefix(env, opts.shim.dir)
	}
	cmd.Env = env
	logs := &syncBuffer{}
	cmd.Stdout = logs
	cmd.Stderr = logs
	if err := cmd.Start(); err != nil {
		t.Fatalf("start git-rest: %v", err)
	}
	inst := &gitRestInstance{
		cluster: opts.cluster,
		branch:  strings.TrimSpace(mustGit(t, opts.clone, "symbolic-ref", "--short", "HEAD")),
		baseURL: fmt.Sprintf("http://127.0.0.1:%d", port),
		client:  &http.Client{Timeout: 30 * time.Second},
		logs:    logs,
		cmd:     cmd,
		done:    make(chan error, 1),
	}
	go func() { inst.done <- cmd.Wait() }()
	t.Cleanup(inst.stop)
	inst.waitHealthy(t)
	return inst
}

// buildInstanceArgs renders the git-rest flags for one test instance.
func buildInstanceArgs(t *testing.T, opts gitRestInstanceOptions, port int) []string {
	t.Helper()
	delay := opts.coalesceDelay
	if delay == "" {
		delay = "1ms"
	}
	maxDelay := opts.coalesceMax
	if maxDelay == "" {
		maxDelay = "1ms"
	}
	return []string{
		"--repo=" + opts.clone,
		"--listen=127.0.0.1:" + strconv.Itoa(port),
		"--lock-enabled=true",
		"--cluster=" + opts.cluster,
		"--pull-interval=1h",
		"--pull-timeout=10s",
		"--write-coalesce=" + strconv.FormatBool(opts.coalesce),
		"--write-coalesce-delay=" + delay,
		"--write-coalesce-max-delay=" + maxDelay,
	}
}

// freePort reserves and releases a free local TCP port.
func freePort(t *testing.T) int {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen for free port: %v", err)
	}
	addr, ok := listener.Addr().(*net.TCPAddr)
	if !ok {
		_ = listener.Close()
		t.Fatalf("unexpected listener address type %T", listener.Addr())
	}
	port := addr.Port
	if err := listener.Close(); err != nil {
		t.Fatalf("close free port listener: %v", err)
	}
	return port
}

// withPathPrefix prepends prefix to the PATH entry of env.
func withPathPrefix(env []string, prefix string) []string {
	out := make([]string, 0, len(env))
	for _, entry := range env {
		if strings.HasPrefix(entry, "PATH=") {
			out = append(
				out,
				"PATH="+prefix+string(os.PathListSeparator)+strings.TrimPrefix(entry, "PATH="),
			)
			continue
		}
		out = append(out, entry)
	}
	return out
}

// waitHealthy polls /healthz until 200 or the 10s deadline.
func (inst *gitRestInstance) waitHealthy(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		req, err := http.NewRequestWithContext(
			ctx,
			http.MethodGet,
			inst.baseURL+"/healthz",
			nil,
		)
		if err == nil {
			resp, doErr := inst.client.Do(req)
			if doErr == nil {
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
				if resp.StatusCode == http.StatusOK {
					cancel()
					return
				}
			}
		}
		cancel()
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("git-rest on %s not healthy; logs:\n%s", inst.baseURL, inst.logs.String())
}

// stop kills the process if still running and waits for exit. It is
// idempotent so cleanup after an explicit SIGTERM wait never calls Wait twice.
func (inst *gitRestInstance) stop() {
	inst.kill.Do(func() {
		if inst.cmd.Process != nil {
			_ = inst.cmd.Process.Kill()
		}
	})
	_ = inst.waitExit(15 * time.Second)
}

// waitExit waits once for the process to exit, caching the result.
func (inst *gitRestInstance) waitExit(timeout time.Duration) error {
	inst.waitMu.Lock()
	defer inst.waitMu.Unlock()
	if inst.waited {
		return inst.exitErr
	}
	select {
	case err := <-inst.done:
		inst.waited = true
		inst.exitErr = err
		return err
	case <-time.After(timeout):
		return fmt.Errorf("process did not exit within %s", timeout)
	}
}

// terminate sends SIGTERM and waits up to 15s for the process to exit.
func (inst *gitRestInstance) terminate(t *testing.T) {
	t.Helper()
	if err := inst.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("signal SIGTERM: %v", err)
	}
	if err := inst.waitExit(15 * time.Second); err != nil {
		t.Fatalf("after SIGTERM: %v; logs:\n%s", err, inst.logs.String())
	}
}

// apiResponse is one decoded HTTP response from git-rest.
type apiResponse struct {
	StatusCode     int
	LockID         string
	LockValidUntil string
	HeadSHA        string
	ErrorCode      string
	ErrorMessage   string
	Raw            []byte
}

// lockPathURL builds the URL for a lock endpoint path.
func lockPathURL(base, path string) string {
	u := &url.URL{Path: "/api/v1/locks/" + path}
	return base + u.String()
}

// filePathURL builds the URL for a file endpoint path.
func filePathURL(base, path string) string {
	u := &url.URL{Path: "/api/v1/files/" + path}
	return base + u.String()
}

// doTake sends POST /api/v1/locks/{path}.
func doTake(inst *gitRestInstance, path string, lockRequest git.LockRequest) (apiResponse, error) {
	body, err := json.Marshal(lockRequest)
	if err != nil {
		return apiResponse{}, err
	}
	return doRequest(
		inst.client,
		http.MethodPost,
		lockPathURL(inst.baseURL, path),
		body,
		"application/json",
	)
}

// doRelease sends DELETE /api/v1/locks/{path}?lock_id=<id>.
func doRelease(inst *gitRestInstance, path, lockID string) (apiResponse, error) {
	parsed, err := url.Parse(lockPathURL(inst.baseURL, path))
	if err != nil {
		return apiResponse{}, err
	}
	query := parsed.Query()
	query.Set("lock_id", lockID)
	parsed.RawQuery = query.Encode()
	return doRequest(inst.client, http.MethodDelete, parsed.String(), nil, "")
}

// doPostFile sends POST /api/v1/files/{path} with a raw body.
func doPostFile(
	inst *gitRestInstance,
	path string,
	content []byte,
) (apiResponse, error) {
	return doRequest(
		inst.client,
		http.MethodPost,
		filePathURL(inst.baseURL, path),
		content,
		"application/octet-stream",
	)
}

// doRequest performs one HTTP request and decodes the known JSON fields.
func doRequest(
	client *http.Client,
	method, rawURL string,
	body []byte,
	contentType string,
) (apiResponse, error) {
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, rawURL, reader)
	if err != nil {
		return apiResponse{}, err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := client.Do(req)
	if err != nil {
		return apiResponse{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return apiResponse{}, err
	}
	out := apiResponse{StatusCode: resp.StatusCode, Raw: data}
	var payload struct {
		LockID         string `json:"lock_id"`
		LockValidUntil string `json:"lock_valid_until"`
		HeadSHA        string `json:"head_sha"`
		Error          *struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(data, &payload) == nil {
		out.LockID = payload.LockID
		out.LockValidUntil = payload.LockValidUntil
		out.HeadSHA = payload.HeadSHA
		if payload.Error != nil {
			out.ErrorCode = payload.Error.Code
			out.ErrorMessage = payload.Error.Message
		}
	}
	return out, nil
}

// getMetrics scrapes /metrics from inst.
func getMetrics(inst *gitRestInstance) (string, error) {
	resp, err := inst.client.Get(inst.baseURL + "/metrics")
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", err
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("metrics status %d", resp.StatusCode)
	}
	return string(data), nil
}

// takeCall is one outcome of a concurrent request pair.
type takeCall struct {
	res apiResponse
	err error
}

// runConcurrentCalls runs first and second concurrently and returns both.
func runConcurrentCalls(
	first, second func() (apiResponse, error),
) (takeCall, takeCall) {
	var out [2]takeCall
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		out[0].res, out[0].err = first()
	}()
	go func() {
		defer wg.Done()
		out[1].res, out[1].err = second()
	}()
	wg.Wait()
	return out[0], out[1]
}

// assertCallOK fails when a concurrent request returned a transport error.
func assertCallOK(t *testing.T, role string, call takeCall) {
	t.Helper()
	if call.err != nil {
		t.Fatalf("%s request failed: %v", role, call.err)
	}
}

// raceTakeRequest builds a complete take body with all five fields.
func raceTakeRequest(id string, keys []string) git.LockRequest {
	return git.LockRequest{
		LockCluster:    "nuke",
		LockJob:        "job-1",
		LockID:         id,
		LockValidUntil: time.Now().UTC().Add(10 * time.Minute).Format(time.RFC3339),
		LockKeys:       keys,
	}
}

// classifyRace asserts one 200 and one 409 and returns the winner role.
func classifyRace(
	t *testing.T,
	resA, resB apiResponse,
) (string, apiResponse) {
	t.Helper()
	if resA.StatusCode == http.StatusOK && resB.StatusCode == http.StatusConflict {
		assertConflictCode(t, resB)
		return "A", resB
	}
	if resB.StatusCode == http.StatusOK && resA.StatusCode == http.StatusConflict {
		assertConflictCode(t, resA)
		return "B", resA
	}
	t.Fatalf(
		"expected one 200 and one 409, got A=%d (%s) B=%d (%s)",
		resA.StatusCode,
		resA.Raw,
		resB.StatusCode,
		resB.Raw,
	)
	return "", apiResponse{}
}

// assertConflictCode checks the 409 error code is LOCK_HELD or LOCK_CONFLICT.
func assertConflictCode(t *testing.T, res apiResponse) {
	t.Helper()
	if res.ErrorCode != "LOCK_HELD" && res.ErrorCode != "LOCK_CONFLICT" {
		t.Fatalf("409 error.code = %q, want LOCK_HELD or LOCK_CONFLICT", res.ErrorCode)
	}
}

// testLockRaceSameTask runs the same-task race, measuring the lock-attempt
// counter around the first run.
func testLockRaceSameTask(t *testing.T) {
	fx := newLockRaceFixture(t)
	shimA := newGitShim(t)
	shimB := newGitShim(t)
	instA := startGitRestInstance(t, gitRestInstanceOptions{
		clone: fx.cloneA, cluster: "race-cluster", coalesce: false, shim: shimA,
	})
	instB := startGitRestInstance(t, gitRestInstanceOptions{
		clone: fx.cloneB, cluster: "race-cluster", coalesce: false, shim: shimB,
	})
	for run := 1; run <= raceRuns; run++ {
		if run == 1 {
			runMeasuredSameTaskRace(t, fx, instA, instB, shimA, shimB, run)
			continue
		}
		runSameTaskRace(t, fx, instA, instB, shimA, shimB, run)
	}
}

// runMeasuredSameTaskRace wraps one race run with before/after metrics and
// asserts the summed lock-attempt counter delta matches the observed outcomes.
func runMeasuredSameTaskRace(
	t *testing.T,
	fx *lockRaceFixture,
	instA, instB *gitRestInstance,
	shimA, shimB *gitShim,
	run int,
) {
	t.Helper()
	beforeA := readInstanceLockMetrics(t, instA)
	beforeB := readInstanceLockMetrics(t, instB)
	runSameTaskRace(t, fx, instA, instB, shimA, shimB, run)
	afterA := readInstanceLockMetrics(t, instA)
	afterB := readInstanceLockMetrics(t, instB)
	rejected := rejectedPushCount(t, shimA) + rejectedPushCount(t, shimB)
	assertSameTaskCounterDeltas(t, beforeA, beforeB, afterA, afterB, rejected, 0)
}

// runSameTaskRace performs one same-task race iteration.
func runSameTaskRace(
	t *testing.T,
	fx *lockRaceFixture,
	instA, instB *gitRestInstance,
	shimA, shimB *gitShim,
	run int,
) {
	t.Helper()
	path := fmt.Sprintf("25 Tasks/race-%d.md", run)
	key := fmt.Sprintf("task/race-%d", run)
	pushRemoteFile(
		t,
		fx.seed,
		fx.bare,
		path,
		taskFileContent(fmt.Sprintf("Race %d", run), fmt.Sprintf("race body %d", run)),
	)
	preHeadA := branchHead(t, fx.cloneA, fx.branch)
	preHeadB := branchHead(t, fx.cloneB, fx.branch)
	reqA := raceTakeRequest(fmt.Sprintf("lock-a-%d", run), []string{key})
	reqB := raceTakeRequest(fmt.Sprintf("lock-b-%d", run), []string{key})
	truncatePushLog(t, shimA)
	truncatePushLog(t, shimB)
	callA, callB := runConcurrentCalls(
		func() (apiResponse, error) { return doTake(instA, path, reqA) },
		func() (apiResponse, error) { return doTake(instB, path, reqB) },
	)
	assertCallOK(t, "A", callA)
	assertCallOK(t, "B", callB)
	winnerRole, loserRes := classifyRace(t, callA.res, callB.res)
	winnerID, loserID := reqA.LockID, reqB.LockID
	winnerRes := callA.res
	loserClone, loserShim, preHead := fx.cloneB, shimB, preHeadB
	if winnerRole == "B" {
		winnerID, loserID = reqB.LockID, reqA.LockID
		winnerRes = callB.res
		loserClone, loserShim, preHead = fx.cloneA, shimA, preHeadA
	}
	if winnerRes.LockID != winnerID {
		t.Fatalf("run %d winner lock_id = %q, want %q", run, winnerRes.LockID, winnerID)
	}
	loserSHA := assertLoserInvariants(
		t, fx, loserClone, loserShim, path, preHead, winnerID, loserID,
	)
	fmt.Printf(
		"run=%d winner=%s loser_status=%d winner_lock_id=%s loser_sha=%s\n",
		run,
		winnerRole,
		loserRes.StatusCode,
		winnerID,
		loserSHA,
	)
}

// assertLoserInvariants asserts the loser left no lock on any ref, reflog or
// remote, and returns the loser's rejected commit SHA.
func assertLoserInvariants(
	t *testing.T,
	fx *lockRaceFixture,
	loserClone string,
	loserShim *gitShim,
	path, preHead, winnerID, loserID string,
) string {
	t.Helper()
	fields := remoteLockFields(t, fx, path)
	if fields.LockID != winnerID {
		t.Fatalf("remote lock_id = %q, want winner %q", fields.LockID, winnerID)
	}
	remoteContent := mustGit(t, fx.bare, "show", fx.branch+":"+path)
	if strings.Contains(remoteContent, loserID) {
		t.Fatalf("remote carries loser lock_id %q", loserID)
	}
	if got := branchHead(t, loserClone, fx.branch); got != preHead {
		t.Fatalf("loser branch head = %s, want pre-run %s", got, preHead)
	}
	if branchFileContains(loserClone, fx.branch, path, loserID) {
		t.Fatalf("loser branch carries loser lock_id %q", loserID)
	}
	loserSHA := rejectedSHA(t, loserShim)
	// Git's receive-pack unpacks a concurrent push before the ref transaction
	// fails, so the rejected commit can remain in the remote object store as an
	// unreachable object. The invariant is that no remote ref or history names
	// it, so assert it is reachable from no ref on the remote.
	remoteRefs := mustGit(t, fx.bare, "for-each-ref")
	if strings.Contains(remoteRefs, loserSHA) {
		t.Fatalf("loser rejected commit %s appears in a remote ref:\n%s", loserSHA, remoteRefs)
	}
	remoteHistory := mustGit(t, fx.bare, "rev-list", "--all")
	if strings.Contains(remoteHistory, loserSHA) {
		t.Fatalf("loser rejected commit %s is reachable from a remote ref", loserSHA)
	}
	reflog := mustGit(t, loserClone, "reflog", "show", fx.branch)
	if strings.Contains(reflog, loserSHA) {
		t.Fatalf("loser reflog names rejected commit %s:\n%s", loserSHA, reflog)
	}
	if strings.Contains(reflog, "git-rest: lock") {
		t.Fatalf("loser reflog names a git-rest: lock commit:\n%s", reflog)
	}
	grep := strings.TrimSpace(
		mustGit(t, loserClone, "log", fx.branch, "--grep", "git-rest: lock"),
	)
	if grep != "" {
		t.Fatalf("loser branch log has a git-rest: lock commit:\n%s", grep)
	}
	return loserSHA
}

var (
	lockAttemptMetricLine = regexp.MustCompile(
		`^git_rest_lock_attempts_total\{(.*)\}\s+([0-9eE+.\-]+)$`,
	)
	promLabelPair = regexp.MustCompile(`([a-zA-Z_][a-zA-Z0-9_]*)="((?:[^"\\]|\\.)*)"`)
)

// readInstanceLockMetrics scrapes and parses inst's lock-attempt counter.
func readInstanceLockMetrics(t *testing.T, inst *gitRestInstance) map[string]float64 {
	t.Helper()
	body, err := getMetrics(inst)
	if err != nil {
		t.Fatalf("read metrics from %s: %v", inst.baseURL, err)
	}
	return parseLockAttemptMetrics(t, body, inst.cluster, inst.branch)
}

// parseLockAttemptMetrics parses the five lock-attempt result values matching
// cluster and branch, matching labels by name rather than order.
func parseLockAttemptMetrics(
	t *testing.T,
	body, cluster, branch string,
) map[string]float64 {
	t.Helper()
	out := map[string]float64{}
	for _, line := range strings.Split(body, "\n") {
		line = strings.TrimSpace(line)
		match := lockAttemptMetricLine.FindStringSubmatch(line)
		if match == nil {
			continue
		}
		labels := map[string]string{}
		for _, pair := range promLabelPair.FindAllStringSubmatch(match[1], -1) {
			labels[pair[1]] = pair[2]
		}
		if labels["cluster"] != cluster || labels["branch"] != branch {
			continue
		}
		value, err := strconv.ParseFloat(match[2], 64)
		if err != nil {
			t.Fatalf("parse lock-attempt metric value %q: %v", match[2], err)
		}
		out[labels["result"]] += value
	}
	return out
}

// sumMetrics adds two per-result metric maps.
func sumMetrics(first, second map[string]float64) map[string]float64 {
	out := map[string]float64{}
	for key, value := range first {
		out[key] += value
	}
	for key, value := range second {
		out[key] += value
	}
	return out
}

// assertSameTaskCounterDeltas asserts the summed counter delta equals the
// outcomes the measured run produced, and prints the per-result deltas.
func assertSameTaskCounterDeltas(
	t *testing.T,
	beforeA, beforeB, afterA, afterB map[string]float64,
	rejectedPushes, lostReplies int,
) {
	t.Helper()
	before := sumMetrics(beforeA, beforeB)
	after := sumMetrics(afterA, afterB)
	won := after["won"] - before["won"]
	rejected := after["rejected"] - before["rejected"]
	held := after["held"] - before["held"]
	exhausted := after["exhausted"] - before["exhausted"]
	lost := after["lost_reply"] - before["lost_reply"]
	if won != 1 {
		t.Fatalf("won delta = %v, want 1", won)
	}
	if held+exhausted != 1 {
		t.Fatalf("held+exhausted delta = %v, want 1", held+exhausted)
	}
	if rejected != float64(rejectedPushes) {
		t.Fatalf(
			"rejected delta = %v, want %d rejected push attempts",
			rejected,
			rejectedPushes,
		)
	}
	if lost != float64(lostReplies) {
		t.Fatalf("lost_reply delta = %v, want %d", lost, lostReplies)
	}
	total := won + rejected + held + exhausted + lost
	want := float64(1 + 1 + rejectedPushes + lostReplies)
	if total != want {
		t.Fatalf("total counter delta = %v, want %v", total, want)
	}
	fmt.Printf(
		"counter deltas: won=%.0f rejected=%.0f held=%.0f exhausted=%.0f "+
			"lost_reply=%.0f total=%.0f rejected_pushes=%d\n",
		won,
		rejected,
		held,
		exhausted,
		lost,
		total,
		rejectedPushes,
	)
}

// testLockRaceSamePRKey runs the same-PR-key race.
func testLockRaceSamePRKey(t *testing.T) {
	fx := newLockRaceFixture(t)
	instA := startGitRestInstance(t, gitRestInstanceOptions{
		clone: fx.cloneA, cluster: "race-pr", coalesce: false,
	})
	instB := startGitRestInstance(t, gitRestInstanceOptions{
		clone: fx.cloneB, cluster: "race-pr", coalesce: false,
	})
	for run := 1; run <= raceRuns; run++ {
		samePRKeyRun(t, fx, instA, instB, run)
	}
}

// samePRKeyRun performs one same-PR-key race iteration.
func samePRKeyRun(
	t *testing.T,
	fx *lockRaceFixture,
	instA, instB *gitRestInstance,
	run int,
) {
	t.Helper()
	pathA := fmt.Sprintf("25 Tasks/pr-a-%d.md", run)
	pathB := fmt.Sprintf("25 Tasks/pr-b-%d.md", run)
	pushRemoteFile(t, fx.seed, fx.bare, pathA, taskFileContent(fmt.Sprintf("PR A %d", run), "a"))
	pushRemoteFile(t, fx.seed, fx.bare, pathB, taskFileContent(fmt.Sprintf("PR B %d", run), "b"))
	key := fmt.Sprintf("pr/owner/repo/%d", run)
	reqA := raceTakeRequest(fmt.Sprintf("lock-a-%d", run), []string{key})
	reqB := raceTakeRequest(fmt.Sprintf("lock-b-%d", run), []string{key})
	callA, callB := runConcurrentCalls(
		func() (apiResponse, error) { return doTake(instA, pathA, reqA) },
		func() (apiResponse, error) { return doTake(instB, pathB, reqB) },
	)
	assertCallOK(t, "A", callA)
	assertCallOK(t, "B", callB)
	winnerRole, loserRes := classifyRace(t, callA.res, callB.res)
	winnerPath, loserPath := pathA, pathB
	winnerID, loserID := reqA.LockID, reqB.LockID
	if winnerRole == "B" {
		winnerPath, loserPath = pathB, pathA
		winnerID, loserID = reqB.LockID, reqA.LockID
	}
	winnerFields := remoteLockFields(t, fx, winnerPath)
	if winnerFields.LockID != winnerID {
		t.Fatalf(
			"run %d remote winner %s lock_id = %q, want %q",
			run,
			winnerPath,
			winnerFields.LockID,
			winnerID,
		)
	}
	loserFields := remoteLockFields(t, fx, loserPath)
	if loserFields.LockID != "" || len(loserFields.LockKeys) != 0 {
		t.Fatalf("run %d remote loser %s carries lock fields: %+v", run, loserPath, loserFields)
	}
	loserContent := mustGit(t, fx.bare, "show", fx.branch+":"+loserPath)
	if strings.Contains(loserContent, loserID) {
		t.Fatalf("run %d remote loser %s names loser lock id %q", run, loserPath, loserID)
	}
	fmt.Printf(
		"run=%d winner=%s loser_status=%d key=%s\n",
		run,
		winnerRole,
		loserRes.StatusCode,
		key,
	)
}

// testLockRaceLostReply runs the lost-push-reply race cycling the three cases.
func testLockRaceLostReply(t *testing.T) {
	fx := newLockRaceFixture(t)
	shim := newGitShim(t)
	inst := startGitRestInstance(t, gitRestInstanceOptions{
		clone: fx.cloneA, cluster: "race-lost", coalesce: false, shim: shim,
	})
	for run := 1; run <= raceRuns; run++ {
		lostReplyRun(t, fx, inst, shim, run)
	}
}

// lostReplyRun performs one lost-reply iteration.
func lostReplyRun(
	t *testing.T,
	fx *lockRaceFixture,
	inst *gitRestInstance,
	shim *gitShim,
	run int,
) {
	t.Helper()
	path := fmt.Sprintf("25 Tasks/reply-%d.md", run)
	key := fmt.Sprintf("task/reply-%d", run)
	pushRemoteFile(
		t,
		fx.seed,
		fx.bare,
		path,
		taskFileContent(fmt.Sprintf("Reply %d", run), fmt.Sprintf("reply body %d", run)),
	)
	truncatePushLog(t, shim)
	caseName := prepareLostReplyMode(t, fx, shim, path, key, run)
	req := raceTakeRequest(fmt.Sprintf("lock-a-%d", run), []string{key})
	res, err := doTake(inst, path, req)
	if err != nil {
		t.Fatalf("run %d take: %v", run, err)
	}
	branch, wantStatus, wantCode := lostReplyExpectation(caseName)
	if res.StatusCode != wantStatus {
		t.Fatalf(
			"run %d %s status = %d, want %d (body=%s)",
			run,
			caseName,
			res.StatusCode,
			wantStatus,
			res.Raw,
		)
	}
	if wantCode != "" && res.ErrorCode != wantCode {
		t.Fatalf("run %d %s error.code = %q, want %q", run, caseName, res.ErrorCode, wantCode)
	}
	if caseName == "own" && res.LockID != req.LockID {
		t.Fatalf("run %d own lock_id = %q, want %q", run, res.LockID, req.LockID)
	}
	if caseName == "retry" {
		if got := pushInvocationCount(t, shim); got < 1 || got > 5 {
			t.Fatalf("run %d retry push invocations = %d, want 1..5", run, got)
		}
	}
	fmt.Printf(
		"run=%d branch=%s status=%d lock_id=%s\n",
		run,
		branch,
		res.StatusCode,
		res.LockID,
	)
}

// prepareLostReplyMode cycles own-landed, competing-lock and no-lock-fields
// and writes the shim mode file. It returns the case name.
func prepareLostReplyMode(
	t *testing.T,
	fx *lockRaceFixture,
	shim *gitShim,
	path, key string,
	run int,
) string {
	t.Helper()
	switch run % 3 {
	case 1:
		shim.setMode(t, "MODE=own-landed\n")
		return "own"
	case 2:
		sha := createCompetingCommit(t, fx, path, key, run)
		mode := "MODE=competing\n" +
			"COMPETING_CLONE=" + shellQuote(fx.competing) + "\n" +
			"COMPETING_SHA=" + shellQuote(sha) + "\n" +
			"BRANCH=" + shellQuote(fx.branch) + "\n"
		shim.setMode(t, mode)
		return "competing"
	default:
		shim.setMode(t, "MODE=no-lock-fields\n")
		return "retry"
	}
}

// lostReplyExpectation maps a lost-reply case to its expected branch, status
// and error code.
func lostReplyExpectation(caseName string) (string, int, string) {
	switch caseName {
	case "own":
		return "own", http.StatusOK, ""
	case "competing":
		return "competing", http.StatusConflict, "LOCK_HELD"
	default:
		return "retry", http.StatusConflict, "LOCK_CONFLICT"
	}
}

// createCompetingCommit builds an unpushed lock commit for path on the
// competing clone's branch and returns its SHA.
func createCompetingCommit(
	t *testing.T,
	fx *lockRaceFixture,
	path, key string,
	run int,
) string {
	t.Helper()
	syncCloneToRemote(t, fx.competing, fx.branch)
	content := competingLockContent(
		fmt.Sprintf("lock-competing-%d", run),
		key,
		time.Now().UTC().Add(10*time.Minute).Format(time.RFC3339),
	)
	writeRaceFile(t, fx.competing, path, content)
	mustGit(t, fx.competing, "add", "-A")
	mustGit(t, fx.competing, "commit", "-m", fmt.Sprintf("competing lock %d", run))
	return strings.TrimSpace(mustGit(t, fx.competing, "rev-parse", "HEAD"))
}

// competingLockContent renders a task file carrying a live competing lock.
func competingLockContent(id, key, validUntil string) string {
	return "---\ntitle: Competing\nstatus: in_progress\nphase: execution\n" +
		"lock_cluster: \"nuke\"\n" +
		"lock_job: \"job-1\"\n" +
		"lock_id: " + fmt.Sprintf("%q", id) + "\n" +
		"lock_valid_until: " + fmt.Sprintf("%q", validUntil) + "\n" +
		"lock_keys: [" + fmt.Sprintf("%q", key) + "]\n" +
		"---\n\n# Competing\n\nintro line\n\ncompeting body\n"
}

// testLockRaceConcurrentOrdinaryWrite runs the lock-taker vs ordinary-write race.
//
// Discrimination check (2026-12-24): with the pre-race clone sync temporarily
// removed (the stale add/add variant), run 1 failed with
// "run 1 ordinary status = 500 body=... merge origin/main failed: exit status 1"
// and the ordinary marker never reached the remote. With the sync restored,
// all 20 runs passed with the lock fields intact and the ordinary marker
// present on the remote.
func testLockRaceConcurrentOrdinaryWrite(t *testing.T) {
	fx := newLockRaceFixture(t)
	instA := startGitRestInstance(t, gitRestInstanceOptions{
		clone: fx.cloneA, cluster: "race-ordinary", coalesce: false,
	})
	instB := startGitRestInstance(t, gitRestInstanceOptions{
		clone: fx.cloneB, cluster: "race-ordinary", coalesce: false,
	})
	for run := 1; run <= raceRuns; run++ {
		concurrentOrdinaryWriteRun(t, fx, instA, instB, run)
	}
}

// concurrentOrdinaryWriteRun performs one lock-vs-ordinary-write iteration.
func concurrentOrdinaryWriteRun(
	t *testing.T,
	fx *lockRaceFixture,
	instA, instB *gitRestInstance,
	run int,
) {
	t.Helper()
	path := fmt.Sprintf("25 Tasks/race-%d.md", run)
	marker := fmt.Sprintf("ordinary-marker-%d", run)
	title := fmt.Sprintf("Race %d", run)
	pushRemoteFile(t, fx.seed, fx.bare, path, taskFileContent(title, "initial body"))
	syncCloneToRemote(t, fx.cloneA, fx.branch)
	syncCloneToRemote(t, fx.cloneB, fx.branch)
	lockReq := raceTakeRequest(
		fmt.Sprintf("lock-a-%d", run),
		[]string{fmt.Sprintf("task/race-%d", run)},
	)
	ordinaryBody := []byte(taskFileContent(title, marker))
	callLock, callWrite := runConcurrentCalls(
		func() (apiResponse, error) { return doTake(instA, path, lockReq) },
		func() (apiResponse, error) { return doPostFile(instB, path, ordinaryBody) },
	)
	assertCallOK(t, "lock", callLock)
	assertCallOK(t, "ordinary", callWrite)
	if callLock.res.StatusCode != http.StatusOK {
		t.Fatalf("run %d lock status = %d body=%s", run, callLock.res.StatusCode, callLock.res.Raw)
	}
	if callWrite.res.StatusCode != http.StatusOK {
		t.Fatalf(
			"run %d ordinary status = %d body=%s",
			run,
			callWrite.res.StatusCode,
			callWrite.res.Raw,
		)
	}
	remoteContent := mustGit(t, fx.bare, "show", fx.branch+":"+path)
	fields, _, err := git.ParseLockFieldsForTest([]byte(remoteContent))
	if err != nil {
		t.Fatalf("run %d parse remote lock fields: %v", run, err)
	}
	if fields.LockID != lockReq.LockID {
		t.Fatalf(
			"run %d remote lock_id = %q, want %q",
			run,
			fields.LockID,
			lockReq.LockID,
		)
	}
	if !strings.Contains(remoteContent, marker) {
		t.Fatalf("run %d ordinary marker %q missing from remote:\n%s", run, marker, remoteContent)
	}
	fmt.Printf(
		"run=%d lock_status=%d write_status=%d marker=present lock_id=%s\n",
		run,
		callLock.res.StatusCode,
		callWrite.res.StatusCode,
		fields.LockID,
	)
}

// testLockRacePaused runs the coalesce-pause scenario.
func testLockRacePaused(t *testing.T) {
	fx := newLockRaceFixture(t)
	target := "25 Tasks/lock-target.md"
	pushRemoteFile(t, fx.seed, fx.bare, target, taskFileContent("Lock Target", "target body"))
	inst := startGitRestInstance(t, gitRestInstanceOptions{
		clone:         fx.cloneA,
		cluster:       "race-paused",
		coalesce:      true,
		coalesceDelay: "10m",
		coalesceMax:   "10m",
	})
	for run := 1; run <= raceRuns; run++ {
		pausedRun(t, fx, inst, target, run)
	}
	inst.terminate(t)
	assertPausedFlushed(t, fx, target)
}

// pausedRun queues one ordinary write, then takes and releases a lock on the
// target file, asserting the lock commits land while the write stays queued.
func pausedRun(
	t *testing.T,
	fx *lockRaceFixture,
	inst *gitRestInstance,
	target string,
	run int,
) {
	t.Helper()
	path := fmt.Sprintf("25 Tasks/paused-%d.md", run)
	marker := fmt.Sprintf("paused-%d", run)
	writeRes, err := doPostFile(
		inst,
		path,
		[]byte(taskFileContent(fmt.Sprintf("Paused %d", run), marker)),
	)
	if err != nil {
		t.Fatalf("run %d ordinary post: %v", run, err)
	}
	if writeRes.StatusCode != http.StatusOK {
		t.Fatalf("run %d ordinary post status = %d body=%s", run, writeRes.StatusCode, writeRes.Raw)
	}
	if remoteFileExists(fx.bare, fx.branch, path) {
		t.Fatalf("run %d ordinary write reached the remote before flush", run)
	}
	lockReq := raceTakeRequest(fmt.Sprintf("lock-paused-%d", run), []string{"task/lock-target"})
	takeRes, err := doTake(inst, target, lockReq)
	if err != nil {
		t.Fatalf("run %d take: %v", run, err)
	}
	if takeRes.StatusCode != http.StatusOK {
		t.Fatalf("run %d take status = %d body=%s", run, takeRes.StatusCode, takeRes.Raw)
	}
	assertRemoteHeadSubjects(t, fx, run, "git-rest: lock "+target)
	releaseRes, err := doRelease(inst, target, lockReq.LockID)
	if err != nil {
		t.Fatalf("run %d release: %v", run, err)
	}
	if releaseRes.StatusCode != http.StatusOK {
		t.Fatalf(
			"run %d release status = %d body=%s",
			run,
			releaseRes.StatusCode,
			releaseRes.Raw,
		)
	}
	assertRemoteHeadSubjects(
		t,
		fx,
		run,
		"git-rest: release "+target,
		"git-rest: lock "+target,
	)
	if remoteFileExists(fx.bare, fx.branch, path) {
		t.Fatalf("run %d ordinary write flushed before shutdown", run)
	}
	assertRemoteNoLockFields(t, fx, target)
	fmt.Printf(
		"run=%d take_status=%d release_status=%d ordinary_pending=yes\n",
		run,
		takeRes.StatusCode,
		releaseRes.StatusCode,
	)
}

// assertRemoteHeadSubjects asserts the most recent remote commit subjects.
func assertRemoteHeadSubjects(
	t *testing.T,
	fx *lockRaceFixture,
	run int,
	want ...string,
) {
	t.Helper()
	out := strings.TrimSpace(
		mustGit(
			t,
			fx.bare,
			"log",
			"-"+strconv.Itoa(len(want)),
			"--format=%s",
			fx.branch,
		),
	)
	got := strings.Split(out, "\n")
	if len(got) != len(want) {
		t.Fatalf("run %d remote subjects = %v, want %v", run, got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("run %d remote subjects = %v, want %v", run, got, want)
		}
	}
}

// assertRemoteNoLockFields asserts path on the remote carries no lock fields.
func assertRemoteNoLockFields(t *testing.T, fx *lockRaceFixture, path string) {
	t.Helper()
	fields := remoteLockFields(t, fx, path)
	if fields.LockID != "" || len(fields.LockKeys) != 0 {
		t.Fatalf("remote %s still carries lock fields: %+v", path, fields)
	}
}

// assertPausedFlushed asserts every queued ordinary write reached the remote
// after shutdown and the released target carries no lock fields.
func assertPausedFlushed(t *testing.T, fx *lockRaceFixture, target string) {
	t.Helper()
	for run := 1; run <= raceRuns; run++ {
		path := fmt.Sprintf("25 Tasks/paused-%d.md", run)
		marker := fmt.Sprintf("paused-%d", run)
		content := mustGit(t, fx.bare, "show", fx.branch+":"+path)
		if !strings.Contains(content, marker) {
			t.Fatalf("flushed remote %s missing marker %q:\n%s", path, marker, content)
		}
	}
	assertRemoteNoLockFields(t, fx, target)
}
