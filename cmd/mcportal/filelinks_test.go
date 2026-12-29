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
	"log/slog"
	"math/rand/v2"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/WackEarl/mcportal/internal/config"
)

func TestFileLinksResultLimit(t *testing.T) {
	for _, c := range []struct {
		bodyMB, fileMB int
		want           int64
	}{
		{64, 0, 64 << 20},
		{64, 1, 64 << 20}, // the limit that is there is larger
		{64, 50, 50<<20*8/3 + 1<<20},
		{1, 50, 50<<20*8/3 + 1<<20},
		{256, 90, 256 << 20},
		{64, 90, 90<<20*8/3 + 1<<20},
	} {
		opts := connectorOptions(slog.New(slog.DiscardHandler), &config.Settings{MaxBodyMB: c.bodyMB, FileLinksMB: c.fileMB}, nil, nil)
		if opts.MaxResultBytes != c.want {
			t.Errorf("body %d MB, files %d MB: MaxResultBytes = %d, want %d", c.bodyMB, c.fileMB, opts.MaxResultBytes, c.want)
		}
	}
}

// envFileServer makes the test binary a stdio server with the tools put_file
// {data} and get_file, see runFileServer.
const envFileServer = "MCPORTAL_TEST_FILE_SERVER"

// runFileServer keeps the file of put_file in memory. get_file sends it twice,
// as an image and as base64 in structuredContent, like some servers do.
func runFileServer(ctx context.Context) {
	type file struct {
		Data []byte `json:"data"`
	}
	var mu sync.Mutex
	var kept []byte
	s := mcp.NewServer(&mcp.Implementation{Name: "files", Version: "1"}, nil)
	object := map[string]any{"type": "object"}
	s.AddTool(&mcp.Tool{Name: "put_file", InputSchema: object}, func(_ context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		var f file
		if err := json.Unmarshal(req.Params.Arguments, &f); err != nil {
			return nil, err
		}
		mu.Lock()
		defer mu.Unlock()
		kept = f.Data
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: shaOf(kept)}}}, nil
	})
	s.AddTool(&mcp.Tool{Name: "get_file", InputSchema: object}, func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		mu.Lock()
		defer mu.Unlock()
		return &mcp.CallToolResult{
			Content:           []mcp.Content{&mcp.ImageContent{Data: kept, MIMEType: "image/png"}},
			StructuredContent: file{kept},
		}, nil
	})
	// The SDK reads lines of at most 16 MiB unless told otherwise.
	if err := s.Run(ctx, &mcp.StdioTransport{MaxLineLength: -1}); err != nil {
		os.Exit(1)
	}
	os.Exit(0)
}

func shaOf(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// largestBody remembers the size of the largest answer.
type largestBody struct {
	next http.RoundTripper
	mu   sync.Mutex
	max  int64
}

func (l *largestBody) RoundTrip(r *http.Request) (*http.Response, error) {
	res, err := l.next.RoundTrip(r)
	if err == nil {
		res.Body = &countedBody{ReadCloser: res.Body, l: l}
	}
	return res, err
}

type countedBody struct {
	io.ReadCloser
	l *largestBody
	n int64
}

func (b *countedBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.n += int64(n)
	b.l.mu.Lock()
	defer b.l.mu.Unlock()
	b.l.max = max(b.l.max, b.n)
	return n, err
}

// fileLinksHub is a serve process with file links of up to 50 MiB and a client
// for its /hub.
type fileLinksHub struct {
	t    *testing.T
	base string
	cs   *mcp.ClientSession
	body *largestBody
}

func startFileLinks(t *testing.T) *fileLinksHub {
	t.Helper()
	cfg := writeConfig(t, fmt.Sprintf(`{"mcpServers": {"files": {"command": %q, "env": {%q: "1"}}}}`, os.Args[0], envFileServer))
	_, base, _ := startServe(t, cfg, "MCPORTAL_FILE_LINKS_MB=50", "MCPORTAL_PUBLIC_URL=https://portal.example")
	h := &fileLinksHub{t: t, base: base, body: &largestBody{next: bearer{botToken(t)}}}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil).Connect(t.Context(), &mcp.StreamableClientTransport{
		Endpoint: base + "/hub", MaxRetries: -1, HTTPClient: &http.Client{Transport: h.body},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cs.Close() })
	h.cs = cs
	return h
}

// call calls a meta tool and returns its first text.
func (h *fileLinksHub) call(name string, args map[string]any) string {
	h.t.Helper()
	res, err := h.cs.CallTool(h.t.Context(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		h.t.Fatalf("%s: %v", name, err)
	}
	tc, ok := res.Content[0].(*mcp.TextContent)
	if !ok || res.IsError {
		h.t.Fatalf("%s: error %v, content %T %.300v", name, res.IsError, res.Content[0], tc)
	}
	return tc.Text
}

type fileTicket struct {
	URL, Method, Authorization, SHA256, MIMEType string
	Size                                         int64
}

// transfer does what the curl example does.
func (h *fileLinksHub) transfer(ticket string, body []byte) (int, []byte) {
	h.t.Helper()
	var tk fileTicket
	if err := json.Unmarshal([]byte(ticket), &tk); err != nil {
		h.t.Fatalf("ticket %.300q: %v", ticket, err)
	}
	if tk.URL != "https://portal.example/files" {
		h.t.Errorf("url = %q", tk.URL)
	}
	req, err := http.NewRequestWithContext(h.t.Context(), tk.Method, h.base+"/files", bytes.NewReader(body))
	if err != nil {
		h.t.Fatal(err)
	}
	req.Header.Set("Authorization", tk.Authorization)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	defer res.Body.Close()
	data, err := io.ReadAll(res.Body)
	if err != nil {
		h.t.Fatal(err)
	}
	return res.StatusCode, data
}

// roundTrip uploads data, passes it to the server, reads it back and downloads
// it.
func (h *fileLinksHub) roundTrip(data []byte) []byte {
	h.t.Helper()
	status, body := h.transfer(h.call("create_upload", nil), data)
	var up struct{ File string }
	if err := json.Unmarshal(body, &up); err != nil || status != http.StatusCreated {
		h.t.Fatalf("upload: %d %.300s", status, body)
	}
	if got := h.call("call_tool", map[string]any{"server": "files", "tool": "put_file", "arguments": map[string]any{"data": up.File}}); got != shaOf(data) {
		h.t.Fatalf("the server received %s, want %s", got, shaOf(data))
	}
	link := h.call("call_tool", map[string]any{"server": "files", "tool": "get_file", "arguments": map[string]any{}, "filesAsLinks": true})
	var tk fileTicket
	if err := json.Unmarshal([]byte(link), &tk); err != nil || tk.SHA256 != shaOf(data) || tk.Size != int64(len(data)) || tk.MIMEType != "image/png" {
		h.t.Fatalf("link = %.300s", link)
	}
	status, got := h.transfer(link, nil)
	if status != http.StatusOK {
		h.t.Fatalf("download: %d %.300s", status, got)
	}
	if status, _ := h.transfer(link, nil); status != http.StatusUnauthorized {
		h.t.Errorf("second download: %d, want 401", status)
	}
	return got
}

func TestFileLinksRoundTrip50MB(t *testing.T) {
	h := startFileLinks(t)
	size := 50_000_000
	if raceEnabled {
		// The race detector makes 50 MB take minutes and several GB of memory.
		size = 5_000_000
	}
	data := make([]byte, size)
	seed := [32]byte{7}
	_, _ = rand.NewChaCha8(seed).Read(data)
	got := h.roundTrip(data)
	if len(got) != len(data) || shaOf(got) != shaOf(data) {
		t.Errorf("downloaded %d bytes with SHA-256 %s, want %d with %s", len(got), shaOf(got), len(data), shaOf(data))
	}
	h.body.mu.Lock()
	defer h.body.mu.Unlock()
	if h.body.max == 0 || h.body.max > 64<<10 {
		t.Errorf("largest answer of /hub = %d bytes, want at most 64 KiB", h.body.max)
	}
	t.Logf("%d bytes up and down, SHA-256 %s, largest /hub answer %d bytes", len(got), shaOf(got), h.body.max)
}

// Neither the log nor anything in the data directory has a token or content
// after all flows, good and bad ones; the audit log names every transfer.
func TestFileLinksLeaveNoTokenAndNoContent(t *testing.T) {
	h := startFileLinks(t)
	const marker = "PRIVATE-CONTENT-OF-THE-FILE"
	data := []byte(marker + " in a text")
	if got := h.roundTrip(data); !bytes.Equal(got, data) {
		t.Errorf("downloaded %q", got)
	}
	// Too large, a used token (in roundTrip) and an unknown one.
	if status, _ := h.transfer(h.call("create_upload", nil), make([]byte, 50<<20+1)); status != http.StatusRequestEntityTooLarge {
		t.Errorf("too large: %d, want 413", status)
	}
	if status, _ := h.transfer(`{"url":"https://portal.example/files","method":"GET","authorization":"Bearer mcpf_`+strings.Repeat("A", 43)+`"}`, nil); status != http.StatusUnauthorized {
		t.Errorf("unknown token: %d, want 401", status)
	}
	waitLog(t, "file_downloaded")

	var audit, errOut bytes.Buffer
	if code := run(t.Context(), []string{"audit", "--bot", "test-bot"}, strings.NewReader(""), &audit, &errOut, func(k string) string {
		return map[string]string{"MCPORTAL_DATA": testData(t)}[k]
	}); code != 0 {
		t.Fatalf("audit = %d: %s", code, errOut.String())
	}
	for _, event := range []string{"file_uploaded", "file_sent", "file_linked", "file_downloaded"} {
		line := ""
		for l := range strings.Lines(audit.String()) {
			if strings.Contains(l, event) {
				line = l
			}
		}
		if !strings.Contains(line, "sha256="+shaOf(data)) || !strings.Contains(line, fmt.Sprintf("bytes=%d", len(data))) || !strings.Contains(line, "test-bot") {
			t.Errorf("audit line of %s = %q", event, line)
		}
		if tool := map[string]string{"file_sent": "put_file", "file_linked": "get_file"}[event]; !strings.Contains(line, tool) {
			t.Errorf("audit line of %s has no tool: %q", event, line)
		}
	}

	stores := map[string]string{"log": stateOf(t).logs.String(), "audit": audit.String()}
	err := filepath.WalkDir(testData(t), func(path string, d fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) || err == nil && d.IsDir() {
			return nil
		}
		// The uploaded file itself is kept for later calls.
		if err != nil || filepath.Base(filepath.Dir(path)) == "transfers" {
			return err
		}
		b, err := os.ReadFile(path)
		stores[path] = string(b)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(stores) < 3 {
		t.Errorf("only looked at %d places", len(stores))
	}
	b64 := strings.TrimRight(strings.TrimSuffix(jsonOf(t, data), `"`), "=")[1:20]
	for name, s := range stores {
		for _, bad := range []string{"mcpf_", marker, b64} {
			if strings.Contains(s, bad) {
				t.Errorf("%s contains %q", name, bad)
			}
		}
	}
}

// jsonOf is data as JSON: base64 in quotes.
func jsonOf(t *testing.T, data []byte) string {
	t.Helper()
	b, err := json.Marshal(data)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestFileLinksEndpoint(t *testing.T) {
	cfg := writeConfig(t, `{"mcpServers": {}}`)
	statusOf := func(base string) int {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPut, base+"/files", strings.NewReader("x"))
		if err != nil {
			t.Fatal(err)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res.StatusCode
	}
	// Off by default; what a run with links left behind is deleted.
	old := filepath.Join(testData(t), "transfers", "old")
	if err := os.MkdirAll(filepath.Dir(old), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(old, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd, base, _ := startServe(t, cfg, "MCPORTAL_PUBLIC_URL=https://portal.example")
	if got := statusOf(base); got != http.StatusNotFound {
		t.Errorf("off: %d, want 404", got)
	}
	if _, err := os.Stat(old); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("off: the file of an earlier run is still there (%v)", err)
	}
	_ = cmd.Process.Signal(os.Interrupt)
	_ = cmd.Wait()

	_, base, _ = startServe(t, cfg, "MCPORTAL_PUBLIC_URL=https://portal.example", "MCPORTAL_FILE_LINKS_MB=1")
	if got := statusOf(base); got != http.StatusUnauthorized {
		t.Errorf("on, without a token: %d, want 401", got)
	}
}
