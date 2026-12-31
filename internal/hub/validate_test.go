package hub

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// schemaTool is a tool with the given input schema (as the JSON text a server
// would send, decoded the way the client decodes it).
func schemaTool(t *testing.T, name, schema string) *mcp.Tool {
	t.Helper()
	var in any
	if err := json.Unmarshal([]byte(schema), &in); err != nil {
		t.Fatal(err)
	}
	return &mcp.Tool{Name: name, InputSchema: in}
}

func bareHub(log *bytes.Buffer) *Hub {
	return &Hub{log: slog.New(slog.NewTextHandler(log, nil))}
}

func TestCallToolChecksArgumentsAgainstInputSchema(t *testing.T) {
	e := newEnv(t, nil)
	ok := map[string]any{"server": "local", "tool": "echo", "arguments": map[string]any{"text": "hi"}}
	if res := e.call(ToolCallTool, ok); res.IsError || text(res) != "hi" {
		t.Fatalf("valid call = %q (error %v)", text(res), res.IsError)
	}
	for name, args := range map[string]any{
		"missing required": map[string]any{},
		"wrong type":       map[string]any{"text": 5},
		"extra property":   map[string]any{"text": "hi", "other": 1},
	} {
		msg := e.fails(ToolCallTool, map[string]any{"server": "local", "tool": "echo", "arguments": args}, CodeInvalidArguments)
		if !strings.Contains(msg, "input schema") || !strings.Contains(msg, "get_tool_schema") {
			t.Errorf("%s: message %q does not name the schema and the next step", name, msg)
		}
	}
	// No arguments at all is an empty object: a tool with required fields refuses it.
	e.fails(ToolCallTool, map[string]any{"server": "local", "tool": "echo"}, CodeInvalidArguments)
	// A tool without parameters accepts none and rejects stray ones.
	if res := e.call(ToolCallTool, map[string]any{"server": "local", "tool": "fail"}); !res.IsError || text(res) != "it failed" {
		t.Errorf("fail() = %q, want the upstream result", text(res))
	}
	e.fails(ToolCallTool, map[string]any{"server": "local", "tool": "fail", "arguments": map[string]any{"a": 1}}, CodeInvalidArguments)
}

// An input schema that cannot be used never blocks a call.
func TestCallToolPassesUnusableSchema(t *testing.T) {
	e := newEnv(t, nil)
	res := e.call(ToolCallTool, map[string]any{"server": "local", "tool": "odd_schema", "arguments": map[string]any{"z": 1}})
	if res.IsError || !strings.HasPrefix(text(res), "odd ") {
		t.Errorf("odd_schema call = %q (error %v), want it passed through", text(res), res.IsError)
	}
}

// The schema check comes after the filter: a filtered tool is unknown, whatever
// the arguments are, so the check never says anything about a tool the bot may
// not see.
func TestSchemaCheckComesAfterFilter(t *testing.T) {
	e := newEnv(t, nil)
	e.fails(ToolCallTool, map[string]any{"server": "local", "tool": "get_secret", "arguments": map[string]any{"junk": 1}}, CodeUnknownTool)
	e.fails(ToolCallTool, map[string]any{"server": "filtered", "tool": "env", "arguments": map[string]any{"junk": 1}}, CodeUnknownTool)
}

// The schema check comes before the unlock gate: a call to a locked tool that
// does not fit the schema is refused as invalid, and it neither asks for an
// approval nor uses one up.
func TestSchemaCheckComesBeforeGate(t *testing.T) {
	e := newEnv(t, nil)
	ctx := t.Context()
	// The schema is only known once the server has been up (a sleeping server
	// with unknown tools is not woken before the gate).
	var woke map[string]any
	e.ok(ToolWakeServer, map[string]any{"server": "mail"}, &woke)
	bad := map[string]any{"server": "mail", "tool": "send_mail", "arguments": map[string]any{"to": 5}}
	good := map[string]any{"server": "mail", "tool": "send_mail", "arguments": map[string]any{"to": "ops"}}

	// A locked tool with bad arguments: the schema answer, no request opened.
	msg := e.fails(ToolCallTool, bad, CodeInvalidArguments)
	if !strings.Contains(msg, "input schema") {
		t.Errorf("locked call with bad arguments = %q, want the schema answer", msg)
	}

	// The operator approves the single call that does fit.
	u := lockedDetail(t, e.call(ToolCallTool, good))
	if _, err := e.unlock.Decide(ctx, u.RequestID, true, nil, "cli", "operator"); err != nil {
		t.Fatal(err)
	}
	// A call that does not fit the schema does not use the approval up.
	e.fails(ToolCallTool, bad, CodeInvalidArguments)
	e.fails(ToolCallTool, map[string]any{"server": "mail", "tool": "send_mail", "arguments": map[string]any{"to": "ops", "extra": 1}}, CodeInvalidArguments)
	if res := e.call(ToolCallTool, good); res.IsError || text(res) != "sent to ops" {
		t.Fatalf("approved call after refused ones = %q (error %v), want it to go through", text(res), res.IsError)
	}
	e.fails(ToolCallTool, good, CodeLocked) // now used up
}

// A schema that names a JSON Schema version the validator cannot apply
// (draft-04, 2019-09, ...) would make every call to the tool fail: the call
// passes unchecked, and the log says why. The supported versions still check.
func TestUnsupportedSchemaVersionPassesThrough(t *testing.T) {
	const body = `"type":"object","properties":{"y":{"type":"string"}},"required":["y"]`
	for _, tc := range []struct {
		dialect   string
		supported bool
	}{
		{"", true},
		{"http://json-schema.org/draft-07/schema#", true},
		{"https://json-schema.org/draft-07/schema#", true},
		{"https://json-schema.org/draft/2020-12/schema", true},
		{"http://json-schema.org/draft-04/schema#", false},
		{"http://json-schema.org/draft-06/schema#", false},
		{"https://json-schema.org/draft/2019-09/schema", false},
		{"http://json-schema.org/draft-07/schema", false}, // without the "#" the validator refuses it
		{"https://example.com/my-dialect", false},
	} {
		var logs bytes.Buffer
		h := bareHub(&logs)
		schema := "{" + body + "}"
		if tc.dialect != "" {
			schema = fmt.Sprintf(`{"$schema":%q,%s}`, tc.dialect, body)
		}
		tool := schemaTool(t, "t", schema)
		te := h.validateArguments("s", tool, json.RawMessage(`{}`))
		if tc.supported && (te == nil || te.code != CodeInvalidArguments) {
			t.Errorf("$schema %q: arguments without the required property = %v, want invalid_arguments", tc.dialect, te)
		}
		if !tc.supported {
			if te != nil {
				t.Errorf("$schema %q: call refused (%s), want it passed through", tc.dialect, te.msg)
			}
			if !strings.Contains(logs.String(), "not supported") || !strings.Contains(logs.String(), "s/t") {
				t.Errorf("$schema %q: log %q does not say that the check is off for s/t", tc.dialect, logs.String())
			}
		} else if logs.Len() > 0 {
			t.Errorf("$schema %q: unexpected log %q", tc.dialect, logs.String())
		}
	}
}

// The message says which rule failed and where, never the offending value.
func TestValidationMessageNeverRepeatsValues(t *testing.T) {
	const secret = "s3cr3t-token-value"
	h := bareHub(&bytes.Buffer{})
	for name, tc := range map[string]struct{ schema, args, want string }{
		"type":       {`{"type":"object","properties":{"a":{"type":"integer"}}}`, `{"a":"` + secret + `"}`, `type: has type "string", want "integer"`},
		"pattern":    {`{"type":"object","properties":{"a":{"type":"string","pattern":"^x+$"}}}`, `{"a":"` + secret + `"}`, "pattern:"},
		"enum":       {`{"type":"object","properties":{"a":{"enum":["red","blue"]}}}`, `{"a":"` + secret + `"}`, "enum:"},
		"const":      {`{"type":"object","properties":{"a":{"const":"red"}}}`, `{"a":"` + secret + `"}`, "const:"},
		"minLength":  {`{"type":"object","properties":{"a":{"type":"string","minLength":99}}}`, `{"a":"` + secret + `"}`, "minLength:"},
		"nested":     {`{"type":"object","properties":{"a":{"type":"object","properties":{"b":{"type":"boolean"}}}}}`, `{"a":{"b":"` + secret + `"}}`, `type: has type "string", want "boolean"`},
		"newline":    {`{"type":"object","properties":{"a":{"type":"integer"}}}`, `{"a":"line1\nline2 ` + secret + `"}`, `has type "string", want "integer"`},
		"required":   {`{"type":"object","required":["a"]}`, `{"b":"` + secret + `"}`, `missing properties: ["a"]`},
		"additional": {`{"type":"object","additionalProperties":false}`, `{"extra":"` + secret + `"}`, `unexpected additional properties ["extra"]`},
	} {
		te := h.validateArguments("s", schemaTool(t, "t", tc.schema), json.RawMessage(tc.args))
		if te == nil {
			t.Errorf("%s: call passed, want invalid_arguments", name)
			continue
		}
		if strings.Contains(te.msg, secret) || strings.Contains(te.msg, "line1") {
			t.Errorf("%s: message repeats the value: %q", name, te.msg)
		}
		if strings.Contains(te.msg, "\n") {
			t.Errorf("%s: message has more than one line: %q", name, te.msg)
		}
		if !strings.Contains(te.msg, tc.want) {
			t.Errorf("%s: message %q lacks %q", name, te.msg, tc.want)
		}
	}
}

// A long message is cut at maxValidationMessage characters (not bytes, not at
// the 120 of list_tools), and the names that come first survive the prefixes
// the validator puts in front of them.
func TestValidationMessageIsCutAtLimit(t *testing.T) {
	h := bareHub(&bytes.Buffer{})
	var names []string
	for i := range 100 {
		names = append(names, fmt.Sprintf("größe_%03d", i))
	}
	list, _ := json.Marshal(names)
	schema := `{"type":"object","properties":{"outer":{"type":"object","required":` + string(list) + `}}}`
	te := h.validateArguments("s", schemaTool(t, "t", schema), json.RawMessage(`{"outer":{}}`))
	if te == nil {
		t.Fatal("call passed, want invalid_arguments")
	}
	if !utf8.ValidString(te.msg) {
		t.Fatalf("message is cut inside a character: %q", te.msg)
	}
	i := strings.Index(te.msg, "/properties/outer")
	if i < 0 {
		t.Fatalf("message does not say where the rule sits: %q", te.msg)
	}
	detail, _, _ := strings.Cut(te.msg[i:], "; call get_tool_schema")
	if n := utf8.RuneCountInString(detail); n != maxValidationMessage {
		t.Errorf("detail has %d characters, want exactly %d: %q", n, maxValidationMessage, detail)
	}
	if !strings.HasSuffix(detail, "…") {
		t.Errorf("a cut message must end with an ellipsis: %q", detail)
	}
	if !strings.Contains(detail, "größe_000") || !strings.Contains(detail, "größe_020") {
		t.Errorf("the first property names are missing (cut too early?): %q", detail)
	}
}

// Many calls meet the same tools at the same time: one cached result per tool,
// the same answer for everybody. (Run with -race in CI.)
func TestSchemaCacheParallel(t *testing.T) {
	h := bareHub(&bytes.Buffer{})
	var tools []*mcp.Tool
	for i := range 8 {
		tools = append(tools, schemaTool(t, fmt.Sprintf("tool%d", i), `{"type":"object","properties":{"n":{"type":"integer"}},"required":["n"],"additionalProperties":false}`))
	}
	var wg sync.WaitGroup
	for g := range 32 {
		wg.Go(func() {
			for i := range 200 {
				tool := tools[(g+i)%len(tools)]
				if te := h.validateArguments("s", tool, json.RawMessage(`{"n":1}`)); te != nil {
					t.Errorf("valid call refused: %s", te.msg)
					return
				}
				if te := h.validateArguments("s", tool, json.RawMessage(`{"n":"x"}`)); te == nil || te.code != CodeInvalidArguments {
					t.Errorf("invalid call = %v, want invalid_arguments", te)
					return
				}
			}
		})
	}
	wg.Wait()
	if n := len(h.schemas.m); n != len(tools) {
		t.Errorf("cache holds %d schemas, want %d", n, len(tools))
	}
	// The same tool is not translated again: the cached entry is the one used.
	first := h.schemas.m[tools[0]]
	if first == nil || h.schemas.resolve(tools[0], h.log, "s/tool0") != first {
		t.Error("a cached schema is translated again")
	}
}

func TestValidationMessageNamesArguments(t *testing.T) {
	h := bareHub(&bytes.Buffer{})
	object := func(required []string, names ...string) string {
		props := map[string]any{}
		for _, n := range names {
			props[n] = map[string]any{"type": "string", "description": "hidden-description", "default": "hidden-default"}
		}
		raw, err := json.Marshal(map[string]any{"type": "object", "properties": props, "required": required, "additionalProperties": false})
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	var many, wrong []string
	for i := range 25 {
		many = append(many, fmt.Sprintf("p%02d", i))
	}
	for i := range 100 {
		wrong = append(wrong, fmt.Sprintf(`"wrong_argument_%03d":1`, i))
	}
	var first20 []string
	for _, n := range many[:20] {
		first20 = append(first20, `"`+n+`"`)
	}
	long := strings.Repeat("x", 200)
	const end = "; call get_tool_schema for the schema"
	plain := object([]string{"task"}, "task", "format", "expand", "fields")
	for _, c := range []struct {
		name, schema, args, want string // want is what follows the violation, "" for no names
	}{
		{"wrong name", plain, `{"task":"a","id":"SECRET"}`, `["id"]; required: "task"; optional: "expand", "fields", "format"`},
		{"missing required", plain, `{}`, `["task"]; required: "task"; optional: "expand", "fields", "format"`},
		{"schema order", object([]string{"b", "a"}, "a", "b"), `{}`, `; required: "b", "a"`},
		{"only required", object([]string{"task"}, "task"), `{"task":"a","id":1}`, `["id"]; required: "task"`},
		{"only optional", object(nil, "b", "a"), `{"id":1}`, `["id"]; optional: "a", "b"`},
		{"no properties", `{"type":"object","additionalProperties":false}`, `{"id":1}`, ""},
		{"nested", `{"type":"object","properties":{"o":{"type":"object","properties":{"a":{}},"additionalProperties":false}}}`, `{"o":{"id":1}}`, ""},
		{"type at the top", plain, `{"task":5}`, ""},
		{"more than 20", object(nil, many...), `{"id":1}`, `["id"]; optional: ` + strings.Join(first20, ", ") + " and 5 more"},
		{"long name and newline", object(nil, long, "a\nb"), `{"id":1}`, `["id"]; optional: "a\nb", "` + long[:64] + `…"`},
		{"many wrong names", plain, `{` + strings.Join(wrong, ",") + `}`, `; required: "task"; optional: "expand", "fields", "format"`},
	} {
		te := h.validateArguments("s", schemaTool(t, "t", c.schema), json.RawMessage(c.args))
		if te == nil {
			t.Errorf("%s: the call passed", c.name)
			continue
		}
		if c.want == "" {
			if strings.Contains(te.msg, "; required:") || strings.Contains(te.msg, "; optional:") {
				t.Errorf("%s: message %q lists names", c.name, te.msg)
			}
		} else if !strings.HasSuffix(te.msg, c.want+end) {
			t.Errorf("%s: message %q, want it to end with %q", c.name, te.msg, c.want+end)
		}
		for _, never := range []string{"SECRET", "hidden-", "\n"} {
			if strings.Contains(te.msg, never) {
				t.Errorf("%s: message %q contains %q", c.name, te.msg, never)
			}
		}
	}
}
