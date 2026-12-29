package hub

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/WackEarl/mcportal/internal/clock"
	"github.com/WackEarl/mcportal/internal/fileref"
	"github.com/WackEarl/mcportal/internal/files"
	"github.com/WackEarl/mcportal/internal/supervisor"
	"github.com/WackEarl/mcportal/internal/testutil/fakemcp"
)

const testMaxFile = 6 << 20

// openGuard lets every bot in; the limits and failures are tested in files.
type openGuard struct{}

func (openGuard) Reject(*http.Request) error { return errors.New("rejected") }

func (openGuard) Acquire(string) (func(), bool) { return func() {}, true }

func (openGuard) WriteError(w http.ResponseWriter, _ error) { w.WriteHeader(http.StatusUnauthorized) }

type fileEnv struct {
	*env
	files *files.Store
	clk   *clock.Fake
	dir   string

	mu  sync.Mutex
	got []files.Event
}

// newFileEnv is newEnv with file links switched on.
func newFileEnv(t *testing.T, extra map[string]any) *fileEnv {
	t.Helper()
	e := &fileEnv{clk: clock.NewFake(time.Unix(1_800_000_000, 0)), dir: filepath.Join(t.TempDir(), "transfers")}
	var err error
	e.files, err = files.New(files.Options{
		Dir: e.dir, MaxFile: testMaxFile, URL: "https://portal.example/files", Clock: e.clk, Guard: openGuard{},
		Active: func(context.Context, string) (bool, error) { return true, nil },
		Audit: func(_ context.Context, ev files.Event) error {
			e.mu.Lock()
			defer e.mu.Unlock()
			e.got = append(e.got, ev)
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	all := map[string]any{"@files": e.files}
	maps.Copy(all, extra)
	e.env = newEnv(t, all)
	return e
}

// events are the names of the audit events so far, without the uploads.
func (e *fileEnv) events() []files.Event {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.DeleteFunc(slices.Clone(e.got), func(ev files.Event) bool { return ev.Name == files.EventUploaded })
}

func (e *fileEnv) transfer(method, authorization string, body []byte) *httptest.ResponseRecorder {
	e.t.Helper()
	req := httptest.NewRequestWithContext(e.t.Context(), method, "/files", bytes.NewReader(body))
	req.Header.Set("Authorization", authorization)
	rec := httptest.NewRecorder()
	e.files.ServeHTTP(rec, req)
	return rec
}

// upload uploads data for bot and returns the reference.
func (e *fileEnv) upload(bot string, data []byte) string {
	e.t.Helper()
	tk, err := e.files.NewUpload(bot)
	if err != nil {
		e.t.Fatal(err)
	}
	rec := e.transfer(http.MethodPut, tk.Authorization, data)
	var out struct{ File string }
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || rec.Code != http.StatusCreated {
		e.t.Fatalf("upload: %d %s", rec.Code, rec.Body)
	}
	return out.File
}

func (e *fileEnv) onDisk() int {
	e.t.Helper()
	entries, err := filepath.Glob(filepath.Join(e.dir, "*"))
	if err != nil {
		e.t.Fatal(err)
	}
	return len(entries)
}

func callArgs(server, tool string, arguments any) map[string]any {
	return map[string]any{"server": server, "tool": tool, "arguments": arguments}
}

// noise is n bytes that are not text.
func noise(n int) []byte { return bytes.Repeat([]byte{0xff, 0x00, 0x7f, 0x80}, n/4+1)[:n] }

func TestFileCreateUpload(t *testing.T) {
	e := newFileEnv(t, nil)
	var out struct {
		URL, Method, Authorization, Curl string
		MaxBytes                         int64
		ExpiresAt                        time.Time
	}
	e.ok(ToolCreateUpload, nil, &out)
	if out.URL != "https://portal.example/files" || out.Method != http.MethodPut || out.MaxBytes != testMaxFile ||
		!out.ExpiresAt.Equal(e.clk.Now().Add(files.TokenTTL)) || !strings.Contains(out.Curl, out.Authorization) {
		t.Errorf("create_upload = %+v", out)
	}
	if rec := e.transfer(http.MethodPut, out.Authorization, []byte("x")); rec.Code != http.StatusCreated {
		t.Errorf("upload = %d", rec.Code)
	}
	for range files.MaxOpenUploads {
		e.ok(ToolCreateUpload, nil, &out)
	}
	e.fails(ToolCreateUpload, nil, CodeFileError)
}

func TestFileToolsExistOnlyWhenOn(t *testing.T) {
	for name, e := range map[string]*env{"on": newFileEnv(t, nil).env, "off": newEnv(t, nil)} {
		res, err := e.client.ListTools(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		data, _ := json.Marshal(res.Tools)
		for _, s := range []string{ToolCreateUpload, "filesAsLinks"} {
			if got := strings.Contains(string(data), s); got != (name == "on") {
				t.Errorf("%s: tool list has %q: %v", name, s, got)
			}
		}
	}
}

// Without file links a reference is text like any other and filesAsLinks is an
// unknown field.
func TestFileReferenceIsTextWhenOff(t *testing.T) {
	e := newEnv(t, nil)
	for _, s := range []string{"mcportal-file:sha256:" + strings.Repeat("0a", 32) + ":5", "mcportal-file:nonsense"} {
		a := callArgs("local", "echo", map[string]any{"text": s})
		a["filesAsLinks"] = "what"
		if got := text(e.call(ToolCallTool, a)); got != s {
			t.Errorf("echo(%q) = %q", s, got)
		}
	}
}

func TestFileReachesTheServerAsBase64(t *testing.T) {
	e := newFileEnv(t, nil)
	one, two := noise(1000), []byte("second")
	refOne, refTwo := e.upload("alpha", one), e.upload("alpha", two)
	b64 := base64.StdEncoding.EncodeToString
	for _, server := range []string{"local", "remote"} {
		// Everything but the values that are references stays the same, also a
		// key, a text that only contains one and the way numbers are written.
		form := `{"%[1]s":"x %[1]s","a":"%[2]s","b":[1.50,"%[3]s",{"c":"%[2]s","d":"\"mcportal-file:\\"}],"z":"→<&>"}`
		got := text(e.call(ToolCallTool, callArgs(server, "raw_args", rawJSON(fmt.Sprintf(form, refOne, refOne, refTwo)))))
		want := text(e.call(ToolCallTool, callArgs(server, "raw_args", rawJSON(fmt.Sprintf(form, refOne, b64(one), b64(two))))))
		if got != want || !strings.Contains(got, b64(one)) {
			t.Errorf("%s received\n%s\nwant\n%s", server, got, want)
		}
	}
	r1, _ := fileref.Parse(refOne)
	r2, _ := fileref.Parse(refTwo)
	var want []files.Event
	for _, server := range []string{"local", "remote"} {
		for _, r := range []fileref.Ref{r1, r2} {
			want = append(want, files.Event{Name: files.EventSent, Bot: "alpha", Server: server, Tool: "raw_args", SHA256: r.SHA256, Size: r.Size})
		}
	}
	if got := e.events(); !slices.Equal(got, want) {
		t.Errorf("events = %+v\nwant %+v", got, want)
	}
}

func TestFileReferenceRefusals(t *testing.T) {
	e := newFileEnv(t, nil)
	call := func(c *env, arguments any) string {
		t.Helper()
		return c.fails(ToolCallTool, callArgs("local", "raw_args", arguments), CodeInvalidArguments)
	}
	old := e.upload("alpha", []byte("old"))
	e.clk.Advance(files.UploadTTL)
	ref := e.upload("alpha", []byte("content"))

	// Not its own, expired or never there: the bot cannot tell which.
	unknown := call(e.env, map[string]any{"f": "mcportal-file:sha256:" + strings.Repeat("0", 64) + ":5"})
	if got := call(e.env, map[string]any{"f": old}); got != unknown {
		t.Errorf("expired: %q, want %q", got, unknown)
	}
	if got := call(e.clientFor("beta"), map[string]any{"f": ref}); got != unknown {
		t.Errorf("file of another bot: %q, want %q", got, unknown)
	}

	for _, s := range []string{"mcportal-file:", ref + " ", ref[:len(ref)-1] + "x", "mcportal-file:sha256:" + strings.Repeat("A", 64) + ":7"} {
		if got := call(e.env, map[string]any{"a": []any{s}}); !strings.Contains(got, "no file reference") {
			t.Errorf("%q: %s", s, got)
		}
	}
	// An escaped character makes no difference: the arguments are canonical.
	call(e.env, rawJSON(`{"f":"\u006dcportal-file:x"}`))

	if got := e.events(); len(got) != 0 {
		t.Errorf("events = %+v, want none", got)
	}
}

// Every reference counts, also a repeated one: that is what the arguments grow
// to. The check comes before the lookup, so nothing is read for it.
func TestFileSizesAddUp(t *testing.T) {
	e := newFileEnv(t, orderServers())
	half := e.upload("alpha", noise(testMaxFile/2))
	one := e.upload("alpha", []byte("1"))
	got := e.fails(ToolCallTool, callArgs("ord", "echo", map[string]any{"text": "x", "f": []any{half, half, one}}), CodeInvalidArguments)
	if !strings.Contains(got, "larger than") {
		t.Errorf("answer = %q", got)
	}
	// Sizes that nobody uploaded cannot overflow the sum.
	huge := "mcportal-file:sha256:" + strings.Repeat("0", 64) + ":9223372036854775807"
	if got := e.fails(ToolCallTool, callArgs("ord", "echo", map[string]any{"f": []any{huge, huge, huge}}), CodeInvalidArguments); !strings.Contains(got, "larger than") {
		t.Errorf("answer = %q", got)
	}
	reqs, err := e.store.ListRequests(t.Context(), false)
	if err != nil || len(reqs) != 0 {
		t.Errorf("requests = %v %v, want none", reqs, err)
	}
	// Exactly the limit passes this stage and reaches the gate.
	lockedDetail(t, e.call(ToolCallTool, callArgs("ord", "echo", map[string]any{"text": "x", "f": []any{half, half}})))
}

func TestFileInALockedCall(t *testing.T) {
	cmd, args := fakemcp.StdioCommand()
	e := newFileEnv(t, map[string]any{"lk": map[string]any{"command": cmd, "args": args, "env": fakemcp.StdioEnv(),
		"unlock": map[string]any{"tools": []string{"raw_args"}}}})
	data := []byte("the content")
	call := func(ref string) *mcp.CallToolResult {
		return e.call(ToolCallTool, callArgs("lk", "raw_args", map[string]any{"f": ref}))
	}
	ref := e.upload("alpha", data)
	u := lockedDetail(t, call(ref))
	reqs, err := e.store.ListRequests(t.Context(), false)
	if err != nil {
		t.Fatal(err)
	}
	// The operator sees the reference: hash and size, not the content.
	if s := fmt.Sprintf("%+v", reqs); !strings.Contains(s, ref) || strings.Contains(s, base64.StdEncoding.EncodeToString(data)) {
		t.Errorf("request = %s", s)
	}
	if _, err := e.unlock.Decide(t.Context(), u.RequestID, true, nil, "cli", "operator"); err != nil {
		t.Fatal(err)
	}
	// Another file is another call. The approved one expires, and the same
	// content uploaded again has the same reference.
	lockedDetail(t, call(e.upload("alpha", []byte("other"))))
	e.clk.Advance(files.UploadTTL)
	e.fails(ToolCallTool, callArgs("lk", "raw_args", map[string]any{"f": ref}), CodeInvalidArguments)
	if again := e.upload("alpha", data); again != ref {
		t.Fatalf("second upload = %s, want %s", again, ref)
	}
	if got, want := text(call(ref)), `{"f":"`+base64.StdEncoding.EncodeToString(data)+`"}`; got != want {
		t.Errorf("approved call = %s, want %s", got, want)
	}
	lockedDetail(t, call(ref))
	if n := len(e.events()); n != 1 {
		t.Errorf("%d files sent, want 1", n)
	}
}

func TestFileServerListAndFilterHold(t *testing.T) {
	e := newFileEnv(t, nil)
	e.hub.SetAccess(accessOf(t, `{"beta": {"servers": ["filtered"]}}`))
	beta := e.clientFor("beta")
	ref := e.upload("beta", []byte("x"))
	beta.fails(ToolCallTool, callArgs("local", "raw_args", map[string]any{"f": ref}), CodeUnknownServer)
	beta.fails(ToolCallTool, callArgs("filtered", "raw_args", map[string]any{"f": ref}), CodeUnknownTool)
	if got := e.events(); len(got) != 0 {
		t.Errorf("events = %+v, want none", got)
	}
}

func TestFileSecretScanOfUploads(t *testing.T) {
	e := newFileEnv(t, secretServers())
	rec := &secretRecorder{}
	e.hub.opts.OnSecret = rec.on
	secret := []byte("token " + ghToken)
	ref := e.upload("alpha", secret)
	call := func(server, tool, ref string) *mcp.CallToolResult {
		return e.call(ToolCallTool, callArgs(server, tool, map[string]any{"f": ref}))
	}
	for _, c := range []struct {
		server, tool string
	}{{"sblock", "raw_args"}, {"sargs", "raw_args"}, {"slocked", "send_mail"}} {
		if p := payloadOf2(t, call(c.server, c.tool, ref)); p.Code != CodeSecretDetected {
			t.Errorf("%s: code %q, want %q", c.server, p.Code, CodeSecretDetected)
		}
	}
	if got := e.events(); len(got) != 0 {
		t.Errorf("events = %+v, want nothing sent", got)
	}
	// The refused call used neither its limit nor asked for an unlock.
	lockedDetail(t, e.call(ToolCallTool, callArgs("slocked", "send_mail", map[string]any{"to": "ops"})))

	before := len(rec.events())
	if res := call("swarn", "raw_args", ref); res.IsError {
		t.Errorf("a server that warns got nothing: %s", text(res))
	}
	evs := rec.events()[before:]
	if len(evs) == 0 || evs[0].Direction != DirectionArguments || strings.Contains(fmt.Sprintf("%+v", evs), ghToken) {
		t.Errorf("findings = %+v, want one for the arguments without the secret", evs)
	}
	// Only text is looked at.
	if res := call("sargs", "raw_args", e.upload("alpha", append([]byte{0xff}, secret...))); res.IsError {
		t.Errorf("a file that is no text was refused: %s", text(res))
	}
}

// The files are looked up after the tool is known and before anything that
// costs: the schema check, the scan, the limit and the gate.
func TestFileStageOrder(t *testing.T) {
	e := newFileEnv(t, orderServers())
	rec := &secretRecorder{}
	e.hub.opts.OnSecret = rec.on
	e.wake("ord")
	unknown := "mcportal-file:sha256:" + strings.Repeat("0", 64) + ":5"
	// Everything after the file stage would refuse this call as well.
	bad := map[string]any{"text": 5, "x": ghToken, "f": unknown}
	e.fails(ToolCallTool, callArgs("ord", "fail", bad), CodeUnknownTool)
	e.fails(ToolCallTool, callArgs("ord", "nope", bad), CodeUnknownTool)
	if got := e.fails(ToolCallTool, callArgs("ord", "echo", rawJSON(`{"f":"`+unknown+`","f":1}`)), CodeInvalidArguments); strings.Contains(got, "a file in the arguments") {
		t.Errorf("ambiguous arguments: %s", got)
	}
	if got := e.fails(ToolCallTool, callArgs("ord", "echo", bad), CodeInvalidArguments); !strings.Contains(got, "a file in the arguments") {
		t.Errorf("unknown file: %s", got)
	}
	reqs, err := e.store.ListRequests(t.Context(), false)
	if err != nil || len(reqs) != 0 || len(rec.events()) != 0 {
		t.Errorf("requests = %v (%v), findings = %v, want none", reqs, err, rec.events())
	}
	// The schema check and the scan see the reference and act before the gate.
	ref := e.upload("alpha", []byte(ghToken))
	e.fails(ToolCallTool, callArgs("ord", "echo", map[string]any{"text": 5, "f": ref}), CodeInvalidArguments)
	e.fails(ToolCallTool, callArgs("ord", "echo", map[string]any{"text": ref}), CodeSecretDetected)
	lockedDetail(t, e.call(ToolCallTool, callArgs("ord", "echo", map[string]any{"text": e.upload("alpha", []byte("ok"))})))
}

// A target server with a limit of its own answers 413: the bot learns that, and
// the server is not taken for broken.
func TestFileTooLargeForTheTargetServer(t *testing.T) {
	var sessions, refused atomic.Int32
	server := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { sessions.Add(1); return fakemcp.NewServer() }, nil)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ContentLength > 4096 {
			refused.Add(1)
			http.Error(w, "PayloadTooLargeError", http.StatusRequestEntityTooLarge)
			return
		}
		server.ServeHTTP(w, r)
	}))
	t.Cleanup(up.Close)
	e := newFileEnv(t, map[string]any{"small": map[string]any{"url": up.URL}})
	call := func(ref string) *mcp.CallToolResult {
		return e.call(ToolCallTool, callArgs("small", "raw_args", map[string]any{"f": ref}))
	}
	small := e.upload("alpha", []byte("small"))
	if res := call(small); res.IsError {
		t.Fatalf("small file: %s", text(res))
	}
	before := sessions.Load()
	for _, size := range []int{5000, 5 << 20} {
		n := refused.Load()
		res := call(e.upload("alpha", noise(size)))
		if p := payloadOf2(t, res); p.Code != CodeUpstreamError || !strings.Contains(text(res), "413") || !strings.Contains(text(res), "too large") {
			t.Errorf("%d bytes: %s", size, text(res))
		}
		if got := refused.Load() - n; got != 1 {
			t.Errorf("%d bytes: %d requests, want 1", size, got)
		}
		info, err := e.sv.Info("small")
		if err != nil || info.Status != supervisor.StatusUp {
			t.Errorf("%d bytes: status %v (%v), want up", size, info.Status, err)
		}
	}
	if res := call(small); res.IsError {
		t.Errorf("small file afterwards: %s", text(res))
	}
	if got := sessions.Load(); got != before {
		t.Errorf("%d new sessions, want none", got-before)
	}
}

// A file that changed on the disk is not what was scanned and approved.
func TestFileChangedOnDiskIsNotSent(t *testing.T) {
	e := newFileEnv(t, nil)
	ref := e.upload("alpha", []byte("content"))
	names, _ := filepath.Glob(filepath.Join(e.dir, "*"))
	if len(names) != 1 {
		t.Fatalf("files = %v", names)
	}
	if err := os.WriteFile(names[0], []byte("CONTENT"), 0o600); err != nil {
		t.Fatal(err)
	}
	e.fails(ToolCallTool, callArgs("local", "raw_args", map[string]any{"f": ref}), CodeFileError)
	if got := e.events(); len(got) != 0 {
		t.Errorf("events = %+v, want none", got)
	}
}
