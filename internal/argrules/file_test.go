package argrules

import (
	"strings"
	"testing"
)

// A reference to an uploaded file stands for content that no comparison has
// seen: none of them can be decided, so the rule locks.
func TestFileReferenceIsNotDecided(t *testing.T) {
	ref := "mcportal-file:sha256:" + strings.Repeat("0a", 32) + ":5"
	args := `{"p":"` + ref + `"}`
	for _, c := range []struct{ cond, plain string }{
		// plain is a value for which the condition does not hold.
		{`"in":["a"]`, "b"},
		{`"notIn":["a","` + ref + `"]`, "a"},
		{`"glob":"a*"`, "b"},
		{`"notGlob":"m*"`, "m"},
		{`"under":"/srv"`, "/home"},
		{`"notUnder":"/srv"`, "/srv/x"},
	} {
		for _, extra := range []string{"", `,"ifMissing":"pass"`} {
			rules := one(t, `{"arg":"/p",`+c.cond+extra+`}`)
			if !locked(rules, args) {
				t.Errorf("%s%s: a file reference passed", c.cond, extra)
			}
			if locked(rules, `{"p":"`+c.plain+`"}`) {
				t.Errorf("%s%s: %q locked", c.cond, extra, c.plain)
			}
		}
	}
	for cond, want := range map[string]bool{`"exists":true`: true, `"exists":false`: false} {
		if got := locked(one(t, `{"arg":"/p",`+cond+`}`), args); got != want {
			t.Errorf("%s: locked = %v, want %v", cond, got, want)
		}
	}
}
