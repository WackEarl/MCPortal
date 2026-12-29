package hub

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/WackEarl/mcportal/internal/auth"
	"github.com/WackEarl/mcportal/internal/config"
	"github.com/WackEarl/mcportal/internal/files"
	"github.com/WackEarl/mcportal/internal/redact"
	"github.com/WackEarl/mcportal/internal/supervisor"
	"github.com/WackEarl/mcportal/internal/testutil/fakemcp"
)

const (
	redactValue = "S3CR3T"
	redactLine  = "a: 1\nkey: " + redactValue + "\nb: 2\n"
	redactClean = "a: 1\nkey: [redacted]\nb: 2\n"
)

func redactRules(tool string, fields ...string) []any {
	return []any{map[string]any{"tools": []string{tool}, "fields": fields}}
}

// redactServer is a server that redacts fields in the results of tool.
func redactServer(tool string, fields ...string) map[string]any {
	cmd, args := fakemcp.StdioCommand()
	return map[string]any{"command": cmd, "args": args, "env": fakemcp.StdioEnv(), "redactResults": redactRules(tool, fields...)}
}

// answerBackend answers every call with what call returns.
type answerBackend struct {
	Backend
	call func() (*mcp.CallToolResult, error)
}

func (b answerBackend) Call(context.Context, string, string, any) (*mcp.CallToolResult, error) {
	return b.call()
}

// redactHub is a hub with the servers of sv and answers of its own.
type redactHub struct {
	t    *testing.T
	hub  *Hub
	logs *syncBuffer
}

func newRedactHub(t *testing.T, sv Backend, store *files.Store, answer func() (*mcp.CallToolResult, error)) *redactHub {
	t.Helper()
	logs := &syncBuffer{}
	if answer != nil {
		sv = answerBackend{sv, answer}
	}
	return &redactHub{t, New(sv, Options{Version: "test", MaxBodyBytes: 1 << 20, Files: store,
		Logger: slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))}), logs}
}

func (r *redactHub) call(bot, server, tool string, links bool) *mcp.CallToolResult {
	r.t.Helper()
	res, err := r.hub.callTool(auth.WithBot(r.t.Context(), bot), &mcp.CallToolRequest{Params: &mcp.CallToolParamsRaw{Name: ToolCallTool,
		Arguments: json.RawMessage(fmt.Sprintf(`{"server":%q,"tool":%q,"arguments":{},"filesAsLinks":%v}`, server, tool, links))}})
	if err != nil {
		r.t.Fatal(err)
	}
	if strings.Contains(r.logs.String(), redactValue) {
		r.t.Errorf("the log has the value:\n%s", r.logs.String())
	}
	return res
}

func fixed(res *mcp.CallToolResult) func() (*mcp.CallToolResult, error) {
	return func() (*mcp.CallToolResult, error) { return res, nil }
}

func one(c mcp.Content) *mcp.CallToolResult { return &mcp.CallToolResult{Content: []mcp.Content{c}} }

// Every part of a result that can hold text is redacted, and the result of the
// server is never changed.
func TestRedactEveryPartOfAResult(t *testing.T) {
	e := newEnv(t, map[string]any{"red": redactServer("get_*", "KEY")})
	const v = "key: " + redactValue
	meta := func() mcp.Meta {
		return mcp.Meta{"a": map[string]any{"key": redactValue}, "n": json.Number("12345678901234567890")}
	}
	ann := func() *mcp.Annotations { return &mcp.Annotations{LastModified: v, Audience: []mcp.Role{v}} }
	for name, res := range map[string]*mcp.CallToolResult{
		"text":                 one(&mcp.TextContent{Text: redactLine}),
		"second text":          {Content: []mcp.Content{&mcp.TextContent{Text: "a"}, &mcp.TextContent{Text: `{"key":["` + redactValue + `"]}`}}},
		"text annotations":     one(&mcp.TextContent{Annotations: ann()}),
		"text meta":            one(&mcp.TextContent{Meta: meta()}),
		"image type":           one(&mcp.ImageContent{Data: noise(9), MIMEType: v}),
		"image annotations":    one(&mcp.ImageContent{Data: noise(9), Annotations: ann()}),
		"image meta":           one(&mcp.ImageContent{Data: noise(9), Meta: meta()}),
		"audio type":           one(&mcp.AudioContent{Data: noise(9), MIMEType: v}),
		"audio annotations":    one(&mcp.AudioContent{Data: noise(9), Annotations: ann()}),
		"audio meta":           one(&mcp.AudioContent{Data: noise(9), Meta: meta()}),
		"link address":         one(&mcp.ResourceLink{URI: "https://x.example/?key=" + redactValue, Name: "x"}),
		"link name":            one(&mcp.ResourceLink{Name: v}),
		"link title":           one(&mcp.ResourceLink{Title: v}),
		"link description":     one(&mcp.ResourceLink{Description: v}),
		"link type":            one(&mcp.ResourceLink{MIMEType: v}),
		"link annotations":     one(&mcp.ResourceLink{Annotations: ann()}),
		"link meta":            one(&mcp.ResourceLink{Meta: meta()}),
		"link icon":            one(&mcp.ResourceLink{Icons: []mcp.Icon{{Source: v}}}),
		"link icon type":       one(&mcp.ResourceLink{Icons: []mcp.Icon{{MIMEType: v}}}),
		"link icon size":       one(&mcp.ResourceLink{Icons: []mcp.Icon{{Sizes: []string{v}}}}),
		"link icon theme":      one(&mcp.ResourceLink{Icons: []mcp.Icon{{Theme: v}}}),
		"resource text":        one(&mcp.EmbeddedResource{Resource: &mcp.ResourceContents{URI: "file:///x", Text: redactLine}}),
		"resource address":     one(&mcp.EmbeddedResource{Resource: &mcp.ResourceContents{URI: "file:///x?key=" + redactValue}}),
		"resource type":        one(&mcp.EmbeddedResource{Resource: &mcp.ResourceContents{MIMEType: v}}),
		"resource meta":        one(&mcp.EmbeddedResource{Resource: &mcp.ResourceContents{Meta: meta()}}),
		"resource item meta":   one(&mcp.EmbeddedResource{Resource: &mcp.ResourceContents{}, Meta: meta()}),
		"resource annotations": one(&mcp.EmbeddedResource{Annotations: ann(), Resource: &mcp.ResourceContents{}}),
		"structured content":   {StructuredContent: map[string]any{"l": []any{map[string]any{"Key": 5, "text": redactLine}}, "n": json.Number("12345678901234567890")}},
		"structured text":      {StructuredContent: "key: " + redactValue},
		"structured raw JSON":  {StructuredContent: json.RawMessage(`{"key":"` + redactValue + `"}`)},
		"meta":                 {Meta: meta()},
		"error of the tool":    {IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: v}}},
	} {
		before := asJSON(t, res)
		r := newRedactHub(t, e.sv, nil, fixed(res))
		out := r.call("alpha", "red", "get_config", false)
		got := asJSON(t, out)
		if strings.Contains(got, redactValue) || !strings.Contains(got, redact.Placeholder) || out.IsError != res.IsError || len(out.Content) != len(res.Content) {
			t.Errorf("%s: %s", name, got)
		}
		if strings.Contains(before, "12345678901234567890") != strings.Contains(got, "12345678901234567890") {
			t.Errorf("%s: a large number changed: %s", name, got)
		}
		if after := asJSON(t, res); after != before {
			t.Errorf("%s: the result of the server was changed: %s", name, after)
		}
		if l := r.logs.String(); !strings.Contains(l, `msg="fields redacted" bot=alpha server=red tool=get_config count=`) {
			t.Errorf("%s: log = %s", name, l)
		}
		// Another tool and another server are not redacted.
		for _, other := range [][2]string{{"red", "read_config"}, {"local", "get_config"}} {
			if out := r.call("alpha", other[0], other[1], false); out != res {
				t.Errorf("%s: the result of %v is not the one of the server", name, other)
			}
		}
	}
	plain := one(&mcp.TextContent{Text: "monkey: x"})
	if out := newRedactHub(t, e.sv, nil, fixed(plain)).call("alpha", "red", "get_config", false); out != plain {
		t.Error("a result without a listed field is not the one of the server")
	}
}

// A result that cannot be looked at is withheld as a whole.
func TestRedactWithholdsWhatItCannotRead(t *testing.T) {
	e := newFileEnv(t, map[string]any{"red": redactServer("*", "key")})
	large := redactLine + strings.Repeat("a", redact.MaxBytes)
	deep := strings.Repeat("[", 1001) + strings.Repeat("]", 1001)
	file := &mcp.ImageContent{Data: []byte(redactLine), MIMEType: "text/plain"}
	for name, res := range map[string]*mcp.CallToolResult{
		"large text":         {Content: []mcp.Content{file, &mcp.TextContent{Text: large}}},
		"large text file":    {Content: []mcp.Content{file, &mcp.ImageContent{Data: []byte(large)}}},
		"large structure":    {Content: []mcp.Content{file}, StructuredContent: map[string]any{"a": large}},
		"deep text":          {Content: []mcp.Content{file, &mcp.TextContent{Text: deep}}},
		"deep structure":     {Content: []mcp.Content{file}, StructuredContent: json.RawMessage(deep)},
		"no JSON":            {Content: []mcp.Content{file}, StructuredContent: func() {}},
		"unknown content":    {Content: []mcp.Content{file, struct{ mcp.Content }{&mcp.TextContent{Text: redactValue}}}},
		"missing content":    {Content: []mcp.Content{file, nil}},
		"state of a request": {Content: []mcp.Content{file}, RequestState: redactValue},
	} {
		r := newRedactHub(t, e.sv, e.files, fixed(res))
		var events []CallEvent
		r.hub.opts.OnCall = func(ev CallEvent) { events = append(events, ev) }
		for _, links := range []bool{false, true} {
			out := r.call("alpha", "red", "get_config", links)
			if p := payloadOf2(t, out); p.Code != CodeResultWithheld || !strings.Contains(p.Message, "the tool has already run") {
				t.Errorf("%s: payload = %+v", name, p)
			}
			if got := asJSON(t, out); strings.Contains(got, redactValue) || strings.Contains(got, "a: 1") || len(got) > 1500 {
				t.Errorf("%s: the answer has content: %.300s", name, got)
			}
		}
		if len(events) != 2 || events[0].Outcome != string(CodeResultWithheld) {
			t.Errorf("%s: call events = %+v", name, events)
		}
		if !strings.Contains(r.logs.String(), "result withheld") {
			t.Errorf("%s: nothing in the log", name)
		}
	}
	if n, ev := e.onDisk(), e.events(); n != 0 || len(ev) != 0 {
		t.Errorf("%d files and the events %v, want no link", n, ev)
	}
}

// A file of an answer that is text is redacted, with and without links, and the
// link is one to the redacted file. Other files stay as they are.
func TestRedactFilesOfAnAnswer(t *testing.T) {
	e := newFileEnv(t, map[string]any{"red": redactServer("*", "key")})
	image := noise(3000)
	res := &mcp.CallToolResult{Content: []mcp.Content{
		&mcp.EmbeddedResource{Resource: &mcp.ResourceContents{URI: "file:///x.yaml", MIMEType: "text/yaml", Blob: []byte(redactLine)}},
		&mcp.ImageContent{Data: []byte("<svg key=\"" + redactValue + "\"/>\n"), MIMEType: "image/svg+xml"},
		&mcp.AudioContent{Data: []byte(`{"key":"` + redactValue + `"}`)},
		&mcp.ImageContent{Data: image, MIMEType: "image/png"},
	}}
	want := []string{redactClean, "<svg key=[redacted]\n", `{"key":"[redacted]"}`, string(image)}
	before := asJSON(t, res)
	r := newRedactHub(t, e.sv, e.files, fixed(res))

	for i, item := range r.call("alpha", "red", "get_config", false).Content {
		if got := string(binaryData(item)); got != want[i] {
			t.Errorf("content[%d] without links = %q, want %q", i, got, want[i])
		}
	}
	out := r.call("alpha", "red", "get_config", true)
	if out.IsError || len(out.Content) != len(want) {
		t.Fatalf("result = %+v", out)
	}
	for i, item := range out.Content {
		var l gotLink
		if err := json.Unmarshal([]byte(item.(*mcp.TextContent).Text), &l); err != nil {
			t.Fatal(err)
		}
		if sum := fmt.Sprintf("%x", sha256.Sum256([]byte(want[i]))); l.SHA256 != sum || l.Size != int64(len(want[i])) {
			t.Errorf("content[%d]: link with %s and %d bytes, want %s and %d", i, l.SHA256, l.Size, sum, len(want[i]))
		}
		if got := e.transfer(http.MethodGet, l.Authorization, nil).Body.String(); got != want[i] {
			t.Errorf("content[%d]: download = %q, want %q", i, got, want[i])
		}
	}
	if after := asJSON(t, res); after != before {
		t.Error("the result of the server was changed")
	}
}

// Data that is no text does not count against the limit for text.
func TestRedactLeavesALargeImage(t *testing.T) {
	e := newEnv(t, map[string]any{"red": redactServer("*", "key")})
	res := &mcp.CallToolResult{Content: []mcp.Content{&mcp.ImageContent{Data: noise(redact.MaxBytes + 1)}, &mcp.TextContent{Text: redactLine}}}
	out := newRedactHub(t, e.sv, nil, fixed(res)).call("alpha", "red", "get_config", false)
	if out.IsError || !bytes.Equal(binaryData(out.Content[0]), binaryData(res.Content[0])) || text(&mcp.CallToolResult{Content: out.Content[1:]}) != redactClean {
		t.Errorf("isError = %v: %.300s", out.IsError, text(out))
	}
}

// The message of a server that refuses a request is redacted before it is cut for
// the bot and for the log.
func TestRedactErrorsOfAServer(t *testing.T) {
	long := strings.Repeat(redactValue, 100)
	for name, tc := range map[string]struct{ message, want string }{
		"short":              {"bad key: " + redactValue, "bad key: [redacted]"},
		"over the cut":       {strings.Repeat("a", 170) + " key: " + long, "key: [redacted]"},
		"JSON, cut":          {`{"k\u0065y":"` + long + `"}`, `{"k\u0065y":"[redacted]"}`},
		"no way to read it":  {strings.Repeat("[", 1001) + redactValue, textWithheld},
		"without the field":  {"monkey: x", "monkey: x"},
		"only for the other": {"a=1", "a=1"},
	} {
		t.Run(name, func(t *testing.T) {
			red := map[string]any{"url": rejectingURL(t, "tools/call", tc.message), "redactResults": redactRules("raw*", "key")}
			e := newEnv(t, map[string]any{"red": red})
			r := newRedactHub(t, e.sv, nil, nil)
			res := r.call("alpha", "red", "raw_args", false)
			if p := payloadOf2(t, res); p.Code != CodeUpstreamError || !strings.Contains(p.Message, "code -32602: ") || !strings.Contains(p.Message, tc.want) {
				t.Errorf("payload = %+v, want %q", p, tc.want)
			}
			if got := asJSON(t, res); strings.Contains(got, redactValue) {
				t.Errorf("the answer has the value: %s", got)
			}
			if l := r.logs.String(); !strings.Contains(l, "meta-tool failed") || strings.Contains(tc.want, redact.Placeholder) != strings.Contains(l, `msg="fields redacted" bot=alpha server=red tool=raw_args count=1`) {
				t.Errorf("log = %s", l)
			}
		})
	}
}

// An error keeps its kind when its text is redacted.
func TestRedactErrorKeepsItsKind(t *testing.T) {
	r := newRedactHub(t, answerBackend{}, nil, nil)
	err := fmt.Errorf("%w: key: %s", supervisor.ErrCallInterrupted, redactValue)
	got := r.hub.redactError(t.Context(), "s", "t", redact.New([]string{"key"}), err)
	if !errors.Is(got, supervisor.ErrCallInterrupted) || got.Error() != supervisor.ErrCallInterrupted.Error()+": key: [redacted]" {
		t.Errorf("error = %v", got)
	}
	own := errorf(CodeLocked, "key: x")
	if got := r.hub.redactError(t.Context(), "s", "t", redact.New([]string{"key"}), own); !errors.Is(got, own) || got.Error() != own.Error() {
		t.Errorf("an error of MCPortal became %v", got)
	}
}

// What MCPortal says itself is not redacted, also when a field has the name of one
// of its own: the bot needs the link to the request.
func TestRedactLeavesTheUnlockLink(t *testing.T) {
	rules := map[string]any{"redactResults": redactRules("*", "url", "unlockUrl", "code", "unlock", "message", "requestId", "https")}
	w := newRecheckWorld(t, sendOpen)
	w.hook.onStart(func(context.Context) { w.reload(sendLocked, rules) })
	// Locked while the server starts, and then at the gate.
	for range 2 {
		res := w.e.call(ToolCallTool, mailCall)
		u := lockedDetail(t, res)
		if u.RequestID == "" || u.UnlockURL != "https://portal.example/unlock/r/"+u.RequestID || strings.Contains(asJSON(t, res), redact.Placeholder) {
			t.Errorf("answer = %s", asJSON(t, res))
		}
	}
}

// The rules at the start of a call and those after it count together. Without a
// usable server after the call it is those at the start.
func TestRedactWhenTheConfigChangesDuringACall(t *testing.T) {
	parse := func(servers map[string]any) *config.Config {
		cfg, err := config.Parse([]byte(asJSON(t, map[string]any{"mcpServers": servers})), os.LookupEnv)
		if err != nil {
			t.Fatal(err)
		}
		return cfg
	}
	broken := redactServer("*", "b")
	broken["unlock"] = map[string]any{"typo": true}
	perBot := func(field string) map[string]any {
		return map[string]any{"url": "http://127.0.0.1:1/${bot.name}", "redactResults": redactRules("*", field)}
	}
	without := redactServer("*", "a")
	delete(without, "redactResults")
	const answer = "a: 1\nb: 2\nc: 3"
	for name, tc := range map[string]struct {
		before map[string]any
		after  map[string]any // nil: the server is gone
		want   string
	}{
		"unchanged":        {redactServer("*", "a"), redactServer("*", "a"), "a: [redacted]\nb: 2\nc: 3"},
		"rules added":      {without, redactServer("*", "b"), "a: 1\nb: [redacted]\nc: 3"},
		"rules taken away": {redactServer("*", "a"), without, "a: [redacted]\nb: 2\nc: 3"},
		"other rules":      {redactServer("*", "a"), redactServer("*", "b"), "a: [redacted]\nb: [redacted]\nc: 3"},
		"server gone":      {redactServer("*", "a"), nil, "a: [redacted]\nb: 2\nc: 3"},
		"config error":     {redactServer("*", "a"), broken, "a: [redacted]\nb: 2\nc: 3"},
		"bot variables":    {perBot("a"), perBot("b"), "a: [redacted]\nb: [redacted]\nc: 3"},
	} {
		t.Run(name, func(t *testing.T) {
			for _, fails := range []bool{false, true} {
				e := newEnv(t, map[string]any{"red": tc.before})
				r := newRedactHub(t, e.sv, nil, func() (*mcp.CallToolResult, error) {
					servers := map[string]any{"other": without}
					if tc.after != nil {
						servers["red"] = tc.after
					}
					if _, err := e.sv.Reload(t.Context(), parse(servers)); err != nil {
						t.Error(err)
					}
					if fails {
						return nil, fmt.Errorf("%w: %s", supervisor.ErrCallInterrupted, answer)
					}
					return one(&mcp.TextContent{Text: answer}), nil
				})
				res := r.call("alpha", "red", "echo", false)
				if !fails && text(res) != tc.want {
					t.Errorf("answer = %q, want %q", text(res), tc.want)
				}
				if l := r.logs.String(); fails && !strings.Contains(l, strings.ReplaceAll(tc.want, "\n", `\n`)) {
					t.Errorf("log = %s, want %q in it", l, tc.want)
				}
			}
		})
	}
}

// The base64 of a file that structuredContent repeats has the file that is not
// redacted: the comparison comes before the redaction, or it would stay.
func TestRedactRepeatedFile(t *testing.T) {
	e := newEnv(t, map[string]any{"red": redactServer("*", "key")})
	data := []byte(redactLine + strings.Repeat("c: 3\n", 100))
	b64 := base64.StdEncoding.EncodeToString(data)
	res := &mcp.CallToolResult{Content: []mcp.Content{&mcp.ImageContent{Data: data}}, StructuredContent: map[string]any{"data": b64}}
	out := newRedactHub(t, e.sv, nil, fixed(res)).call("alpha", "red", "get_config", false)
	if got := asJSON(t, out.StructuredContent); got != `{"data":"[base64 data omitted: same as content[0]]"}` {
		t.Errorf("structuredContent = %.300s", got)
	}
}
