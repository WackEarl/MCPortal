package argrules

import (
	"strings"
	"testing"
)

func TestStrictConfigRules(t *testing.T) {
	const when = `[{"arg": "/p", "exists": true}]`
	rule := func(tools, when string) string { return `[{"tools": ` + tools + `, "when": ` + when + `}]` }
	for name, in := range map[string]string{
		"slash":        rule(`["a/b"]`, when),
		"prefix":       rule(`["prefix*"]`, when),
		"every tool":   rule(`["*"]`, when),
		"exists false": rule(`["t"]`, `[{"arg": "/p", "exists": false}]`),
	} {
		if _, err := Parse([]byte(in)); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	for name, tc := range map[string]struct{ in, want string }{
		"star first":       {rule(`["*_delete"]`, when), `"tools" holds an invalid tool name`},
		"no-break space":   {rule(`["delete\u00a0file"]`, when), `"tools" holds an invalid tool name`},
		"zero-width space": {rule(`["delete\u200b"]`, when), `"tools" holds an invalid tool name`},
		"null in the list": {rule(`["t", null]`, when), `"tools" holds an invalid tool name`},
		"exists null":      {rule(`["t"]`, `[{"arg": "/p", "exists": null}]`), `"exists" must be true or false`},
	} {
		if _, err := Parse([]byte(tc.in)); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: error %v, want %q", name, err, tc.want)
		}
	}
}
