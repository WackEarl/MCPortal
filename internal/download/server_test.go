package download

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type logBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

type served struct {
	cs       *mcp.ClientSession
	log      *logBuffer
	progress atomic.Int32
	ended    chan struct{} // closed when serve has returned
	hangUp   func()        // what the end of the parent process does
}

func (s *store) serve(ctx context.Context) *served {
	s.t.Helper()
	v := &served{log: &logBuffer{}, ended: make(chan struct{})}
	toServer, fromClient := io.Pipe()
	toClient, fromServer := io.Pipe()
	ct := &mcp.IOTransport{Reader: toClient, Writer: fromClient}
	st := &mcp.IOTransport{Reader: toServer, Writer: fromServer}
	v.hangUp = func() { fromClient.Close(); toClient.Close() }
	go func() {
		defer close(v.ended)
		_ = s.Downloader.serve(ctx, st, slog.New(slog.NewTextHandler(v.log, nil)), 50*time.Millisecond)
	}()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, &mcp.ClientOptions{
		ProgressNotificationHandler: func(context.Context, *mcp.ProgressNotificationClientRequest) { v.progress.Add(1) },
	}).Connect(s.t.Context(), ct, nil) //nolint:contextcheck // the client outlives the ctx of the server
	if err != nil {
		s.t.Fatal(err)
	}
	s.t.Cleanup(v.hangUp)
	v.cs = cs
	return v
}

func (v *served) call(ctx context.Context, args map[string]any) (*mcp.CallToolResult, error) {
	p := &mcp.CallToolParams{Name: ToolName, Arguments: args}
	p.SetProgressToken("token")
	return v.cs.CallTool(ctx, p)
}

func TestServeTool(t *testing.T) {
	s := newStore(t, startHosts(t, sayData, nil), nil)
	v := s.serve(t.Context())
	list, err := v.cs.ListTools(t.Context(), nil)
	if err != nil || len(list.Tools) != 1 {
		t.Fatalf("tools: %+v, %v", list, err)
	}
	tool := list.Tools[0]
	a := tool.Annotations
	if tool.Name != "download_file" || a == nil || a.ReadOnlyHint || !*a.DestructiveHint || !*a.OpenWorldHint {
		t.Errorf("tool %s, annotations %+v", tool.Name, a)
	}
	for _, want := range []string{hostA, "cdn*.example.net", s.dir, "1 MiB"} {
		if !strings.Contains(tool.Description, want) {
			t.Errorf("the description does not name %s: %s", want, tool.Description)
		}
	}
	schema, _ := json.Marshal(tool.InputSchema)
	var in struct {
		Properties map[string]any
		Required   []string
	}
	if err := json.Unmarshal(schema, &in); err != nil || len(in.Properties) != 5 || strings.Join(in.Required, " ") != "url dest_path" {
		t.Errorf("schema %s", schema)
	}

	res, err := v.call(t.Context(), map[string]any{"url": dataURL, "dest_path": s.path("a"), "sha256": shaOf([]byte("data")), "max_bytes": 4})
	if err != nil || res.IsError {
		t.Fatalf("%+v, %v", res, err)
	}
	want := Result{s.path("a"), 4, shaOf([]byte("data"))}
	var text, structured Result
	raw, _ := json.Marshal(res.StructuredContent)
	_ = json.Unmarshal(raw, &structured)
	_ = json.Unmarshal([]byte(res.Content[0].(*mcp.TextContent).Text), &text)
	if text != want || structured != want {
		t.Errorf("text %+v, structured %+v, want %+v", text, structured, want)
	}
	for _, c := range []struct {
		args map[string]any
		want string
	}{
		{map[string]any{"url": dataURL, "dest_path": s.path("a")}, "set overwrite to true"},
		{map[string]any{"url": dataURL, "dest_path": s.path("b"), "max_bytes": 0}, "max_bytes must be"},
		{map[string]any{"url": "https://evil-" + password + ".example/private/", "dest_path": s.path("b")}, "not on the list"},
	} {
		res, err := v.call(t.Context(), c.args)
		if err != nil || !res.IsError || res.StructuredContent != nil || !strings.Contains(res.Content[0].(*mcp.TextContent).Text, c.want) {
			t.Errorf("%v: %+v, %v", c.args, res, err)
		}
	}
	if res, err := v.call(t.Context(), map[string]any{"url": dataURL, "dest_path": s.path("a"), "overwrite": true}); err != nil || res.IsError {
		t.Errorf("overwrite: %+v, %v", res, err)
	}
	if l := v.log.String(); !strings.Contains(l, "host="+hostA) || strings.Contains(l, "p="+password) || strings.Contains(l, "/private/") {
		t.Errorf("log:\n%s", l)
	}
}

// The password in the query is in no answer and in no line of the log, whatever
// goes wrong.
func TestServeKeepsTheAddressSecret(t *testing.T) {
	s := newStore(t, startHosts(t, failing, nil), nil)
	s.stall = 300 * time.Millisecond
	v := s.serve(t.Context())
	for name := range failures {
		res, err := v.call(t.Context(), map[string]any{"url": "https://" + hostA + "/private/" + name + "?p=" + password, "dest_path": s.path("a")})
		if err != nil || !res.IsError {
			t.Fatalf("%s: %+v, %v", name, res, err)
		}
		if raw, _ := json.Marshal(res); strings.Contains(string(raw), password) || strings.Contains(string(raw), "/private/") {
			t.Errorf("%s: %s", name, raw)
		}
	}
	if l := v.log.String(); strings.Count(l, "download failed") != len(failures) || strings.Contains(l, password) || strings.Contains(l, "/private/") {
		t.Errorf("log:\n%s", l)
	}
}

func TestServeProgressAndEnd(t *testing.T) {
	for name, end := range map[string]func(v *served, cancelCall, cancelServer func()){
		"the bot gives up":      func(_ *served, cancelCall, _ func()) { cancelCall() },
		"the server is stopped": func(_ *served, _, cancelServer func()) { cancelServer() },
		"the connection closes": func(v *served, _, _ func()) { v.hangUp() },
	} {
		t.Run(name, func(t *testing.T) {
			web, started, _ := blocking(t)
			s := newStore(t, web, nil)
			server, cancelServer := context.WithCancel(t.Context())
			defer cancelServer()
			v := s.serve(server)
			ctx, cancelCall := context.WithCancel(t.Context())
			defer cancelCall()
			done := make(chan struct{})
			go func() {
				defer close(done)
				if res, err := v.call(ctx, map[string]any{"url": dataURL, "dest_path": s.path("a")}); err == nil && !res.IsError {
					t.Errorf("the call worked: %+v", res)
				}
			}()
			<-started
			s.waitPart()
			for deadline := time.Now().Add(5 * time.Second); v.progress.Load() < 2; time.Sleep(10 * time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatal("no progress")
				}
			}
			end(v, cancelCall, cancelServer)
			<-done
			if name != "the bot gives up" {
				select {
				case <-v.ended:
				case <-time.After(5 * time.Second):
					t.Fatal("the server still runs")
				}
				if tree := s.tree(); strings.Contains(tree, ".part") {
					t.Errorf("left behind when the server has ended:\n%s", tree)
				}
			}
			for i := 0; strings.Contains(s.tree(), ".part"); i++ {
				if i == 500 {
					t.Fatalf("left behind:\n%s", s.tree())
				}
				time.Sleep(10 * time.Millisecond)
			}
		})
	}
}

func TestParseOptions(t *testing.T) {
	for _, bad := range []string{"", "x", "[]"} {
		if _, err := ParseOptions(bad); err == nil {
			t.Errorf("%q is accepted", bad)
		}
	}
	want := Options{Hosts: []string{hostA}, Directories: []string{"/x"}, MaxBytes: 5, Timeout: time.Minute}
	raw, err := json.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := ParseOptions(string(raw)); err != nil || got.Hosts[0] != hostA || got.Directories[0] != "/x" || got.MaxBytes != 5 || got.Timeout != time.Minute {
		t.Errorf("%+v, %v", got, err)
	}
}
