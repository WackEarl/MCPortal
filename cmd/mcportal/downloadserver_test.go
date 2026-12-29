package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/WackEarl/mcportal/internal/download"
	"github.com/WackEarl/mcportal/internal/testutil/fakemcp"
	"github.com/WackEarl/mcportal/internal/testutil/tlshost"
)

const (
	dlHost     = "downloads.example.com"
	dlPassword = "hunter2secret"
)

// dialTestHost connects the download server of a test to the HTTPS server of the
// test. A child gets few variables; the address is next to the file of one that
// it does get, the certificate.
func dialTestHost(ctx context.Context, network, _ string) (net.Conn, error) {
	addr, err := os.ReadFile(filepath.Join(filepath.Dir(os.Getenv("SSL_CERT_FILE")), "addr"))
	if err != nil {
		return nil, err
	}
	return new(net.Dialer).DialContext(ctx, network, string(addr))
}

// dlHub is a serve process with download servers, and a client for its /hub.
type dlHub struct {
	t    *testing.T
	dir  string // the allowed directory
	cfg  string
	pid  int
	cs   *mcp.ClientSession
	stop func()
}

// dlEntry is a download server with more fields.
func dlEntry(dir, more string) string {
	return fmt.Sprintf(`{"type": "download", "hosts": [%q, "cdn*.example.net"], "directories": [%q]%s}`, dlHost, dir, more)
}

// startDownloads runs serve with what servers makes of the allowed directory.
func startDownloads(t *testing.T, web http.HandlerFunc, servers func(dir string) string) *dlHub {
	t.Helper()
	srv, ca := tlshost.Start(t, web, nil, dlHost, "cdn1.example.net")
	certs := t.TempDir()
	if err := errors.Join(os.WriteFile(filepath.Join(certs, "ca.pem"), ca, 0o600),
		os.WriteFile(filepath.Join(certs, "addr"), []byte(srv.Listener.Addr().String()), 0o600)); err != nil {
		t.Fatal(err)
	}
	h := &dlHub{t: t, dir: t.TempDir()}
	h.cfg = writeConfig(t, `{"mcpServers": {`+servers(h.dir)+`}}`)
	cmd, base, _ := startServe(t, h.cfg, "SSL_CERT_FILE="+filepath.Join(certs, "ca.pem"), "MCPORTAL_LOG_LEVEL=debug")
	h.pid = cmd.Process.Pid
	h.stop = func() {
		t.Helper()
		start := time.Now()
		_ = cmd.Process.Signal(syscall.SIGTERM)
		waitExit(t, cmd, start)
	}
	h.cs = connectHub(t, base)
	return h
}

func (h *dlHub) path(name string) string { return filepath.Join(h.dir, name) }

// download calls download_file and returns the answer and its text.
func (h *dlHub) download(server, url, dest string, more map[string]any) (*mcp.CallToolResult, string) {
	h.t.Helper()
	args := map[string]any{"url": url, "dest_path": dest}
	maps.Copy(args, more)
	res, err := h.cs.CallTool(h.t.Context(), &mcp.CallToolParams{Name: "call_tool", Arguments: map[string]any{"server": server, "tool": "download_file", "arguments": args}})
	if err != nil {
		h.t.Fatal(err)
	}
	return res, res.Content[0].(*mcp.TextContent).Text
}

// wantFail is download for a call that must fail with want.
func (h *dlHub) wantFail(want, server, url, dest string, more map[string]any) {
	h.t.Helper()
	if res, text := h.download(server, url, dest, more); !res.IsError || !strings.Contains(text, want) || strings.Contains(text, dlPassword) {
		h.t.Errorf("%s: error %v, %q, want %q", dest, res.IsError, text, want)
	}
}

func (h *dlHub) audit() string {
	h.t.Helper()
	var out, errOut bytes.Buffer
	if code := run(h.t.Context(), []string{"audit", "--bot", "test-bot"}, strings.NewReader(""), &out, &errOut, func(k string) string {
		return map[string]string{"MCPORTAL_DATA": testData(h.t)}[k]
	}); code != 0 {
		h.t.Fatalf("audit = %d: %s", code, errOut.String())
	}
	return out.String()
}

// children are the running download servers of the serve process.
func (h *dlHub) children() (pids []string) {
	h.t.Helper()
	stats, _ := filepath.Glob("/proc/[0-9]*/stat")
	for _, p := range stats {
		stat, _ := os.ReadFile(p)
		cmdline, _ := os.ReadFile(filepath.Join(filepath.Dir(p), "cmdline"))
		_, rest, _ := strings.Cut(string(stat), ") ")
		if f := strings.Fields(rest); len(f) > 1 && f[1] == strconv.Itoa(h.pid) && strings.Contains(string(cmdline), download.Command) {
			pids = append(pids, filepath.Base(filepath.Dir(p)))
		}
	}
	return pids
}

func (h *dlHub) parts() int {
	found, _ := filepath.Glob(h.path(".mcportal-*"))
	return len(found)
}

func (h *dlHub) waitFor(what string, ok func() bool) {
	h.t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !ok(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			h.t.Fatalf("waited too long: %s", what)
		}
	}
}

func TestDownloadServerLargeFile(t *testing.T) {
	const size = 200_000_000
	stream := func() io.Reader { return io.LimitReader(rand.NewChaCha8([32]byte{7}), size) }
	h := startDownloads(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Host == dlHost {
			http.Redirect(w, r, "https://cdn1.example.net/file?p="+dlPassword, http.StatusFound)
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(size))
		_, _ = io.Copy(w, stream())
	}, func(dir string) string {
		return `"dl": ` + dlEntry(dir, `, "maxMB": 200, "redactResults": [{"tools": ["*"], "fields": ["path"]}]`)
	})
	res, text := h.download("dl", "https://"+dlHost+"/x?p="+dlPassword, h.path("new/file"), nil)
	if res.IsError {
		t.Fatal(text)
	}
	sum := func(r io.Reader) string {
		data := sha256.New()
		if _, err := io.Copy(data, r); err != nil {
			t.Fatal(err)
		}
		return hex.EncodeToString(data.Sum(nil))
	}
	want := sum(stream())
	var got struct {
		Path, SHA256 string
		Size         int64
	}
	if err := json.Unmarshal([]byte(text), &got); err != nil || got.SHA256 != want || got.Size != size || got.Path != "[redacted]" {
		t.Errorf("answer %s, want %s", text, want)
	}
	f, err := os.Open(h.path("new/file"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if s := sum(f); s != want {
		t.Errorf("file has SHA-256 %s, want %s", s, want)
	}
	pids := h.children()
	if len(pids) != 1 {
		t.Fatalf("download servers: %v", pids)
	}
	status, _ := os.ReadFile("/proc/" + pids[0] + "/status")
	_, peak, _ := strings.Cut(string(status), "VmHWM:")
	kb, err := strconv.Atoi(strings.Fields(peak)[0])
	if err != nil || kb <= 0 || kb >= 100_000 {
		t.Errorf("peak memory of the child: %d kB, %v, want below 100 MB", kb, err)
	}
	// File links are off here.
	if a := h.audit(); strings.Count(a, "file_fetched") != 1 || !strings.Contains(a, fmt.Sprintf("host=%s sha256=%s bytes=%d", dlHost, want, size)) {
		t.Errorf("audit:\n%s", a)
	}
	t.Logf("%d bytes, SHA-256 %s, peak memory of the child %d kB", got.Size, got.SHA256, kb)
}

func TestDownloadServerHubRules(t *testing.T) {
	h := startDownloads(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "data") }, func(dir string) string {
		return `"rules": ` + dlEntry(dir, fmt.Sprintf(`, "description": "Files", "unlock": {"rules": [{"tools": ["download_file"], "when": [{"arg": "/dest_path", "under": %q}]}]}`, dir+"/locked")) +
			`, "limited": ` + dlEntry(dir, `, "rateLimit": {"download_file": {"calls": 1, "perMinutes": 60}}`) +
			`, "readonly": ` + dlEntry(dir, `, "unlock": {"lockUnlessReadOnly": true}`)
	})
	call := func(name string, args map[string]any) string {
		t.Helper()
		res, err := h.cs.CallTool(t.Context(), &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil || res.IsError {
			t.Fatalf("%s: %+v, %v", name, res, err)
		}
		return res.Content[0].(*mcp.TextContent).Text
	}
	if list := call("list_servers", nil); !strings.Contains(list, `"rules"`) || !strings.Contains(list, `"limited"`) || strings.Contains(list, "config_error") {
		t.Errorf("list_servers: %s", list)
	}
	if list := call("list_tools", map[string]any{"server": "rules"}); strings.Count(list, `"name"`) != 1 || !strings.Contains(list, "download_file") {
		t.Errorf("list_tools: %s", list)
	}
	url := "https://" + dlHost + "/f"
	h.wantFail("locked", "rules", url, h.path("locked/a"), nil)
	h.wantFail("locked", "rules", url, h.path("x/../locked/a"), nil)
	if res, text := h.download("rules", url, h.path("open/a"), nil); res.IsError {
		t.Error(text)
	}
	if res, text := h.download("limited", url, h.path("b"), nil); res.IsError {
		t.Error(text)
	}
	h.wantFail("rate_limited", "limited", url, h.path("c"), nil)
	h.wantFail("locked", "readonly", url, h.path("d"), nil)
	for _, name := range []string{"locked", "c", "d"} {
		if _, err := os.Lstat(h.path(name)); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%s is there (%v)", name, err)
		}
	}
}

// The password in the query is in no answer, no line of the log at its most
// verbose level and nothing in the data directory, whether the call works or
// not.
func TestDownloadServerKeepsTheAddressSecret(t *testing.T) {
	h := startDownloads(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok":
			_, _ = io.WriteString(w, "data")
		case "/status":
			http.Error(w, dlPassword, http.StatusForbidden)
		case "/away":
			http.Redirect(w, r, "https://evil.example/?p="+dlPassword, http.StatusFound)
		case "/large":
			w.Header().Set("Content-Length", "1048577")
		case "/cut":
			_, _ = w.Write(make([]byte, 5000))
			w.(http.Flusher).Flush()
			panic(http.ErrAbortHandler)
		case "/gone":
			panic(http.ErrAbortHandler)
		case "/gzip":
			w.Header().Set("Content-Encoding", "gzip")
		}
	}, func(dir string) string { return `"dl": ` + dlEntry(dir, `, "maxMB": 1`) })
	if err := os.WriteFile(h.path("old"), []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	query := "?p=" + dlPassword
	if res, text := h.download("dl", "https://"+dlHost+"/ok"+query, h.path("ok"), nil); res.IsError || strings.Contains(text, dlPassword) {
		t.Errorf("ok: %s", text)
	}
	for path, want := range map[string]string{
		"/status": "status 403", "/away": "evil.example is not on the list", "/large": "larger than 1048576", "/cut": "before the file was complete",
		"/gone": "connection to the host failed", "/gzip": "compressed",
	} {
		h.wantFail(want, "dl", "https://"+dlHost+path+query, h.path("new"), nil)
	}
	url := "https://" + dlHost + "/ok" + query
	h.wantFail("overwrite", "dl", url, h.path("old"), nil)
	h.wantFail("SHA-256", "dl", url, h.path("new"), map[string]any{"sha256": strings.Repeat("0", 64)})
	h.wantFail("allowed directories", "dl", url, "/etc/new", nil)
	h.wantFail("max_bytes", "dl", url, h.path("new"), map[string]any{"max_bytes": 1 << 21})
	h.wantFail("", "dl", url, h.path("new"), map[string]any{"max_bytes": "x"})
	h.wantFail("not on the list", "dl", "https://evil.example/"+query, h.path("new"), nil)
	h.wantFail("https://", "dl", "http://"+dlHost+"/"+query, h.path("new"), nil)
	h.wantFail("cannot be read", "dl", "https://"+dlHost+"/%zz"+query, h.path("new"), nil)
	h.wantFail("user name", "dl", "https://u:"+dlPassword+"@"+dlHost+"/", h.path("new"), nil)

	if entries, _ := os.ReadDir(h.dir); len(entries) != 2 {
		t.Errorf("files: %v", entries)
	}
	waitLog(t, "download failed") // the lines of the child are in the log
	audit := h.audit()
	if strings.Count(audit, "file_fetched") != 1 {
		t.Errorf("audit:\n%s", audit)
	}
	h.stop()
	places := map[string]string{"log": stateOf(t).logs.String(), "audit": audit}
	err := filepath.WalkDir(testData(t), func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(path)
		places[path] = string(b)
		return err
	})
	if err != nil || len(places) < 3 {
		t.Fatalf("%d places, %v", len(places), err)
	}
	for name, s := range places {
		if strings.Contains(s, dlPassword) {
			t.Errorf("%s has the password", name)
		}
	}
}

// slowFile sends a byte and then nothing until the client goes.
func slowFile(w http.ResponseWriter, r *http.Request) {
	_, _ = io.WriteString(w, "x")
	w.(http.Flusher).Flush()
	<-r.Context().Done()
}

func TestDownloadServerEndsWithTheCall(t *testing.T) {
	h := startDownloads(t, slowFile, func(dir string) string { return `"dl": ` + dlEntry(dir, "") })
	start := func(ctx context.Context, name string) <-chan struct{} {
		done := make(chan struct{})
		go func() {
			defer close(done)
			res, err := h.cs.CallTool(ctx, &mcp.CallToolParams{Name: "call_tool", Arguments: map[string]any{"server": "dl", "tool": "download_file",
				"arguments": map[string]any{"url": "https://" + dlHost + "/f", "dest_path": h.path(name)}}})
			if err == nil && !res.IsError {
				t.Errorf("%s: the call worked", name)
			}
		}()
		h.waitFor("the unfinished file", func() bool { return h.parts() == 1 })
		return done
	}
	// The bot gives up: the download ends, the server stays.
	ctx, cancel := context.WithCancel(t.Context())
	done := start(ctx, "a")
	child := h.children()
	cancel()
	<-done
	h.waitFor("the end of the download", func() bool { return h.parts() == 0 })
	if now := h.children(); len(child) != 1 || len(now) != 1 || now[0] != child[0] {
		t.Errorf("download servers: %v, then %v", child, now)
	}
	// MCPortal stops.
	done = start(t.Context(), "b")
	h.stop()
	<-done
	h.waitFor("the end of the child", func() bool { return h.parts() == 0 })
	if entries, _ := os.ReadDir(h.dir); len(entries) != 0 {
		t.Errorf("files: %v", entries)
	}
}

// A changed limit restarts the server it belongs to and no other.
func TestDownloadServerReload(t *testing.T) {
	cmd, args := fakemcp.StdioCommand()
	local, _ := json.Marshal(map[string]any{"command": cmd, "args": args, "env": fakemcp.StdioEnv()})
	servers := func(dir, changed string) string {
		return `"local": ` + string(local) + `, "same": ` + dlEntry(dir, "") + `, "dl": ` + dlEntry(dir, changed)
	}
	h := startDownloads(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(make([]byte, 1<<20+1)) }, func(dir string) string { return servers(dir, "") })
	url := "https://" + dlHost + "/f"
	for _, s := range []string{"same", "dl"} {
		if res, text := h.download(s, url, h.path(s), nil); res.IsError {
			t.Fatal(text)
		}
	}
	before := h.children()
	if err := os.WriteFile(h.cfg, []byte(`{"mcpServers": {`+servers(h.dir, `, "maxMB": 1`)+`}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	waitLog(t, `"change":"restart","fields":["download"]`)
	h.wantFail("larger than 1048576", "dl", url, h.path("x"), nil)
	if res, text := h.download("same", url, h.path("y"), nil); res.IsError {
		t.Error(text)
	}
	kept := func() (n int) {
		for _, pid := range h.children() {
			if slices.Contains(before, pid) {
				n++
			}
		}
		return n
	}
	h.waitFor("the end of the old server", func() bool { return len(before) == 2 && kept() < 2 })
	if n := strings.Count(stateOf(t).logs.String(), `"config change"`); n != 1 || kept() != 1 {
		t.Errorf("%d servers changed, %d of the children %v are still there", n, kept(), before)
	}
}

func TestDownloadServerCommand(t *testing.T) {
	for env, want := range map[string]string{"": "is not set", "x": "cannot be read", `{"hosts": ["example.com"]}`: "are needed"} {
		var out, errOut bytes.Buffer
		code := run(t.Context(), []string{download.Command}, strings.NewReader(""), &out, &errOut, func(string) string { return env })
		if code != 2 || !strings.Contains(errOut.String(), want) {
			t.Errorf("%q: %d, %q", env, code, errOut.String())
		}
	}
	if strings.Contains(usage, download.Command) {
		t.Error("the usage names a command that is not for users")
	}
}

// Without an entry there is no such server, and validate knows the type.
func TestDownloadValidate(t *testing.T) {
	for body, want := range map[string]string{
		`{"mcpServers": {}}`: "0 servers, 0 warnings",
		`{"mcpServers": {"dl": ` + dlEntry("/downloads", "") + `}}`:                   "ok      dl (download)",
		`{"mcpServers": {"dl": ` + dlEntry("/downloads", `, "maxMb": 5`) + `}}`:       `field "maxMb" is not supported`,
		`{"mcpServers": {"dl": ` + dlEntry("/data/x", "") + `}}`:                      "overlaps with /data",
		`{"mcpServers": {"dl": {"type": "download", "directories": ["/downloads"]}}}`: `needs "hosts"`,
	} {
		var out, errOut bytes.Buffer
		code := run(t.Context(), []string{"validate", "--config", writeConfig(t, body)}, strings.NewReader(""), &out, &errOut, func(string) string { return "" })
		if bad := strings.Contains(out.String(), "error "); !strings.Contains(out.String(), want) || bad != (code == 1) {
			t.Errorf("%s: %d, %s%s, want %q", body, code, out.String(), errOut.String(), want)
		}
	}
	// The directory of the file given with --config, not of the default one.
	path := writeConfig(t, "{}")
	if err := os.WriteFile(path, []byte(`{"mcpServers": {"dl": `+dlEntry(filepath.Dir(path), "")+`}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	if code := run(t.Context(), []string{"validate", "--config", path}, strings.NewReader(""), &out, &errOut, func(string) string { return "" }); code != 1 || !strings.Contains(out.String(), "overlaps with") {
		t.Errorf("config directory: %d, %s", code, out.String())
	}
}
