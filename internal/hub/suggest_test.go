package hub

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/WackEarl/mcportal/internal/config"
	"github.com/WackEarl/mcportal/internal/supervisor"
)

func toolsNamed(names ...string) []*mcp.Tool {
	out := make([]*mcp.Tool, len(names))
	for i, n := range names {
		out[i] = &mcp.Tool{Name: n}
	}
	return out
}

func TestSuggestTools(t *testing.T) {
	visible := toolsNamed("echo", "env", "read_status", "read_logs", "send_mail", "list_servers")
	tests := []struct {
		name  string
		typed string
		want  []string
	}{
		{"typo", "ecoh", []string{"echo"}},
		{"case and separators", "Read-Status", []string{"read_status"}},
		{"prefix", "read_", []string{"read_logs", "read_status"}},
		{"too far", "completely_different", nil},
		{"exact visible name", "echo", nil},
		{"case only", "Send_Mail", []string{"send_mail"}},
		{"mixed case", "SEND_mail", []string{"send_mail"}},
		{"upper case", "ECHO", []string{"echo"}},
		{"surrounding spaces", " echo ", []string{"echo"}},
		{"empty", "", nil},
		{"two letters never match by prefix", "se", nil},
		{"short tool inside a long input is no match", "get_environment", nil},
		{"short tool inside another word is no match", "venv_list", nil},
		{"tool is at least half of the input", "my_echo", []string{"echo"}},
		{"tool is less than half of the input", "echo_tool", nil},
		{"tool plus a short tail", "env_x", []string{"env"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := suggestTools(tc.typed, visible); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("suggestTools(%q) = %v, want %v", tc.typed, got, tc.want)
			}
		})
	}
	// A hit that differs only in case comes before every other hit.
	if got, want := suggestTools("Read_Logs", toolsNamed("read_log", "read-logs", "read_logs", "read_logs_all")), []string{"read_logs", "read-logs", "read_log"}; !reflect.DeepEqual(got, want) {
		t.Errorf("suggestTools(Read_Logs) = %v, want %v", got, want)
	}
	if got := suggestTools("read", toolsNamed("read_a", "read_b", "read_c", "read_d", "read_e")); len(got) != maxSuggestions {
		t.Errorf("got %d suggestions, want at most %d", len(got), maxSuggestions)
	}
}

// A tool that is filtered for the bot must never appear in an error.
func TestUnknownToolSuggestionsDoNotLeakFilteredTools(t *testing.T) {
	e := newEnv(t, nil)
	var out struct {
		Tools []toolEntry `json:"tools"`
	}
	e.ok(ToolListTools, map[string]any{"server": "local"}, &out)
	for _, tl := range out.Tools {
		if tl.Name == "get_secret" {
			t.Fatal("get_secret must be filtered on server local")
		}
	}
	// get_secret exists upstream but is denied: a close typo must not name it.
	for _, tool := range []string{"get_secret", "get_secrt", "get_secretz"} {
		for _, name := range []string{ToolCallTool, ToolGetToolSchema} {
			msg := e.fails(name, map[string]any{"server": "local", "tool": tool}, CodeUnknownTool)
			if strings.Contains(msg, "did you mean") && strings.Contains(msg, "get_secret\"") {
				t.Errorf("%s(%q) = %q, offers the filtered tool", name, tool, msg)
			}
		}
	}
	// Only allowTools: echo is visible on "filtered"; nothing else is offered.
	msg := e.fails(ToolCallTool, map[string]any{"server": "filtered", "tool": "env"}, CodeUnknownTool)
	for _, hidden := range []string{"slow", "crash", "ids", "send_mail", "get_secret", "read_status", "raw_args"} {
		if strings.Contains(msg, `"`+hidden+`"`+"?") || strings.Contains(msg, `"`+hidden+`",`) {
			t.Errorf("message %q offers the filtered tool %q", msg, hidden)
		}
	}
	// A typo of a visible tool is helped, through call_tool and get_tool_schema.
	for _, name := range []string{ToolCallTool, ToolGetToolSchema} {
		msg := e.fails(name, map[string]any{"server": "local", "tool": "ecoh"}, CodeUnknownTool)
		if !strings.Contains(msg, `did you mean "echo"`) {
			t.Errorf("%s(ecoh) = %q, want a suggestion for echo", name, msg)
		}
	}
}

// The typed name comes from the request body, which is not limited to the 128
// characters of a tool name. A huge one must neither allocate nor take long.
func TestSuggestToolsLongInput(t *testing.T) {
	visible := toolsNamed("echo", "read_status", "send_mail", strings.Repeat("a", 128))
	for _, typed := range []string{
		strings.Repeat("x", 1<<20),
		strings.Repeat("echo", 1<<18),
		strings.Repeat("a", 129),
	} {
		if got := suggestTools(typed, visible); got != nil {
			t.Errorf("suggestTools(%d bytes) = %v, want none", len(typed), got)
		}
		if n := testing.AllocsPerRun(3, func() { suggestTools(typed, visible) }); n > 2 {
			t.Errorf("suggestTools(%d bytes) allocates %v times, want none worth mentioning", len(typed), n)
		}
	}
	// The longest valid name still works: one letter off a 128-letter tool.
	long := strings.Repeat("a", 128)
	if got := suggestTools(long[:127]+"b", visible); !reflect.DeepEqual(got, []string{long}) {
		t.Errorf("suggestTools(128 chars) = %v, want %v", got, []string{long})
	}
}

func TestEditDistance(t *testing.T) {
	tests := []struct {
		a, b string
		want int
	}{
		{"", "", 0},
		{"abc", "", 3},
		{"", "abc", 3},
		{"echo", "echo", 0},
		{"echo", "ecoh", 1}, // swap
		{"echo", "ech", 1},
		{"echo", "echos", 1},
		{"echo", "exho", 1},
		{"kitten", "sitting", 3},
		{"ca", "abc", 3}, // optimal string alignment, not Damerau-Levenshtein
	}
	for _, tc := range tests {
		if got := editDistance(tc.a, tc.b); got != tc.want {
			t.Errorf("editDistance(%q, %q) = %d, want %d", tc.a, tc.b, got, tc.want)
		}
		if got := editDistance(tc.b, tc.a); got != tc.want {
			t.Errorf("editDistance(%q, %q) = %d, want %d", tc.b, tc.a, got, tc.want)
		}
	}
}

// refDistance is the plain full-matrix optimal-string-alignment distance that
// editDistance replaces with three rows.
func refDistance(a, b string) int {
	d := make([][]int, len(a)+1)
	for i := range d {
		d[i] = make([]int, len(b)+1)
		d[i][0] = i
	}
	for j := range d[0] {
		d[0][j] = j
	}
	for i := 1; i <= len(a); i++ {
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			d[i][j] = min(d[i-1][j]+1, d[i][j-1]+1, d[i-1][j-1]+cost)
			if i > 1 && j > 1 && a[i-1] == b[j-2] && a[i-2] == b[j-1] {
				d[i][j] = min(d[i][j], d[i-2][j-2]+1)
			}
		}
	}
	return d[len(a)][len(b)]
}

// words returns every string of up to n letters over a, b and c: a small
// alphabet, so that swaps and repeated letters are all covered.
func words(n int) []string {
	all := []string{""}
	level := []string{""}
	for range n {
		var next []string
		for _, w := range level {
			for _, c := range "abc" {
				next = append(next, w+string(c))
			}
		}
		all = append(all, next...)
		level = next
	}
	return all
}

func TestEditDistanceMatchesFullMatrix(t *testing.T) {
	all := words(5)
	if len(all) != 364 { // 1+3+9+27+81+243
		t.Fatalf("words(5) has %d entries, want 364", len(all))
	}
	for _, a := range all {
		for _, b := range all {
			if got, want := editDistance(a, b), refDistance(a, b); got != want {
				t.Fatalf("editDistance(%q, %q) = %d, want %d", a, b, got, want)
			}
		}
	}
}

// The typed name is not limited to the 128 characters of a tool name: the
// message and the log entry must stay short whatever the bot sends.
func TestUnknownToolShortensTheTypedName(t *testing.T) {
	e := newEnv(t, nil)
	// Until the tools of the server are known, call_tool forwards the name
	// and the answer comes from upstream: list them first.
	var listed struct {
		Tools []toolEntry `json:"tools"`
	}
	e.ok(ToolListTools, map[string]any{"server": "local"}, &listed)
	for name, typed := range map[string]string{
		// The test hub takes bodies up to 1 MB; the control bytes grow to six
		// bytes each in JSON.
		"900 KB of letters":       strings.Repeat("x", 900<<10),
		"150 KB of control bytes": strings.Repeat("\x00", 150<<10),
		"400 KB of multibyte":     strings.Repeat("ä", 200<<10),
		"just over the limit":     strings.Repeat("y", maxTypedLen+1),
	} {
		for _, tool := range []string{ToolCallTool, ToolGetToolSchema} {
			t.Run(name+"/"+tool, func(t *testing.T) {
				res := e.call(tool, map[string]any{"server": "local", "tool": typed})
				if !res.IsError {
					t.Fatalf("%s succeeded, want unknown_tool", tool)
				}
				body, _ := json.Marshal(res)
				if n := len(text(res)); n > 800 {
					t.Errorf("text content has %d bytes, want it short", n)
				}
				if n := len(body); n > 2000 {
					t.Errorf("result has %d bytes, want it short", n)
				}
				if !strings.Contains(text(res), "…") {
					t.Errorf("message %q does not show that the name was cut", text(res))
				}
			})
		}
	}
	// A name at the limit is shown whole.
	long := strings.Repeat("z", maxTypedLen)
	if msg := e.fails(ToolCallTool, map[string]any{"server": "local", "tool": long}, CodeUnknownTool); !strings.Contains(msg, long) || strings.Contains(msg, "…") {
		t.Errorf("message %q does not show the %d-character name whole", msg, maxTypedLen)
	}
}

func TestShorten(t *testing.T) {
	tests := []struct {
		name string
		in   string
		n    int
		want string
	}{
		{"short", "echo", 8, "echo"},
		{"at the limit", "echo", 4, "echo"},
		{"cut", "echo_tool", 4, "echo…"},
		{"not in the middle of a rune", "aä", 2, "a…"},
		{"after a whole rune", "aäb", 3, "aä…"},
		{"invalid bytes", "\xff\xff\xff", 2, "\xff\xff…"},
		{"empty", "", 4, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := shorten(tc.in, tc.n)
			if got != tc.want {
				t.Errorf("shorten(%q, %d) = %q, want %q", tc.in, tc.n, got, tc.want)
			}
			if !utf8.ValidString(got) && utf8.ValidString(tc.in) {
				t.Errorf("shorten(%q, %d) = %q is not valid UTF-8", tc.in, tc.n, got)
			}
		})
	}
}

// h.fail logs the error it was given: for an unknown tool that is the message,
// which must not carry the whole typed name into the log.
func TestUnknownToolLogEntryIsShort(t *testing.T) {
	var buf bytes.Buffer
	h := New(nil, Options{Logger: slog.New(slog.NewTextHandler(&buf, nil))})
	typed := strings.Repeat("\x00", 1<<20)
	te := unknownTool("local", typed, &config.Server{}, toolsNamed("echo"))
	if _, err := h.fail(t.Context(), ToolGetToolSchema, "local", te); err != nil {
		t.Fatal(err)
	}
	if n := buf.Len(); n == 0 || n > 1200 {
		t.Errorf("log entry has %d bytes, want it short but present: %q", n, buf.String())
	}
}

// An upstream error can carry a whole response body, and the server name of an
// unknown server is bot input: neither may fill the log or the message.
func TestFailCutsErrorTextAndServerName(t *testing.T) {
	var buf bytes.Buffer
	h := New(nil, Options{Logger: slog.New(slog.NewTextHandler(&buf, nil))})
	body := strings.Repeat("é", 100_000)
	if _, err := h.fail(t.Context(), ToolCallTool, "local", errors.New("upstream said: "+body)); err != nil {
		t.Fatal(err)
	}
	if n := buf.Len(); n == 0 || n > 1500 {
		t.Errorf("log entry has %d bytes, want it short but present", n)
	}
	if !utf8.ValidString(buf.String()) {
		t.Errorf("log entry is cut inside a character")
	}

	buf.Reset()
	typed := strings.Repeat("s", 1<<20)
	res, err := h.fail(t.Context(), ToolCallTool, typed, supervisor.ErrUnknownServer)
	if err != nil {
		t.Fatal(err)
	}
	if n := buf.Len(); n == 0 || n > 1000 {
		t.Errorf("log entry for a long server name has %d bytes, want it short but present", n)
	}
	text := res.Content[0].(*mcp.TextContent).Text
	if len(text) > 400 {
		t.Errorf("message for a long server name has %d bytes, want it cut: %.200q", len(text), text)
	}
	if !strings.HasPrefix(text, string(CodeUnknownServer)+": ") {
		t.Errorf("message = %.200q", text)
	}
	if !strings.Contains(buf.String(), "…") {
		t.Errorf("log entry for a long server name has no cut mark: %.300q", buf.String())
	}
	if !strings.Contains(text, "…") {
		t.Errorf("message for a long server name has no cut mark: %.200q", text)
	}
}

// A multi-byte server name must be cut between characters, in the message and
// in the log, whatever byte the limit falls on.
func TestFailCutsMultiByteServerNameBetweenCharacters(t *testing.T) {
	var buf bytes.Buffer
	h := New(nil, Options{Logger: slog.New(slog.NewTextHandler(&buf, nil))})
	for _, unit := range []string{"ö", "ß🙂", "🙂", "a🙂ö"} {
		name := strings.Repeat(unit, 400)
		buf.Reset()
		res, err := h.fail(t.Context(), ToolCallTool, name, supervisor.ErrUnknownServer)
		if err != nil {
			t.Fatal(err)
		}
		text := res.Content[0].(*mcp.TextContent).Text
		rest, ok := strings.CutPrefix(text, string(CodeUnknownServer)+": unknown server ")
		if !ok {
			t.Fatalf("%q: message = %.200q", unit, text)
		}
		quoted, err := strconv.QuotedPrefix(rest)
		if err != nil {
			t.Fatalf("%q: no quoted server name in %.200q", unit, text)
		}
		shown, err := strconv.Unquote(quoted)
		if err != nil {
			t.Fatal(err)
		}
		body, ok := strings.CutSuffix(shown, "…")
		if !ok {
			t.Errorf("%q: shown name %.200q does not end in the cut mark", unit, shown)
		}
		if !utf8.ValidString(body) || strings.ContainsRune(body, utf8.RuneError) {
			t.Errorf("%q: shown name is cut inside a character: %.200q", unit, shown)
		}
		if !strings.HasPrefix(name, body) || len(body) > maxTypedLen {
			t.Errorf("%q: shown name is no prefix of at most %d bytes: %d bytes", unit, maxTypedLen, len(body))
		}
		if !utf8.ValidString(buf.String()) || strings.ContainsRune(buf.String(), utf8.RuneError) || !strings.Contains(buf.String(), "…") {
			t.Errorf("%q: log entry is cut inside a character or has no cut mark: %.300q", unit, buf.String())
		}
	}
}

func TestTruncate(t *testing.T) {
	tests := []struct {
		name string
		in   string
		n    int
		want string
	}{
		{"empty", "", 5, ""},
		{"shorter", "abc", 5, "abc"},
		{"exactly n", "abcde", 5, "abcde"},
		{"one over", "abcdef", 5, "abcd…"},
		{"long", strings.Repeat("x", 1000), 5, "xxxx…"},
		{"multi-byte fits", "äöüßé", 5, "äöüßé"},
		{"multi-byte cut", "äöüßéà", 5, "äöüß…"},
		{"emoji cut", "🙂🙂🙂🙂🙂🙂", 3, "🙂🙂…"},
		{"mixed widths", "aä🙂b€c", 4, "aä🙂…"},
		{"n is 1", "abc", 1, "…"},
		{"n is 1, one rune", "a", 1, "a"},
		{"n is 0", "abc", 0, "…"},
		{"n is 0, empty", "", 0, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := truncate(tt.in, tt.n)
			if got != tt.want {
				t.Errorf("truncate(%q, %d) = %q, want %q", tt.in, tt.n, got, tt.want)
			}
			if !utf8.ValidString(got) {
				t.Errorf("truncate(%q, %d) = %q is not valid UTF-8", tt.in, tt.n, got)
			}
		})
	}
}

func TestTruncateDoesNotCopyTheInput(t *testing.T) {
	s := strings.Repeat("é", 1<<20)
	if n := testing.AllocsPerRun(10, func() { _ = truncate(s, 500) }); n > 1 {
		t.Errorf("truncate allocates %v times, want at most 1 (the result)", n)
	}
}
