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
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/WackEarl/mcportal/internal/approk"
	"github.com/WackEarl/mcportal/internal/store"
	"github.com/WackEarl/mcportal/internal/testutil/approkfake"
	"github.com/WackEarl/mcportal/internal/testutil/fakemcp"
	"github.com/WackEarl/mcportal/internal/unlock"
)

// TestMain lets the test binary act as the mcportal binary, so that serve
// can be tested as a real process with real signals.
func TestMain(m *testing.M) {
	fakemcp.MaybeRunStdio(context.Background())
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
	if code := run(t.Context(), []string{"version"}, &out, &errOut, os.Getenv); code != 0 || !strings.HasPrefix(out.String(), "mcportal ") {
		t.Errorf("run(version) = %d, %q", code, out.String())
	}
	if code := run(t.Context(), nil, &out, &errOut, os.Getenv); code != 2 {
		t.Errorf("run() = %d, want 2", code)
	}
	if code := run(t.Context(), []string{"bogus"}, &out, &errOut, os.Getenv); code != 2 {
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
	code := run(t.Context(), []string{"validate", "--config", path}, &out, &errOut, os.Getenv)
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
	if code := run(t.Context(), []string{"validate", "--config", filepath.Join(t.TempDir(), "none.json")}, &out, &errOut, os.Getenv); code != 1 {
		t.Errorf("run(validate missing file) = %d, want 1", code)
	}
	good := writeConfig(t, `{"mcpServers": {"a": {"command": "x"}}}`)
	t.Setenv("MCPORTAL_CONFIG", good)
	if code := run(t.Context(), []string{"validate"}, &out, &errOut, os.Getenv); code != 0 {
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
		"MCPORTAL_CONFIG="+cfgPath, "MCPORTAL_DATA="+filepath.Join(t.TempDir(), "data"),
		"MCPORTAL_LISTEN=127.0.0.1:0", "MCPORTAL_INSECURE_NO_AUTH=1")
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
	go func() { _, _ = io.Copy(io.Discard, stderrRest(sc)) }()
	return cmd, "http://" + addr, sc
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
	if resp.StatusCode != http.StatusOK || string(body) != "ok\n" {
		t.Errorf("GET /livez = %d %q, want 200 ok", resp.StatusCode, body)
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
		return map[string]string{"MCPORTAL_CONFIG": cfg, "MCPORTAL_DATA": t.TempDir(), "MCPORTAL_LISTEN": "127.0.0.1:0", "MCPORTAL_INSECURE_NO_AUTH": "1"}[k]
	}
	if code := run(ctx, []string{"serve"}, io.Discard, &errOut, getenv); code != 1 {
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

func TestServeRequiresAuthSwitch(t *testing.T) {
	cfg := writeConfig(t, `{"mcpServers": {}}`)
	var errOut bytes.Buffer
	getenv := func(k string) string {
		return map[string]string{"MCPORTAL_CONFIG": cfg, "MCPORTAL_DATA": t.TempDir(), "MCPORTAL_LISTEN": "127.0.0.1:0"}[k]
	}
	if code := run(t.Context(), []string{"serve"}, io.Discard, &errOut, getenv); code != 1 || !strings.Contains(errOut.String(), "MCPORTAL_INSECURE_NO_AUTH") {
		t.Errorf("run(serve) without auth = %d, %q; want 1 and a hint", code, errOut.String())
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
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	cs, err := client.Connect(t.Context(), &mcp.StreamableClientTransport{Endpoint: base + "/hub", MaxRetries: -1}, nil)
	if err != nil {
		t.Fatalf("connect to /hub: %v", err)
	}
	defer cs.Close()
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
	st, err := svc.RequestUnlock(t.Context(), unlock.Ask{Bot: "alpha", Server: "mail"})
	if err != nil {
		t.Fatal(err)
	}
	db.Close()
	id := st.Request.ID

	cli := func(args ...string) (int, string, string) {
		t.Helper()
		var out, errOut bytes.Buffer
		code := run(t.Context(), args, &out, &errOut, getenv)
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
	if code, _, _ := cli("unlock", "grant", "--bot", "beta", "--server", "mail", "--minutes", "31"); code != 1 {
		t.Errorf("grant over maxMinutes = %d, want 1", code)
	}
	if code, _, _ := cli("unlock", "grant", "--bot", "beta", "--server", "mail", "--minutes", "10"); code != 0 {
		t.Errorf("grant in advance = %d", code)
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

	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	cs, err := client.Connect(t.Context(), &mcp.StreamableClientTransport{Endpoint: base + "/hub", MaxRetries: -1}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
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
	if len(runs) != 1 || runs[0].Params["code"] != locked.Unlock.Code || runs[0].Params["bot"] != "anonymous" || runs[0].Params["minutes"] != "0" {
		t.Fatalf("approk runs = %+v", runs)
	}
	for _, b := range fake.Bodies() {
		if bytes.Contains(b, []byte("private-recipient")) {
			t.Fatalf("arguments sent to approk: %s", b)
		}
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
