package parity

import (
	"encoding/json"
	"testing"
)

func TestAnnotationsAreComparedByMeaning(t *testing.T) {
	for _, c := range []struct {
		a, b string
		same bool
	}{
		{`{"readOnlyHint":false,"destructiveHint":true,"idempotentHint":false,"openWorldHint":true}`, "", true},
		{`{"title":"One"}`, `{"title":"Two"}`, true},
		{`{"title":"One"}`, "", true},
		{`{"readOnlyHint":true}`, "", false},
		{`{"destructiveHint":false}`, "", false},
		{`{"idempotentHint":true}`, "", false},
		{`{"openWorldHint":false}`, "", false},
		{`{"readOnlyHint":"yes"}`, `{"readOnlyHint":"yes"}`, false},
	} {
		if got := sameAnnotations(json.RawMessage(c.a), json.RawMessage(c.b)); got != c.same {
			t.Errorf("sameAnnotations(%q, %q) = %v, want %v", c.a, c.b, got, c.same)
		}
	}
}
