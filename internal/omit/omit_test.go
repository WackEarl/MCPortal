package omit

import (
	"bytes"
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestOmit(t *testing.T) {
	deep := func(n int) string {
		return strings.Repeat("[", n-1) + `{"x":1}` + strings.Repeat("]", n-1)
	}
	for _, tc := range []struct{ name, in, want string }{
		{"nested", `{"a":{"b":[{"x":1,"c":2}]},"d":3}`, `{"a":{"b":[{"c":2}]},"d":3}`},
		{"array on top", `[{"x":1,"a":2},{"a":3,"x":[{}]},4,"x"]`, `[{"a":2},{"a":3},4,"x"]`},
		{"first", `{"x":1,"a":2,"b":3}`, `{"a":2,"b":3}`},
		{"middle", `{"a":2,"x":1,"b":3}`, `{"a":2,"b":3}`},
		{"last", `{"a":2,"b":3,"x":1}`, `{"a":2,"b":3}`},
		{"only", `{"x":{"x":1}}`, `{}`},
		{"two in a row", `{"a":1,"x":1,"y":2,"b":3,"y":4,"x":5}`, `{"a":1,"b":3}`},
		{"duplicate key", `{"x":1,"a":2,"x":3}`, `{"a":2}`},
		{"upper case", `{"X":1,"a":2,"Y":3}`, `{"a":2}`},
		{"escaped key", `{"descr\u0069ption":"t","a":2}`, `{"a":2}`},
		{"large numbers and escapes stay", `{"z":9007199254740993,"x":1,"a":"\u003c<\/","n":1.50e+3}`, `{"z":9007199254740993,"a":"\u003c<\/","n":1.50e+3}`},
		{"indented", "\n{\n  \"a\": 1,\n  \"x\": 2\n}\n", "\n{\n  \"a\": 1\n}\n"},
		{"indented first", "{\n  \"x\": 2,\n  \"a\": 1\n}", "{\n  \"a\": 1\n}"},
		{"white space", `{ "x" : [ 1 , 2 ] }`, `{  }`},
		{"deepest", deep(1000), strings.Repeat("[", 999) + `{}` + strings.Repeat("]", 999)},
		{"too deep", deep(1001), ""},
		{"too large", `{"x":"` + strings.Repeat("a", MaxBytes) + `"}`, ""},
		{"no JSON", `{"x":1,}`, ""},
		{"text", `x: 1`, ""},
		{"two values", `{"x":1} {"x":2}`, ""},
		{"a string", `"{\"x\":1}"`, ""},
		{"JSON in a string", `{"a":"{\"x\":1}"}`, ""},
		{"a path is a name", `{"a":{"b":1}}`, ""},
		{"part of a name", `{"xx":1}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := New([]string{"x", "y", "description", "a.b"})
			want, changed := tc.want, tc.want != ""
			if !changed {
				want = tc.in
			}
			got, ok := o.Text(tc.in)
			if got != want || ok != changed {
				t.Errorf("Text(%.80s) = %.80q, %v, want %.80q", tc.in, got, ok, want)
			}
		})
	}
}

func TestOmitFound(t *testing.T) {
	if New(nil) != nil {
		t.Error("New(nil) is not nil")
	}
	o := New([]string{"Zeta", "alpha", "ALPHA", "unused", "inner"})
	o.Text(`{"zeta":{"inner":1},"Alpha":1}`)
	o.Text(`[{"ALPHA":2}]`)
	if got := o.Found(); !slices.Equal(got, []string{"Zeta", "alpha"}) {
		t.Errorf("Found() = %q", got)
	}
}

// decode reads a document with the numbers as they are written.
func decode(t *testing.T, doc []byte) any {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(doc))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		t.Fatalf("%q: %v", doc, err)
	}
	return v
}

func without(v any) any {
	switch v := v.(type) {
	case map[string]any:
		for k, e := range v {
			if f := strings.ToUpper(k); f == "X" || f == "Y" {
				delete(v, k)
			} else {
				v[k] = without(e)
			}
		}
	case []any:
		for i := range v {
			v[i] = without(v[i])
		}
	}
	return v
}

func FuzzOmit(f *testing.F) {
	for _, s := range []string{
		`{"x":1,"a":[{"y":2}],"X":3}`, `[ {"a":1 , "x" : {"y":1}} , 9007199254740993 ]`,
		"{\n \"a\": null,\n \"\\u0078\": \"}\",\n \"b\": true\n}", `{"x":{}}`, `[]`, `{}`, `nope`,
	} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, doc []byte) {
		out, changed := New([]string{"x", "y"}).JSON(doc)
		if !changed {
			if !bytes.Equal(out, doc) {
				t.Fatalf("changed without saying so: %q -> %q", doc, out)
			}
			if !json.Valid(doc) || len(doc) > MaxBytes {
				return
			}
		} else if !json.Valid(out) {
			t.Fatalf("%q -> invalid %q", doc, out)
		}
		if want, got := without(decode(t, doc)), decode(t, out); !reflect.DeepEqual(got, want) {
			t.Fatalf("%q -> %q", doc, out)
		}
	})
}
