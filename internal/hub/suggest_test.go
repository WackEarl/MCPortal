package hub

import (
	"reflect"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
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
