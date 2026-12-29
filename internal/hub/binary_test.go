package hub

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/WackEarl/mcportal/internal/auth"
)

func binaryBytes(n int, seed byte) []byte {
	data := make([]byte, n)
	for i := range data {
		data[i] = byte(i*7) + seed
	}
	return data
}

func asJSON(t *testing.T, v any) string {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestBinaryRepeatedDataIsOmitted(t *testing.T) {
	a, b := binaryBytes(10_000, 1), binaryBytes(10_000, 2)
	b64 := base64.StdEncoding.EncodeToString
	image := func(d []byte) mcp.Content { return &mcp.ImageContent{MIMEType: "image/png", Data: d} }
	// The same length, different content: the last byte differs, after the
	// first compared block.
	other := bytes.Clone(a)
	other[len(other)-1]++
	item := func(s string) map[string]any {
		return map[string]any{"content": []any{map[string]any{"type": "image", "data": s, "mimeType": "image/png"}}}
	}
	ref0 := "[base64 data omitted: same as content[0]]"
	// 189 bytes are 252 characters, 190 are 256.
	short, limit := binaryBytes(189, 3), binaryBytes(190, 3)
	for name, c := range map[string]struct {
		content  []mcp.Content
		in, want any // want nil: unchanged
	}{
		"image": {[]mcp.Content{image(a)}, item(b64(a)), item(ref0)},
		"audio": {[]mcp.Content{&mcp.AudioContent{MIMEType: "audio/wav", Data: a}}, item(b64(a)), item(ref0)},
		"blob": {[]mcp.Content{&mcp.EmbeddedResource{Resource: &mcp.ResourceContents{URI: "file:///x", Blob: a}}},
			item(b64(a)), item(ref0)},
		"two images": {[]mcp.Content{&mcp.TextContent{Text: "two"}, image(a), image(b)},
			[]any{b64(b), b64(a)},
			[]any{"[base64 data omitted: same as content[2]]", "[base64 data omitted: same as content[1]]"}},
		"same data twice": {[]mcp.Content{image(a), image(a)}, b64(a), ref0},
		"deeply nested": {[]mcp.Content{image(a)},
			map[string]any{"a": []any{[]any{map[string]any{"b": map[string]any{"c": b64(a)}}}}},
			map[string]any{"a": []any{[]any{map[string]any{"b": map[string]any{"c": ref0}}}}}},
		"neighbours": {[]mcp.Content{image(a)},
			map[string]any{"d": b64(a), "n": json.Number("12345678901234567890"), "ok": true, "z": nil, "s": "text"},
			map[string]any{"d": ref0, "n": json.Number("12345678901234567890"), "ok": true, "z": nil, "s": "text"}},
		"same length":       {[]mcp.Content{image(a)}, item(b64(other)), nil},
		"no binary item":    {[]mcp.Content{&mcp.TextContent{Text: b64(a)}}, item(b64(a)), nil},
		"nil resource":      {[]mcp.Content{&mcp.EmbeddedResource{}}, item(b64(a)), nil},
		"below the limit":   {[]mcp.Content{image(short)}, b64(short), nil},
		"at the limit":      {[]mcp.Content{image(limit)}, b64(limit), ref0},
		"no structured":     {[]mcp.Content{image(a)}, nil, nil},
		"raw message":       {[]mcp.Content{image(a)}, json.RawMessage(`"` + b64(a) + `"`), nil},
		"error of MCPortal": {[]mcp.Content{image(a)}, errorPayload{Code: CodeLocked, Message: b64(a)}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			res := &mcp.CallToolResult{Content: c.content, StructuredContent: c.in, IsError: true}
			before := asJSON(t, res)
			out := omitRepeatedBinary(res)
			if after := asJSON(t, res); after != before {
				t.Errorf("the original was changed")
			}
			if c.want == nil {
				if out != res {
					t.Errorf("a result without a match was copied")
				}
				return
			}
			if !reflect.DeepEqual(out.StructuredContent, c.want) {
				t.Errorf("structuredContent = %.300s, want %.300s", asJSON(t, out.StructuredContent), asJSON(t, c.want))
			}
			if !out.IsError || !reflect.DeepEqual(out.Content, c.content) {
				t.Errorf("other fields changed")
			}
		})
	}
}

// bodyRecorder keeps what /hub answered.
type bodyRecorder struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (r *bodyRecorder) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.buf.Write(p)
}

func (r *bodyRecorder) RoundTrip(req *http.Request) (*http.Response, error) {
	res, err := http.DefaultTransport.RoundTrip(req)
	if err == nil {
		res.Body = struct {
			io.Reader
			io.Closer
		}{io.TeeReader(res.Body, r), res.Body}
	}
	return res, err
}

func TestBinaryDataIsSentOnce(t *testing.T) {
	e := newEnv(t, secretServers())
	data := binaryBytes(3000, 4)
	encoded := base64.StdEncoding.EncodeToString(data)
	upstream := &mcp.CallToolResult{
		Content: []mcp.Content{&mcp.ImageContent{MIMEType: "image/png", Data: data}},
		StructuredContent: map[string]any{"content": []any{
			map[string]any{"type": "image", "data": encoded, "mimeType": "image/png"}}},
	}
	h := New(resultBackend{Backend: e.sv, res: upstream}, Options{Version: "test", MaxBodyBytes: 1 << 20})
	ts := httptest.NewServer(withTestBot(h.Handler()))
	t.Cleanup(ts.Close)
	rec := &bodyRecorder{}
	client := mcp.NewClient(&mcp.Implementation{Name: "test-bot", Version: "1"}, nil)
	cs, err := client.Connect(t.Context(), &mcp.StreamableClientTransport{
		Endpoint: ts.URL, MaxRetries: -1, HTTPClient: &http.Client{Transport: rec}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cs.Close() })
	rec.mu.Lock()
	rec.buf.Reset()
	rec.mu.Unlock()
	res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: ToolCallTool, Arguments: echoCall("splain", "x")})
	if err != nil || res.IsError {
		t.Fatalf("call failed: %v %s", err, asJSON(t, res))
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if n := strings.Count(rec.buf.String(), encoded); n != 1 {
		t.Errorf("the answer holds the base64 data %d times, want once", n)
	}
	if got, want := asJSON(t, res.Content), asJSON(t, upstream.Content); got != want {
		t.Errorf("content = %.300s, want %.300s", got, want)
	}
}

// The repetition is taken out before the scan of the result: a large image that
// is sent twice is no "scan-limit", and the rest is still scanned.
func TestBinaryRepeatedDataAndSecretScan(t *testing.T) {
	e := newEnv(t, secretServers())
	big := bytes.Repeat([]byte{0xA5}, 12<<20) // 16 MiB as base64
	encoded := base64.StdEncoding.EncodeToString(big)
	call := func(structured map[string]any) *mcp.CallToolResult {
		t.Helper()
		h := New(resultBackend{Backend: e.sv, res: &mcp.CallToolResult{
			Content:           []mcp.Content{&mcp.ImageContent{MIMEType: "image/png", Data: big}},
			StructuredContent: structured,
		}}, Options{Version: "test", MaxBodyBytes: 1 << 20})
		req := &mcp.CallToolRequest{Params: &mcp.CallToolParamsRaw{Name: ToolCallTool,
			Arguments: json.RawMessage(`{"server":"sblock","tool":"echo","arguments":{"text":"x"}}`)}}
		out, err := h.forwardCall(auth.WithBot(t.Context(), "alpha"), req)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	if out := call(map[string]any{"data": encoded}); out.IsError {
		t.Fatalf("large image sent twice: %s", text(out))
	}
	if p := payloadOf2(t, call(map[string]any{"data": encoded, "note": ghToken})); p.Code != CodeSecretDetected || !strings.Contains(p.Message, "github-token") {
		t.Errorf("token next to the image: code %q, message %q", p.Code, p.Message)
	}
}
