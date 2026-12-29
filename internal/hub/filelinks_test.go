package hub

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/WackEarl/mcportal/internal/auth"
	"github.com/WackEarl/mcportal/internal/fileref"
	"github.com/WackEarl/mcportal/internal/files"
)

// resultHub is a hub like that of e whose servers always answer res, and a
// function that calls it as alpha.
func (e *fileEnv) resultHub(res *mcp.CallToolResult) (h *Hub, call func(server string, links bool) *mcp.CallToolResult) {
	h = New(resultBackend{Backend: e.sv, res: res}, Options{Version: "test", MaxBodyBytes: 1 << 20, Files: e.files})
	return h, func(server string, links bool) *mcp.CallToolResult {
		e.t.Helper()
		out, err := h.callTool(auth.WithBot(e.t.Context(), "alpha"), &mcp.CallToolRequest{Params: &mcp.CallToolParamsRaw{Name: ToolCallTool,
			Arguments: json.RawMessage(fmt.Sprintf(`{"server":%q,"tool":"raw_args","arguments":{},"filesAsLinks":%v}`, server, links))}})
		if err != nil {
			e.t.Fatal(err)
		}
		return out
	}
}

type gotLink struct {
	URL, Method, Authorization, SHA256, MIMEType, Curl string
	Size                                               int64
	ExpiresAt                                          time.Time
}

func TestFilesAsLinks(t *testing.T) {
	e := newFileEnv(t, nil)
	image, audio, blob := noise(3000), noise(500), []byte("%PDF")
	res := &mcp.CallToolResult{
		Content: []mcp.Content{
			&mcp.TextContent{Text: "before"},
			&mcp.ImageContent{Data: image, MIMEType: "image/png", Annotations: &mcp.Annotations{Priority: 1}},
			&mcp.AudioContent{Data: audio, MIMEType: "audio/wav"},
			&mcp.EmbeddedResource{Resource: &mcp.ResourceContents{URI: "file:///x.pdf", MIMEType: "application/pdf", Blob: blob}},
			&mcp.EmbeddedResource{Resource: &mcp.ResourceContents{URI: "file:///x.txt", Text: "text"}},
			&mcp.ResourceLink{URI: "file:///y", Name: "y"},
		},
		StructuredContent: map[string]any{"data": base64.StdEncoding.EncodeToString(image), "n": 1.0},
	}
	before, _ := json.Marshal(res)
	_, call := e.resultHub(res)

	plain := call("local", false)
	if !slices.Equal(plain.Content, res.Content) || e.onDisk() != 0 {
		t.Errorf("without filesAsLinks the answer changed: %+v", plain.Content)
	}

	out := call("local", true)
	if out.IsError || len(out.Content) != len(res.Content) {
		t.Fatalf("result = %+v", out)
	}
	for _, i := range []int{0, 4, 5} {
		if out.Content[i] != res.Content[i] {
			t.Errorf("content[%d] changed", i)
		}
	}
	if s, _ := json.Marshal(out); bytes.Contains(s, []byte(base64.StdEncoding.EncodeToString(image)[:200])) {
		t.Error("the answer still has the base64 of the image")
	}
	for i, want := range map[int]struct {
		data []byte
		mime string
	}{1: {image, "image/png"}, 2: {audio, "audio/wav"}, 3: {blob, "application/pdf"}} {
		tc, ok := out.Content[i].(*mcp.TextContent)
		if !ok {
			t.Fatalf("content[%d] is a %T", i, out.Content[i])
		}
		var l gotLink
		if err := json.Unmarshal([]byte(tc.Text), &l); err != nil {
			t.Fatal(err)
		}
		if l.URL != "https://portal.example/files" || l.Method != http.MethodGet || l.MIMEType != want.mime || l.Size != int64(len(want.data)) ||
			!l.ExpiresAt.Equal(e.clk.Now().Add(files.TokenTTL)) || !strings.Contains(l.Curl, l.Authorization) {
			t.Errorf("link = %+v", l)
		}
		rec := e.transfer(http.MethodGet, l.Authorization, nil)
		if !bytes.Equal(rec.Body.Bytes(), want.data) {
			t.Errorf("content[%d]: download = %d with %d bytes, want %d", i, rec.Code, rec.Body.Len(), len(want.data))
		}
		if ref, ok := fileref.Parse(fmt.Sprintf("mcportal-file:sha256:%s:%d", l.SHA256, l.Size)); !ok || !slices.ContainsFunc(e.events(), func(ev files.Event) bool {
			return ev == files.Event{Name: files.EventLinked, Bot: "alpha", Server: "local", Tool: "raw_args", SHA256: ref.SHA256, Size: ref.Size}
		}) {
			t.Errorf("content[%d]: no event for %+v", i, l)
		}
	}
	if out.Content[1].(*mcp.TextContent).Annotations == nil {
		t.Error("the annotations are lost")
	}
	if after, _ := json.Marshal(res); !bytes.Equal(after, before) {
		t.Error("the result of the server was changed")
	}
	if n := e.onDisk(); n != 0 {
		t.Errorf("%d files left after the downloads", n)
	}
}

// An answer that cannot be handed out is an error that says that the tool ran,
// without its data, and leaves no file.
func TestFilesAsLinksWithoutRoom(t *testing.T) {
	e := newFileEnv(t, nil)
	images := func(n, size int) *mcp.CallToolResult {
		res := &mcp.CallToolResult{}
		for range n {
			res.Content = append(res.Content, &mcp.ImageContent{Data: noise(size), MIMEType: "image/png"})
		}
		return res
	}
	for name, res := range map[string]*mcp.CallToolResult{
		"too large":      images(1, testMaxFile+1),
		"too many":       images(files.MaxDownloads+1, 1),
		"together":       images(files.MaxDownloadFactor+1, testMaxFile),
		"last too large": {Content: append(images(2, 5).Content, images(1, testMaxFile+1).Content...)},
	} {
		_, call := e.resultHub(res)
		out := call("local", true)
		if p := payloadOf2(t, out); p.Code != CodeFileError || !strings.Contains(text(out), "already run") || len(out.Content) != 1 {
			t.Errorf("%s: %q %s", name, p.Code, text(out))
		}
		if n := e.onDisk(); n != 0 {
			t.Errorf("%s: %d files left", name, n)
		}
	}
	if got := e.events(); len(got) != 0 {
		t.Errorf("events = %+v, want none", got)
	}
}

func TestFileSecretScanOfDownloads(t *testing.T) {
	e := newFileEnv(t, secretServers())
	res := func(data []byte) *mcp.CallToolResult {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.EmbeddedResource{Resource: &mcp.ResourceContents{URI: "file:///x", Blob: data}}}}
	}
	secret := []byte("token " + ghToken)
	h, call := e.resultHub(res(secret))
	rec := &secretRecorder{}
	h.opts.OnSecret = rec.on
	out := call("sres", true)
	if p := payloadOf2(t, out); p.Code != CodeSecretDetected || !strings.Contains(text(out), "already run") {
		t.Errorf("answer = %s", text(out))
	}
	if e.onDisk() != 0 || len(e.events()) != 0 {
		t.Errorf("a withheld file was stored: %+v", e.events())
	}
	if evs := rec.events(); len(evs) != 1 || evs[0].Direction != DirectionResult {
		t.Errorf("findings = %+v", evs)
	}
	if out := call("swarn", true); out.IsError || len(rec.events()) != 2 {
		t.Errorf("a server that warns: %s, %d findings", text(out), len(rec.events()))
	}
	if out := call("local", true); out.IsError || len(rec.events()) != 2 {
		t.Errorf("a server without a scan: %s, %d findings", text(out), len(rec.events()))
	}
	_, call = e.resultHub(res(append([]byte{0xff}, secret...)))
	if out := call("sres", true); out.IsError {
		t.Errorf("a file that is no text was withheld: %s", text(out))
	}
	// What the scan of the result withholds makes no link either.
	n := e.onDisk()
	both := res(noise(10))
	both.Content = append(both.Content, &mcp.TextContent{Text: string(secret)})
	_, call = e.resultHub(both)
	if p := payloadOf2(t, call("sres", true)); p.Code != CodeSecretDetected || e.onDisk() != n {
		t.Errorf("code = %q, %d files, want %d", p.Code, e.onDisk(), n)
	}
}

func TestFileCallsAtTheSameTime(t *testing.T) {
	e := newFileEnv(t, orderServers())
	beta, gamma := e.clientFor("beta"), e.clientFor("gamma")
	withLinks := func(server, tool string, arguments any) map[string]any {
		a := callArgs(server, tool, arguments)
		a["filesAsLinks"] = true
		return a
	}
	limited := func(c *env, a map[string]any) {
		t.Helper()
		res := c.call(ToolCallTool, a)
		data, _ := json.Marshal(res.StructuredContent)
		if p := payloadOf2(t, res); p.Code != CodeRateLimited || !strings.Contains(string(data), fmt.Sprintf(`"retryAfterSeconds":%d`, fileCallRetry)) {
			t.Errorf("answer = %s, want %s with a time to wait", data, CodeRateLimited)
		}
	}
	// A call holds its slot until it ends.
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = e.client.CallTool(t.Context(), &mcp.CallToolParams{Name: ToolCallTool, Arguments: withLinks("local", "slow", map[string]any{"ms": 1500})})
	}()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		e.hub.fileSlots.mu.Lock()
		n := e.hub.fileSlots.total
		e.hub.fileSlots.mu.Unlock()
		if n == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the call took no slot")
		}
	}
	limited(e.env, withLinks("local", "raw_args", map[string]any{}))
	limited(e.env, callArgs("local", "raw_args", map[string]any{"f": e.upload("alpha", []byte("x"))}))
	// A call that would need an approval creates no request and keeps its limit.
	limited(e.env, withLinks("ord", "echo", map[string]any{"text": "x"}))
	if res := beta.call(ToolCallTool, withLinks("local", "raw_args", map[string]any{})); res.IsError {
		t.Errorf("another bot: %s", text(res))
	}
	if res := e.call(ToolCallTool, callArgs("local", "raw_args", map[string]any{})); res.IsError {
		t.Errorf("a call without files: %s", text(res))
	}
	release, ok := e.hub.fileSlots.take("beta")
	if !ok {
		t.Fatal("no slot for beta")
	}
	limited(gamma, withLinks("local", "raw_args", map[string]any{}))
	release()
	release() // no effect
	<-done

	reqs, err := e.store.ListRequests(t.Context(), false)
	if err != nil || len(reqs) != 0 {
		t.Errorf("requests = %v %v, want none", reqs, err)
	}
	// Refused calls give their slot back.
	for range 3 {
		e.fails(ToolCallTool, callArgs("local", "raw_args", map[string]any{"f": "mcportal-file:sha256:" + strings.Repeat("0", 64) + ":5"}), CodeInvalidArguments)
	}
	if s := &e.hub.fileSlots; s.total != 0 || len(s.bots) != 0 {
		t.Errorf("slots left: %d %v", s.total, s.bots)
	}
}

func TestFilesAsLinksMustBeABoolean(t *testing.T) {
	e := newFileEnv(t, nil)
	a := callArgs("local", "raw_args", map[string]any{})
	a["filesAsLinks"] = "yes"
	e.fails(ToolCallTool, a, CodeInvalidArguments)
}
