package redact

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

const secret = "S3CR3T"

func TestText(t *testing.T) {
	r := New([]string{"key", "Password", "api token"})
	for name, tc := range map[string]struct{ in, want string }{
		"double quotes":        {"a: 1\nkey: \"S3CR3T\"\nb: 2\n", "a: 1\nkey: [redacted]\nb: 2\n"},
		"plain":                {"key: S3CR3T\nb: 2", "key: [redacted]\nb: 2"},
		"quoted name":          {"'key': S3CR3T\n\"key\" : S3CR3T\nb: 2", "'key': [redacted]\n\"key\" : [redacted]\nb: 2"},
		"case":                 {"KEY: S3CR3T\npassword=S3CR3T\nb: 2", "KEY: [redacted]\npassword=[redacted]\nb: 2"},
		"name with space":      {"api token = S3CR3T\nb: 2", "api token = [redacted]\nb: 2"},
		"arrow":                {"key => S3CR3T\nkey := S3CR3T", "key => [redacted]\nkey := [redacted]"},
		"block":                {"  key: |\n    S3CR3T\n\n    S3CR3T \"it's\n  b: 2", "  key: [redacted]\n  b: 2"},
		"folded block":         {"key: >-\n S3CR3T\n S3CR3T\nb: 2", "key: [redacted]\nb: 2"},
		"plain on more lines":  {"key: S3CR3T\n  S3CR3T\nb: 2", "key: [redacted]\nb: 2"},
		"value below":          {"key:\n  S3CR3T\nb: 2", "key: [redacted]\nb: 2"},
		"object below":         {"key:\n  a: S3CR3T\n  c: \"S3\nS3CR3T\"\nb: 2", "key: [redacted]\nb: 2"},
		"list in same column":  {"key:\n- S3CR3T\n- a: S3CR3T\n  c: S3CR3T\nb: 2", "key: [redacted]\nb: 2"},
		"list, comment, list":  {"key:\n# note\n- S3CR3T\n\n# note\n- S3CR3T\n# end\nb: 2", "key: [redacted]\n# end\nb: 2"},
		"comment in a value":   {"  key:\n# note\n    S3CR3T\nb: 2", "  key: [redacted]\nb: 2"},
		"sibling in an item":   {"- key: S3CR3T\n  b: 2\n- key: |\n    S3CR3T\n  b: 2\n- c", "- key: [redacted]\n  b: 2\n- key: [redacted]\n  b: 2\n- c"},
		"list in an item":      {"- key:\n  - S3CR3T\n  b: 2", "- key: [redacted]\n  b: 2"},
		"block in a list":      {"key:\n- |\n  \"S3CR3T\n- x: |\n    'S3CR3T\nb: 2", "key: [redacted]\nb: 2"},
		"open bracket":         {"key: [a, # ]\nS3CR3T,\n{c: \"]\"}, it's\n]\nb: 2", "key: [redacted]\nb: 2"},
		"open brace":           {"key: {a: 1,\nc: S3CR3T}\nb: 2", "key: [redacted]\nb: 2"},
		"open double quote":    {"key: \"a \\\" b\nS3CR3T\"\nb: 2", "key: [redacted]\nb: 2"},
		"open single quote":    {"key: 'it''s\nS3CR3T'\nb: 2", "key: [redacted]\nb: 2"},
		"three quotes":         {"key = \"\"\"\nS3\"CR\nS3CR3T\"\"\"\nb = 2", "key = [redacted]\nb = 2"},
		"tag and anchor":       {"key: !!str &a \"x\nS3CR3T\"\nb: 2", "key: [redacted]\nb: 2"},
		"quote below":          {"key:\n  \"x\nS3CR3T\"\nb: 2", "key: [redacted]\nb: 2"},
		"bracket below":        {"\"key\":\n[\n\"S3CR3T\"\n]\nb: 2", "\"key\": [redacted]\nb: 2"},
		"quote never closed":   {"key: \"S3CR3T\nb: 2\nc: 3", "key: [redacted]"},
		"apostrophe":           {"key: don't S3CR3T\nb: 2", "key: [redacted]\nb: 2"},
		"comment":              {"# key: S3CR3T\nb: 2 # key: S3CR3T\nc: 3", "# key: [redacted]\nb: 2 # key: [redacted]\nc: 3"},
		"commented out block":  {"# key: |\n#   S3CR3T\n# b: 2\n#key: |\n#  S3CR3T\nc: 3", "# key: [redacted]\n# b: 2\n#key: [redacted]\nc: 3"},
		"comment as value":     {"key: # S3CR3T\nb: 2", "key: [redacted]\nb: 2"},
		"flow":                 {"{key: S3CR3T, a: 1}\n{b: 1, key: S3CR3T}", "{key: [redacted]\n{b: 1, key: [redacted]"},
		"flow in lines":        {"{b: 1, key:\n  S3CR3T}\nb: 2", "{b: 1, key: [redacted]\nb: 2"},
		"name in a sentence":   {"  the key: |\n    S3CR3T\n  b: 2", "  the key: [redacted]\n  b: 2"},
		"dashes":               {"run --key=S3CR3T\nb: 2", "run --key=[redacted]\nb: 2"},
		"CRLF":                 {"key: |\r\n  S3CR3T\r\n\r\n  S3CR3T\r\nb: 2\r\nkey: S3CR3T\r\nc: 3\r\n", "key: [redacted]\r\nb: 2\r\nkey: [redacted]\r\nc: 3\r\n"},
		"tabs":                 {"\tkey: |\n\t\tS3CR3T\n\tb: 2", "\tkey: [redacted]\n\tb: 2"},
		"tab and spaces":       {"  key: |\n\tS3CR3T\n  b: 2", "  key: [redacted]\n  b: 2"},
		"colour":               {"\x1b[32mkey\x1b[0m: S3CR3T\nb: 2", "\x1b[32mkey\x1b[0m: [redacted]\nb: 2"},
		"colon in next line":   {"? key\n: S3CR3T\nb: 2", "? key\n: [redacted]\nb: 2"},
		"JSON in a sentence":   {`error: {"a": "\nkey: S3CR3T", "key": "S3CR3T"} S3CR3T`, `error: {"a": "\nkey: [redacted]`},
		"escaped JSON":         {`error: {\"key\": \"S3CR3T\"}`, `error: {\"key\": [redacted]`},
		"byte order mark":      {"\ufeffkey: S3CR3T", "\ufeffkey: [redacted]"},
		"JSON":                 {" {\"b\": 1, \"Key\" : \"S3CR3T\", \"c\": [1]}\n", " {\"b\": 1, \"Key\" : \"[redacted]\", \"c\": [1]}\n"},
		"JSON, any type":       {`[{"key":{"a":["S3CR3T","}"]},"b":2},{"key":[1]},{"key":-1.5e3},{"key":true}]`, `[{"key":"[redacted]","b":2},{"key":"[redacted]"},{"key":"[redacted]"},{"key":"[redacted]"}]`},
		"JSON, escaped name":   {`{"k\u0065y":"S3CR3T"}`, `{"k\u0065y":"[redacted]"}`},
		"JSON, name twice":     {`{"key":"S3CR3T","key":"S3CR3T"}`, `{"key":"[redacted]","key":"[redacted]"}`},
		"JSON, large numbers":  {`{"n":12345678901234567890.10,"key":1,"e":1E400}`, `{"n":12345678901234567890.10,"key":"[redacted]","e":1E400}`},
		"JSON, text in it":     {`{"yaml":"a: <1>\nkey: S3CR3T\nb: 2"}`, `{"yaml":"a: <1>\nkey: [redacted]\nb: 2"}`},
		"JSON, text in a name": {`{"key: S3CR3T":1}`, `{"key: [redacted]":1}`},
		"JSON in a string":     {`{"a":"{\"key\":\"S3CR3T\",\"n\":1.0}"}`, `{"a":"{\"key\":\"[redacted]\",\"n\":1.0}"}`},
		"JSON with a mark":     {"\ufeff{\"k\\u0065y\":\"S3CR3T\"}", "\ufeff{\"k\\u0065y\":\"[redacted]\"}"},
	} {
		got, n, err := r.Text(tc.in)
		if err != nil || got != tc.want {
			t.Errorf("%s: %q, %v, want %q", name, got, err, tc.want)
		}
		if want := strings.Count(tc.want, Placeholder); n != want {
			t.Errorf("%s: %d values, want %d", name, n, want)
		}
		if again, n, err := r.Text(got); again != got || n != 0 || err != nil {
			t.Errorf("%s: a second time gives %q, %d, %v", name, again, n, err)
		}
	}
}

func TestTextWithoutAMatchStaysAsItIs(t *testing.T) {
	r := New([]string{"key", "ключ"})
	for _, in := range []string{
		"", "key", "key S3CR3T", "monkey: x", "key_id: x", "key2: x", "keys: x", "ключkey: x",
		"key:\nb: 2", "key:\n\"b\": 2", "key:", "key: \n\n", "key: null_"[:4],
		" {\"b\" : 1.0,\r\n\t\"monkey\": \"\\u0041\", \"key\": null, \"key \": 1, \"a\\/b\": 1E400 } ",
		"{not json", "[INFO] a = b", "\xff\xfe: x", ":::===", "\n\n:",
	} {
		if got, n, err := r.Text(in); got != in || n != 0 || err != nil {
			t.Errorf("%q: %q, %d, %v, want it unchanged", in, got, n, err)
		}
	}
	if got, n, _ := r.Text("КЛЮЧ: S3CR3T"); got != "КЛЮЧ: [redacted]" || n != 1 {
		t.Errorf("upper case of another script: %q, %d", got, n)
	}
}

func TestJSON(t *testing.T) {
	r := New([]string{"key"})
	for in, want := range map[string]string{
		`{"a":{"key":"S3CR3T"},"n":1.0}`: `{"a":{"key":"[redacted]"},"n":1.0}`,
		`"key: S3CR3T"`:                  `"key: [redacted]"`,
		`12`:                             `12`,
		` null `:                         ` null `,
		`{}`:                             `{}`,
		`[ ]`:                            `[ ]`,
	} {
		if got, _, err := r.JSON([]byte(in)); err != nil || string(got) != want {
			t.Errorf("%s: %s, %v, want %s", in, got, err, want)
		}
	}
	if _, _, err := r.JSON([]byte(`{"key":`)); !errors.Is(err, ErrInvalid) {
		t.Errorf("cut JSON: %v, want ErrInvalid", err)
	}
}

// What cannot be looked at is an error and gives no output.
func TestRedactLimits(t *testing.T) {
	r := New([]string{"key"})
	embed := func(times int) string {
		s := `{"key":"S3CR3T"}`
		for range times {
			data, _ := json.Marshal(map[string]string{"a": s})
			s = string(data)
		}
		return s
	}
	nest := func(depth int) string {
		return strings.Repeat("[", depth) + `{"key":"S3CR3T"}` + strings.Repeat("]", depth)
	}
	line := "key: S3CR3T\n"
	for name, tc := range map[string]struct {
		in   string
		want error
	}{
		"in 4 strings":        {embed(4), nil},
		"in 5 strings":        {embed(5), ErrTooDeep},
		"nested 1000 deep":    {nest(999), nil},
		"nested 1001 deep":    {nest(1000), ErrTooDeep},
		"nested 20000 deep":   {nest(20000), ErrTooDeep},
		"nested in a string":  {`{"a":"` + strings.Repeat("[", 1001) + `"}`, ErrTooDeep},
		"8 MiB":               {line + strings.Repeat("a", MaxBytes-len(line)), nil},
		"more than 8 MiB":     {line + strings.Repeat("a", MaxBytes-len(line)+1), ErrTooLarge},
		"JSON of 8 MiB and 1": {`"` + strings.Repeat("a", MaxBytes-1) + `"`, ErrTooLarge},
	} {
		out, n, err := r.Text(tc.in)
		if !errors.Is(err, tc.want) || strings.Contains(out, secret) || (err == nil) != (n == 1) || err != nil && out != "" && out != tc.in {
			t.Errorf("%s: %d values, %v, want %v", name, n, err, tc.want)
		}
		if err != nil && out != "" {
			t.Errorf("%s: output with an error", name)
		}
	}
	if _, _, err := r.JSON([]byte(nest(1000))); !errors.Is(err, ErrTooDeep) {
		t.Errorf("JSON nested 1001 deep: %v", err)
	}
	if _, _, err := r.JSON(make([]byte, MaxBytes+1)); !errors.Is(err, ErrTooLarge) {
		t.Errorf("large JSON: %v", err)
	}
}

func TestNewWithoutNames(t *testing.T) {
	if New(nil) != nil {
		t.Error("a Redactor without names")
	}
}

// FuzzText puts the secret behind the name in the forms that a value can have,
// between lines of any text, and into JSON with any other fields.
func FuzzText(f *testing.F) {
	forms := []string{
		"key: S3CR3T", "key=S3CR3T", "'key' : 'S3CR3T'", "\"key\":\"S3CR3T\"", "- key: S3CR3T", "# key: S3CR3T", "{key: S3CR3T, a: b}",
		"key: |\nI  S3CR3T\n\nI  S3CR3T", "- key: >-\nI     S3CR3T", "key:\nI- S3CR3T\nI- a: S3CR3T", "key:\nI  a:\nI    - S3CR3T",
		"key: \"a\nS3CR3T\n S3CR3T\"", "key = 'a\nS3CR3T'", "key: [a,\nS3CR3T,\n[S3CR3T]]", "key: {a: b,\nc: S3CR3T}", "- key:\nI    \"a\nS3CR3T\"",
		"# key: |\nI#   S3CR3T",
	}
	for i := range forms {
		f.Add(uint8(i), uint8(i%5), "a: 1", "b: 2")
	}
	f.Add(uint8(0), uint8(0), "key:", "- x")
	f.Add(uint8(3), uint8(1), "{\"a\": 1,", "}")
	r := New([]string{"key"})
	f.Fuzz(func(t *testing.T, form, indent uint8, before, after string) {
		if strings.Contains(before+after, secret) {
			t.Skip()
		}
		check := func(in string) {
			if out, _, err := r.Text(in); err == nil && strings.Contains(out, secret) {
				t.Errorf("%q gives %q", in, out)
			}
		}
		// A quote or block that is open before the form changes where its value ends.
		lines := strings.Map(func(c rune) rune {
			if strings.ContainsRune(`"'[]{}|>`, c) {
				return -1
			}
			return c
		}, before)
		pad := strings.Repeat(" ", int(indent%9))
		check(lines + "\n" + pad + strings.ReplaceAll(forms[int(form)%len(forms)], "\nI", "\n"+pad) + "\n" + after)

		inner, err := json.Marshal([]any{before, map[string]any{after: before, "KEY": []string{secret}}})
		if err != nil {
			t.Fatal(err)
		}
		check(string(inner))
		check(before + string(inner) + after)
		outer, err := json.Marshal(map[string]any{before: after, "in": string(inner), "text": "a\nkey: " + secret})
		if err != nil {
			t.Fatal(err)
		}
		check(string(outer))
		if out, _, err := r.JSON(outer); err == nil && (!json.Valid(out) || strings.Contains(string(out), secret)) {
			t.Errorf("JSON %s gives %s", outer, out)
		}
	})
}
