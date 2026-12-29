package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/WackEarl/mcportal/internal/approk"
	"github.com/WackEarl/mcportal/internal/auth"
	"github.com/WackEarl/mcportal/internal/download"
	"github.com/WackEarl/mcportal/internal/store"
	"github.com/WackEarl/mcportal/internal/testutil/approkfake"
	"github.com/WackEarl/mcportal/internal/testutil/fakemcp"
	"github.com/WackEarl/mcportal/internal/unlock"
)

// TestMain lets the test binary act as the mcportal binary, so that serve
// can be tested as a real process with real signals.
func TestMain(m *testing.M) {
	fakemcp.MaybeRunStdio(context.Background())
	if os.Getenv(envFileServer) == "1" {
		runFileServer(context.Background())
	}
	if len(os.Args) > 1 && os.Args[1] == download.Command {
		downloadDial = dialTestHost
		main()
	}
	if os.Getenv("MCPORTAL_TEST_AS_MAIN") == "1" {
		os.Args = append([]string{"mcportal"}, strings.Fields(os.Getenv("MCPORTAL_TEST_ARGS"))...)
		main()
		return
	}
	os.Exit(m.Run())
}

func writeConfig(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "mcp.json")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestVersionAndUsage(t *testing.T) {
	var out, errOut bytes.Buffer
	if code := run(t.Context(), []string{"version"}, strings.NewReader(""), &out, &errOut, os.Getenv); code != 0 || !strings.HasPrefix(out.String(), "mcportal ") {
		t.Errorf("run(version) = %d, %q", code, out.String())
	}
	if code := run(t.Context(), nil, strings.NewReader(""), &out, &errOut, os.Getenv); code != 2 {
		t.Errorf("run() = %d, want 2", code)
	}
	if code := run(t.Context(), []string{"bogus"}, strings.NewReader(""), &out, &errOut, os.Getenv); code != 2 {
		t.Errorf("run(bogus) = %d, want 2", code)
	}
}

func TestValidate(t *testing.T) {
	t.Setenv("MCPORTAL_TEST_SECRET", "very-secret-value")
	path := writeConfig(t, `{"mcpServers": {
		"good": {"command": "npx", "args": ["-y", "pkg@latest"], "env": {"K": "${MCPORTAL_TEST_SECRET}"}},
		"bad": {"command": "x", "unlock": {"tool": "*"}}
	}}`)
	var out, errOut bytes.Buffer
	code := run(t.Context(), []string{"validate", "--config", path}, strings.NewReader(""), &out, &errOut, os.Getenv)
	if code != 1 {
		t.Errorf("run(validate) = %d, want 1 (one server has a config error)", code)
	}
	got := out.String()
	for _, want := range []string{"error   bad: unlock:", "ok      good (stdio)", `warning server "good": package is not pinned`} {
		if !strings.Contains(got, want) {
			t.Errorf("validate output %q does not contain %q", got, want)
		}
	}
	if strings.Contains(got, "very-secret-value") {
		t.Error("validate output contains a resolved secret")
	}
	if code := run(t.Context(), []string{"validate", "--config", filepath.Join(t.TempDir(), "none.json")}, strings.NewReader(""), &out, &errOut, os.Getenv); code != 1 {
		t.Errorf("run(validate missing file) = %d, want 1", code)
	}
	good := writeConfig(t, `{"mcpServers": {"a": {"command": "x"}}}`)
	t.Setenv("MCPORTAL_CONFIG", good)
	if code := run(t.Context(), []string{"validate"}, strings.NewReader(""), &out, &errOut, os.Getenv); code != 0 {
		t.Errorf("run(validate) with MCPORTAL_CONFIG = %d, want 0", code)
	}
}

// startServe starts the test binary as "mcportal serve" and returns the
// process, its base URL and a scanner over its JSON log.
func startServe(t *testing.T, cfgPath string, extraEnv ...string) (*exec.Cmd, string, *bufio.Scanner) {
	t.Helper()
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(),
		"MCPORTAL_TEST_AS_MAIN=1", "MCPORTAL_TEST_ARGS=serve",
		"MCPORTAL_CONFIG="+cfgPath, "MCPORTAL_DATA="+testData(t),
		"MCPORTAL_LISTEN=127.0.0.1:0")
	cmd.Env = append(cmd.Env, extraEnv...)
	stderr, err := cmd.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	sc := bufio.NewScanner(stderr)
	addr := ""
	for addr == "" && sc.Scan() {
		var rec map[string]any
		if json.Unmarshal(sc.Bytes(), &rec) == nil && rec["msg"] == "listening" {
			addr, _ = rec["addr"].(string)
		}
	}
	if addr == "" {
		t.Fatal("serve did not log its address")
	}
	logs := &lockedBuffer{}
	st := stateOf(t)
	st.mu.Lock()
	st.logs = logs
	st.mu.Unlock()
	go func() { _, _ = io.Copy(logs, stderrRest(sc)) }()
	return cmd, "http://" + addr, sc
}

// testData returns the data directory of the test, created with the token
// of bot "test-bot" (see botToken).
func testData(t *testing.T) string {
	t.Helper()
	st := stateOf(t)
	st.mu.Lock()
	dir := st.dataDir
	st.mu.Unlock()
	if dir != "" {
		return dir
	}
	dir = filepath.Join(t.TempDir(), "data")
	var out, errOut bytes.Buffer
	if code := run(t.Context(), []string{"token", "create", "test-bot"}, strings.NewReader(""), &out, &errOut, func(k string) string {
		return map[string]string{"MCPORTAL_DATA": dir}[k]
	}); code != 0 {
		t.Fatalf("token create = %d: %s", code, errOut.String())
	}
	st.mu.Lock()
	st.dataDir = dir
	st.token = strings.TrimSpace(out.String())
	st.mu.Unlock()
	return dir
}

// testState holds what is shared between the helpers of one test run. It is
// keyed by the test itself, not by its name: with -count>1 every repetition
// has the same name but its own t.TempDir.
type testState struct {
	mu      sync.Mutex
	dataDir string
	token   string
	logs    *lockedBuffer // log of the serve process (see waitLog)
}

var testStates sync.Map // *testing.T -> *testState

func stateOf(t *testing.T) *testState {
	t.Helper()
	v, loaded := testStates.LoadOrStore(t, &testState{})
	if !loaded {
		t.Cleanup(func() { testStates.Delete(t) })
	}
	return v.(*testState)
}

// lockedBuffer collects the log of a serve process (see waitLog).
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// waitLog waits up to 5 s for the serve log of the test to contain s.
func waitLog(t *testing.T, s string) {
	t.Helper()
	st := stateOf(t)
	st.mu.Lock()
	logs := st.logs
	st.mu.Unlock()
	if logs == nil {
		t.Fatal("no serve process")
	}
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if strings.Contains(logs.String(), s) {
			return
		}
	}
	t.Fatalf("serve log lacks %q:\n%s", s, logs.String())
}

// botToken returns the token of "test-bot" for the test.
func botToken(t *testing.T) string {
	t.Helper()
	testData(t)
	st := stateOf(t)
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.token
}

type bearer struct{ token string }

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.token)
	return http.DefaultTransport.RoundTrip(r)
}

// connectHub connects to /hub with the test bot's token.
func connectHub(t *testing.T, base string) *mcp.ClientSession {
	t.Helper()
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	cs, err := client.Connect(t.Context(), &mcp.StreamableClientTransport{
		Endpoint: base + "/hub", MaxRetries: -1, HTTPClient: &http.Client{Transport: bearer{botToken(t)}},
	}, nil)
	if err != nil {
		t.Fatalf("connect to /hub: %v", err)
	}
	t.Cleanup(func() { cs.Close() })
	return cs
}

// stderrRest drains the remaining log lines so that the child never blocks
// on a full pipe.
func stderrRest(sc *bufio.Scanner) io.Reader {
	pr, pw := io.Pipe()
	go func() {
		for sc.Scan() {
			fmt.Fprintln(pw, sc.Text())
		}
		pw.Close()
	}()
	return pr
}

func TestServeLivezAndShutdownExitZero(t *testing.T) {
	cfg := writeConfig(t, `{"mcpServers": {"a": {"command": "x"}}}`)
	cmd, base, _ := startServe(t, cfg)
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, base+"/livez", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET /livez error = %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "{\"status\":\"ok\"}\n" {
		t.Errorf("GET /livez = %d %q, want 200 {\"status\":\"ok\"}", resp.StatusCode, body)
	}
	start := time.Now()
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	waitExit(t, cmd, start)
}

func waitExit(t *testing.T, cmd *exec.Cmd, start time.Time) {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("serve exited with %v, want exit code 0", err)
		}
		t.Logf("shutdown took %v", time.Since(start))
		if d := time.Since(start); d > 8*time.Second {
			t.Errorf("shutdown took %v, want < 8s (docker stop sends SIGKILL after 10s)", d)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("serve did not exit within 20s after SIGTERM")
	}
}

func TestServeRejectsInvalidConfig(t *testing.T) {
	cfg := writeConfig(t, `{`)
	var errOut bytes.Buffer
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	getenv := func(k string) string {
		return map[string]string{"MCPORTAL_CONFIG": cfg, "MCPORTAL_DATA": t.TempDir(), "MCPORTAL_LISTEN": "127.0.0.1:0"}[k]
	}
	if code := run(ctx, []string{"serve"}, strings.NewReader(""), io.Discard, &errOut, getenv); code != 1 {
		t.Errorf("run(serve) with invalid config = %d, want 1; log: %s", code, errOut.String())
	}
}

// TestShutdownServerCancelsRunningRequests: a request that only ends when
// its context is cancelled must not hold the shutdown longer than the grace
// period, and the server must not keep idle connections forever.
func TestShutdownServerCancelsRunningRequests(t *testing.T) {
	reqCtx, cancelRequests := context.WithCancel(context.WithoutCancel(t.Context()))
	defer cancelRequests()
	started := make(chan struct{})
	handlerDone := make(chan error, 1)
	srv := newHTTPServer(reqCtx, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		close(started)
		<-r.Context().Done()
		handlerDone <- r.Context().Err()
	}))
	if srv.IdleTimeout <= 0 {
		t.Errorf("IdleTimeout = %v, want a positive timeout", srv.IdleTimeout)
	}
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(ln) }()
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+ln.Addr().String(), nil)
	go func() {
		if resp, err := http.DefaultClient.Do(req); err == nil {
			resp.Body.Close()
		}
	}()
	<-started

	// The signal context is already cancelled when shutdown starts.
	sigCtx, cancel := context.WithCancel(t.Context())
	cancel()
	const grace = 300 * time.Millisecond
	start := time.Now()
	shutdownServer(sigCtx, slog.New(slog.DiscardHandler), srv, cancelRequests, grace)
	if d := time.Since(start); d < grace || d > grace+2*time.Second {
		t.Errorf("shutdownServer took %v, want about %v", d, grace)
	}
	select {
	case err := <-handlerDone:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("request context error = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Error("the running request was not cancelled after the grace period")
	}
}

// TestHubRequiresBotToken: /hub refuses requests without a valid token,
// /health shows details only with one, and the fail2ban line is logged.
func TestHubRequiresBotToken(t *testing.T) {
	_, base, _ := startServe(t, writeConfig(t, `{"mcpServers": {"a": {"command": "x"}}}`))
	get := func(path, token string) (int, string) {
		t.Helper()
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, base+path, nil)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(body)
	}
	if code, _ := get("/hub", ""); code != http.StatusUnauthorized {
		t.Errorf("/hub without token = %d, want 401", code)
	}
	if code, _ := get("/hub", "mcp_"+strings.Repeat("x", 43)); code != http.StatusUnauthorized {
		t.Errorf("/hub with a wrong token = %d, want 401", code)
	}
	if code, body := get("/health", ""); code != http.StatusOK || strings.Contains(body, "servers") {
		t.Errorf("/health without token = %d %q", code, body)
	}
	if code, body := get("/health", botToken(t)); code != http.StatusOK || !strings.Contains(body, `"name":"a"`) || !strings.Contains(body, `"version"`) {
		t.Errorf("/health with token = %d %q", code, body)
	}
	cs := connectHub(t, base)
	if _, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "list_servers"}); err != nil {
		t.Errorf("list_servers with token: %v", err)
	}
	waitLog(t, `"msg":"authentication failure from 127.0.0.1"`)
}

func TestTokenCLI(t *testing.T) {
	data := filepath.Join(t.TempDir(), "data")
	getenv := func(k string) string { return map[string]string{"MCPORTAL_DATA": data}[k] }
	cli := func(args ...string) (int, string, string) {
		t.Helper()
		var out, errOut bytes.Buffer
		code := run(t.Context(), args, strings.NewReader(""), &out, &errOut, getenv)
		return code, out.String(), errOut.String()
	}
	code, tok, _ := cli("token", "create", "alpha")
	if code != 0 || !strings.HasPrefix(tok, "mcp_") || len(strings.TrimSpace(tok)) != 47 {
		t.Fatalf("token create = %d, %q", code, tok)
	}
	if code, _, errOut := cli("token", "create", "alpha"); code != 1 || !strings.Contains(errOut, "rotate") {
		t.Errorf("second create = %d, %q", code, errOut)
	}
	code, list, _ := cli("token", "list")
	if code != 0 || !strings.Contains(list, "alpha") || !strings.Contains(list, tok[:12]) || strings.Contains(list, strings.TrimSpace(tok)) {
		t.Errorf("token list = %q (must show the prefix only)", list)
	}
	if code, rotated, _ := cli("token", "rotate", "alpha"); code != 0 || rotated == tok {
		t.Errorf("rotate = %d", code)
	}
	if code, _, _ := cli("token", "revoke", "alpha"); code != 0 {
		t.Errorf("revoke = %d", code)
	}
	if code, list, _ := cli("token", "list"); code != 0 || !strings.Contains(list, "revoked") {
		t.Errorf("list after revoke = %q", list)
	}
	if code, _, _ := cli("token", "revoke", "alpha"); code != 1 {
		t.Errorf("second revoke = %d", code)
	}
	if code, out, _ := cli("audit", "--bot", "alpha"); code != 0 || !strings.Contains(out, "token_created") || !strings.Contains(out, "token_rotated") || !strings.Contains(out, "token_revoked") || strings.Contains(out, "mcp_") && strings.Contains(out, strings.TrimSpace(tok)) {
		t.Errorf("audit --bot = %q", out)
	}
	for _, args := range [][]string{{"token"}, {"token", "create"}, {"token", "create", "Bad Name"}, {"token", "list", "x"}} {
		if code, _, _ := cli(args...); code != 2 {
			t.Errorf("%v = %d, want 2", args, code)
		}
	}
}

// TestShutdownWithRunningCall: SIGTERM while a call hangs must still end
// with exit code 0 in under 8 s (waitExit): docker stop sends SIGKILL after
// 10 s, which ends the process with exit code 137.
func TestShutdownWithRunningCall(t *testing.T) {
	exe, args := fakemcp.StdioCommand()
	cfgJSON, _ := json.Marshal(map[string]any{"mcpServers": map[string]any{
		"slow": map[string]any{"command": exe, "args": args, "env": fakemcp.StdioEnv()},
	}})
	cmd, base, _ := startServe(t, writeConfig(t, string(cfgJSON)))
	cs := connectHub(t, base)
	res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "call_tool", Arguments: map[string]any{"server": "slow", "tool": "echo", "arguments": map[string]any{"text": "up"}}})
	if err != nil || res.IsError {
		t.Fatalf("call_tool(echo) = %v, %v", res, err)
	}
	callDone := make(chan error, 1)
	go func() {
		_, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "call_tool", Arguments: map[string]any{"server": "slow", "tool": "slow", "arguments": map[string]any{"ms": 120000}}})
		callDone <- err
	}()
	time.Sleep(500 * time.Millisecond) // the call is running in the child now
	start := time.Now()
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	waitExit(t, cmd, start)
	select {
	case <-callDone:
	case <-time.After(5 * time.Second):
		t.Error("the running call did not end with the server")
	}
}

func TestUnlockCLI(t *testing.T) {
	cfg := writeConfig(t, `{"mcpServers": {"mail": {"command": "x", "unlock": {"maxMinutes": 30}}}}`)
	data := filepath.Join(t.TempDir(), "data")
	getenv := func(k string) string {
		return map[string]string{"MCPORTAL_CONFIG": cfg, "MCPORTAL_DATA": data}[k]
	}
	db, err := store.Open(t.Context(), data, nil)
	if err != nil {
		t.Fatal(err)
	}
	svc := unlock.New(unlock.Options{Store: db, Limits: func(string) (int, bool) { return 30, true }})
	st, err := svc.RequestUnlock(t.Context(), unlock.Ask{Bot: "alpha", Server: "mail", Tool: "send_mail"})
	if err != nil {
		t.Fatal(err)
	}
	db.Close()
	id := st.Request.ID

	cli := func(args ...string) (int, string, string) {
		t.Helper()
		var out, errOut bytes.Buffer
		code := run(t.Context(), args, strings.NewReader(""), &out, &errOut, getenv)
		return code, out.String(), errOut.String()
	}
	if code, out, _ := cli("unlock", "list"); code != 0 || !strings.Contains(out, id) || !strings.Contains(out, st.Request.Code) {
		t.Errorf("unlock list = %d, %q", code, out)
	}
	if code, out, errOut := cli("unlock", "grant", id, "--minutes", "90"); code != 0 || !strings.HasPrefix(out, "granted: alpha on mail") {
		t.Errorf("unlock grant = %d, %q, %q", code, out, errOut)
	}
	if code, _, errOut := cli("unlock", "deny", id); code != 1 || !strings.Contains(errOut, "not pending") {
		t.Errorf("second decision = %d, %q", code, errOut)
	}
	if code, _, _ := cli("unlock", "grant", "--bot", "beta", "--server", "mail", "--tool", "send_mail", "--minutes", "31"); code != 1 {
		t.Errorf("grant over maxMinutes = %d, want 1", code)
	}
	if code, _, errOut := cli("unlock", "grant", "--bot", "beta", "--server", "mail", "--minutes", "10"); code != 1 || !strings.Contains(errOut, "a tool is required") {
		t.Errorf("grant in advance without a tool = %d, %q, want 1 and \"a tool is required\"", code, errOut)
	}
	if code, out, _ := cli("unlock", "grant", "--bot", "beta", "--server", "mail", "--tool", "send_mail", "--minutes", "10"); code != 0 || !strings.Contains(out, "(tool send_mail)") {
		t.Errorf("grant in advance = %d, %q", code, out)
	}
	if code, out, _ := cli("unlock", "list"); code != 0 || strings.Count(out, "window") != 2 {
		t.Errorf("unlock list with grants = %q", out)
	}
	if code, out, _ := cli("unlock", "revoke", "--server", "mail", "--bot", "alpha"); code != 0 || out != "revoked 1 grants\n" {
		t.Errorf("revoke = %d, %q", code, out)
	}
	if code, out, _ := cli("audit", "--limit", "10"); code != 0 || !strings.Contains(out, "granted_via_cli") || !strings.Contains(out, "grant_revoked") {
		t.Errorf("audit = %d, %q", code, out)
	}
	if code, _, _ := cli("unlock", "grant", "no-such-id"); code != 1 {
		t.Errorf("grant unknown = %d", code)
	}
	for _, args := range [][]string{{"unlock"}, {"unlock", "bogus"}, {"unlock", "grant"}, {"unlock", "list", "x", "y"}} {
		if code, _, _ := cli(args...); code != 2 {
			t.Errorf("%v = %d, want 2", args, code)
		}
	}
}

// The unlock in advance names a tool that the server locks.
func TestUnlockCLIGrantNeedsALockedTool(t *testing.T) {
	cfg := writeConfig(t, `{"mcpServers": {"mail": {"command": "x", "unlock": {"tools": ["send_*"], "maxMinutes": 30}}}}`)
	data := filepath.Join(t.TempDir(), "data")
	getenv := func(k string) string {
		return map[string]string{"MCPORTAL_CONFIG": cfg, "MCPORTAL_DATA": data}[k]
	}
	cli := func(args ...string) (int, string, string) {
		t.Helper()
		var out, errOut bytes.Buffer
		code := run(t.Context(), args, strings.NewReader(""), &out, &errOut, getenv)
		return code, out.String(), errOut.String()
	}
	for _, tool := range []string{"list_mail", "send_*", "*"} {
		if code, _, errOut := cli("unlock", "grant", "--bot", "alpha", "--server", "mail", "--tool", tool, "--minutes", "10"); code != 1 || errOut == "" {
			t.Errorf("grant for tool %q = %d, %q, want a refusal", tool, code, errOut)
		}
	}
	if code, out, errOut := cli("unlock", "grant", "--bot", "alpha", "--server", "mail", "--tool", "send_mail", "--minutes", "10"); code != 0 {
		t.Errorf("grant for send_mail = %d, %q, %q", code, out, errOut)
	}
}

// request_unlock on a running server needs one tool that the server locks.
func TestRequestUnlockThroughServeNeedsALockedTool(t *testing.T) {
	exe, args := fakemcp.StdioCommand()
	cfgJSON, _ := json.Marshal(map[string]any{"mcpServers": map[string]any{
		"mail": map[string]any{"command": exe, "args": args, "env": fakemcp.StdioEnv(), "unlock": map[string]any{"tools": []string{"send_*"}}},
	}})
	_, base, _ := startServe(t, writeConfig(t, string(cfgJSON)))
	cs := connectHub(t, base)
	request := func(arguments map[string]any) (bool, string) {
		t.Helper()
		res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "request_unlock", Arguments: arguments})
		if err != nil {
			t.Fatal(err)
		}
		data, _ := json.Marshal(res.StructuredContent)
		return res.IsError, string(data)
	}
	for _, arguments := range []map[string]any{
		{"server": "mail"},
		{"server": "mail", "tool": "echo"},
		{"server": "mail", "tool": "send_*"},
	} {
		if isErr, body := request(arguments); !isErr || !strings.Contains(body, "invalid_arguments") {
			t.Errorf("request_unlock(%v) = %v, %s, want invalid_arguments", arguments, isErr, body)
		}
	}
	if isErr, body := request(map[string]any{"server": "mail", "tool": "send_mail", "minutes": 5}); isErr || !strings.Contains(body, "pending") {
		t.Errorf("request_unlock(send_mail) = %v, %s, want a pending request", isErr, body)
	}
}

// TestUnlockThroughApprok runs serve as a real process against the
// in-process approk fake: a locked call creates a run with only the five
// parameters, approk's signed callback leads to a read-back, and the
// repeated call passes exactly once.
func TestUnlockThroughApprok(t *testing.T) {
	fake := approkfake.New(approk.DefaultAction)
	defer fake.Close()
	exe, args := fakemcp.StdioCommand()
	cfgJSON, _ := json.Marshal(map[string]any{"mcpServers": map[string]any{
		"mail": map[string]any{"command": exe, "args": args, "env": fakemcp.StdioEnv(), "unlock": map[string]any{"tools": []string{"send_*"}}},
	}})
	_, base, _ := startServe(t, writeConfig(t, string(cfgJSON)),
		"MCPORTAL_APPROK_URL="+fake.URL, "MCPORTAL_APPROK_TOKEN="+approkfake.Token, "MCPORTAL_APPROK_CALLBACK_SECRET=whsec_cli")
	fake.Callback, fake.Secret = base+"/approk/callback", "whsec_cli"

	cs := connectHub(t, base)
	callArgs := map[string]any{"server": "mail", "tool": "send_mail", "arguments": map[string]any{"to": "private-recipient"}}
	callMail := func() *mcp.CallToolResult {
		t.Helper()
		res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "call_tool", Arguments: callArgs})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	res := callMail()
	var locked struct {
		Code   string `json:"code"`
		Unlock struct {
			Code        string `json:"code"`
			ApprovalURL string `json:"approvalUrl"`
		} `json:"unlock"`
	}
	data, _ := json.Marshal(res.StructuredContent)
	if err := json.Unmarshal(data, &locked); err != nil || !res.IsError || locked.Code != "locked" || locked.Unlock.ApprovalURL == "" {
		t.Fatalf("locked call = %s", data)
	}
	runs := fake.Runs()
	if len(runs) != 1 || runs[0].Params["code"] != locked.Unlock.Code || runs[0].Params["bot"] != "test-bot" || runs[0].Params["minutes"] != "0" {
		t.Fatalf("approk runs = %+v", runs)
	}
	if want := `{"to":"private-recipient"}`; runs[0].Params["arguments"] != want {
		t.Fatalf("arguments at approk = %q, want the canonical %s for the approver", runs[0].Params["arguments"], want)
	}
	fake.SetState(runs[0].ID, "succeeded")
	if status, _, err := fake.Notify(t.Context(), runs[0].ID, "run_finished"); err != nil || status != http.StatusOK {
		t.Fatalf("callback = %d, %v", status, err)
	}
	if res := callMail(); res.IsError {
		t.Fatalf("call after approval failed: %+v", res.Content)
	}
	if res := callMail(); !res.IsError {
		t.Error("single-call grant used twice")
	}
	// A forged callback is refused without a reason.
	resp, err := http.Post(base+"/approk/callback", "application/json", strings.NewReader(`{"delivery_id":"x","run_id":"y"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("unsigned callback = %d, want 401", resp.StatusCode)
	}
}

func TestPasswdAndTOTPCLI(t *testing.T) {
	data := filepath.Join(t.TempDir(), "data")
	key := strings.Repeat("ab", 32)
	getenv := func(k string) string {
		return map[string]string{"MCPORTAL_DATA": data, "MCPORTAL_SECRET_KEY": key}[k]
	}
	cli := func(stdin string, args ...string) (int, string, string) {
		t.Helper()
		var out, errOut bytes.Buffer
		code := run(t.Context(), args, strings.NewReader(stdin), &out, &errOut, getenv)
		return code, out.String(), errOut.String()
	}
	if code, _, errOut := cli("", "totp", "enable"); code != 1 || !strings.Contains(errOut, "passwd") {
		t.Errorf("totp enable before passwd = %d %q", code, errOut)
	}
	if code, _, errOut := cli("correct horse battery\nother horse battery\n", "passwd"); code != 1 || !strings.Contains(errOut, "differ") {
		t.Errorf("passwd with different repeats = %d %q", code, errOut)
	}
	if code, _, errOut := cli("short\nshort\n", "passwd"); code != 1 || !strings.Contains(errOut, "12") {
		t.Errorf("passwd too short = %d %q", code, errOut)
	}
	if code, out, errOut := cli("correct horse battery\ncorrect horse battery\n", "passwd"); code != 0 || strings.Contains(out+errOut, "correct horse") {
		t.Fatalf("passwd = %d %q %q", code, out, errOut)
	}
	if code, _, _ := cli("000000\n", "totp", "enable"); code != 1 {
		t.Errorf("totp enable with a wrong code = %d", code)
	}
	// Enable with the right code: read the secret from the output first.
	pr, pw := io.Pipe()
	var out, errOut bytes.Buffer
	done := make(chan int, 1)
	go func() {
		done <- run(t.Context(), []string{"totp", "enable"}, pr, io.MultiWriter(&out, &secretSniffer{pw: pw}), &errOut, getenv)
	}()
	if code := <-done; code != 0 {
		t.Fatalf("totp enable = %d: %s %s", code, out.String(), errOut.String())
	}
	if !strings.Contains(out.String(), "otpauth://totp/MCPortal:operator?") {
		t.Errorf("totp enable output = %q", out.String())
	}
	env, err := openCLI(t.Context(), getenv, false)
	if err != nil {
		t.Fatal(err)
	}
	op, err := env.db.GetOperator(t.Context())
	env.db.Close()
	if err != nil || op.TOTPSecret == "" || strings.Contains(op.TOTPSecret, secretOf(out.String())) {
		t.Errorf("stored TOTP secret = %q, %v; want it encrypted", op.TOTPSecret, err)
	}
	if code, _, _ := cli("", "totp", "disable"); code != 0 {
		t.Errorf("totp disable = %d", code)
	}
	if code, _, _ := cli("", "totp", "bogus"); code != 2 {
		t.Errorf("totp bogus = %d", code)
	}
}

func secretOf(out string) string {
	for line := range strings.SplitSeq(out, "\n") {
		if s, ok := strings.CutPrefix(strings.TrimSpace(line), "secret: "); ok {
			return s
		}
	}
	return ""
}

// secretSniffer answers "totp enable" with the current code of the secret
// it prints.
type secretSniffer struct {
	pw  *io.PipeWriter
	buf bytes.Buffer
}

func (s *secretSniffer) Write(p []byte) (int, error) {
	s.buf.Write(p)
	if secret := secretOf(s.buf.String()); secret != "" && strings.Contains(s.buf.String(), "uri:") {
		code, err := auth.TOTPCode(secret, time.Now())
		if err != nil {
			return 0, err
		}
		go func() { _, _ = io.WriteString(s.pw, code+"\n") }()
		s.buf.Reset()
	}
	return len(p), nil
}

// TestPasswordPageThroughServe: a locked call returns the link to the
// password page; after the login the operator unlocks exactly this call.
func TestPasswordPageThroughServe(t *testing.T) {
	data := testData(t)
	var errOut bytes.Buffer
	if code := run(t.Context(), []string{"passwd"}, strings.NewReader("correct horse battery\ncorrect horse battery\n"), io.Discard, &errOut,
		func(k string) string { return map[string]string{"MCPORTAL_DATA": data}[k] }); code != 0 {
		t.Fatalf("passwd = %d: %s", code, errOut.String())
	}
	exe, args := fakemcp.StdioCommand()
	cfgJSON, _ := json.Marshal(map[string]any{"mcpServers": map[string]any{
		"mail": map[string]any{"command": exe, "args": args, "env": fakemcp.StdioEnv(), "unlock": map[string]any{"tools": []string{"send_*"}}},
	}})
	_, base, _ := startServe(t, writeConfig(t, string(cfgJSON)), "MCPORTAL_PUBLIC_URL=http://portal.test/")
	cs := connectHub(t, base)
	callArgs := map[string]any{"server": "mail", "tool": "send_mail", "arguments": map[string]any{"to": "ops"}}
	res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "call_tool", Arguments: callArgs})
	if err != nil {
		t.Fatal(err)
	}
	var locked struct {
		Unlock struct {
			RequestID string `json:"requestId"`
			UnlockURL string `json:"unlockUrl"`
		} `json:"unlock"`
	}
	data2, _ := json.Marshal(res.StructuredContent)
	if err := json.Unmarshal(data2, &locked); err != nil || locked.Unlock.UnlockURL != "http://portal.test/unlock/r/"+locked.Unlock.RequestID {
		t.Fatalf("locked call = %s, want the password page link", data2)
	}
	path := strings.TrimPrefix(locked.Unlock.UnlockURL, "http://portal.test")

	jar, _ := cookiejar.New(nil)
	c := &http.Client{Jar: jar}
	get := func(p string) string {
		t.Helper()
		resp, err := c.Get(base + p)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return string(b)
	}
	post := func(p string, form url.Values) *http.Response {
		t.Helper()
		resp, err := c.PostForm(base+p, form)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp
	}
	csrf := regexp.MustCompile(`name="csrf" value="([^"]+)"`)
	login := get(path) // the link leads to the login first
	m := csrf.FindStringSubmatch(login)
	if m == nil || !strings.Contains(login, "Password") {
		t.Fatalf("link without session = %s", login)
	}
	if resp := post("/login", url.Values{"csrf": {m[1]}, "password": {"correct horse battery"}, "next": {path}}); resp.Request.URL.Path != path {
		t.Fatalf("login ended on %s, want %s", resp.Request.URL.Path, path)
	}
	page := get(path)
	m = csrf.FindStringSubmatch(page)
	if m == nil || !strings.Contains(page, `&#34;to&#34;: &#34;ops&#34;`) {
		t.Fatalf("request page = %s", page)
	}
	post(path, url.Values{"csrf": {m[1]}, "action": {"grant"}, "minutes": {"once"}})
	if res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "call_tool", Arguments: callArgs}); err != nil || res.IsError {
		t.Fatalf("call after the unlock = %+v, %v", res, err)
	}
}

// The list names the tool of a time-window request and of its grant, and the
// call of a single-call request, so that the operator sees what is unlocked.
func TestUnlockListNamesTheTool(t *testing.T) {
	cfg := writeConfig(t, `{"mcpServers": {"mail": {"command": "x", "unlock": {"maxMinutes": 30}}}}`)
	data := filepath.Join(t.TempDir(), "data")
	getenv := func(k string) string {
		return map[string]string{"MCPORTAL_CONFIG": cfg, "MCPORTAL_DATA": data}[k]
	}
	db, err := store.Open(t.Context(), data, nil)
	if err != nil {
		t.Fatal(err)
	}
	svc := unlock.New(unlock.Options{Store: db, Limits: func(string) (int, bool) { return 30, true }})
	st, err := svc.RequestUnlock(t.Context(), unlock.Ask{Bot: "alpha", Server: "mail", Tool: "cancel_job"})
	if err != nil {
		t.Fatal(err)
	}
	le, ok := errors.AsType[*unlock.LockedError](svc.Gate(t.Context(), unlock.Call{Bot: "beta", Server: "mail", Tool: "send", Args: []byte(`{}`)}))
	if !ok {
		t.Fatal("Gate() did not create a single-call request")
	}
	db.Close()

	list := func() map[string]string {
		t.Helper()
		var out, errOut bytes.Buffer
		if code := run(t.Context(), []string{"unlock", "list"}, strings.NewReader(""), &out, &errOut, getenv); code != 0 {
			t.Fatalf("unlock list = %d, %q", code, errOut.String())
		}
		lines := map[string]string{}
		for l := range strings.SplitSeq(out.String(), "\n") {
			if f := strings.Fields(l); len(f) > 0 {
				lines[f[0]] = l
			}
		}
		return lines
	}
	lines := list()
	if l := lines[st.Request.ID]; !strings.Contains(l, "cancel_job") {
		t.Errorf("pending time-window request line = %q, want the tool cancel_job", l)
	}
	if l := lines[le.Request.ID]; !strings.Contains(l, "send") {
		t.Errorf("pending single-call request line = %q, want the tool send", l)
	}
	var out, errOut bytes.Buffer
	if code := run(t.Context(), []string{"unlock", "grant", st.Request.ID}, strings.NewReader(""), &out, &errOut, getenv); code != 0 {
		t.Fatalf("unlock grant = %d, %q", code, errOut.String())
	}
	if l := list()[st.Request.ID]; !strings.Contains(l, "window") || !strings.Contains(l, "cancel_job") {
		t.Errorf("grant line = %q, want a window for cancel_job", l)
	}
}
