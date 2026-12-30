package hub

import (
	"bytes"
	"encoding/json"
	"testing"
)

// IDs from 2^53 on have no exact float64: the schema check compares integers
// exactly, and everything else as before.
func TestBigIntSchema(t *testing.T) {
	const unique = `{"type":"object","properties":{"ids":{"type":"array","uniqueItems":true,"items":{"type":"integer"}}}}`
	n := func(rule string) string { return `{"type":"object","properties":{"n":{` + rule + `}}}` }
	for _, tc := range []struct {
		name, schema, args string
		ok                 bool
	}{
		{"different big IDs", unique, `{"ids":[9007199254740992,9007199254740993]}`, true},
		{"equal big IDs", unique, `{"ids":[9007199254740993,9007199254740993]}`, false},
		{"different IDs beyond 64 bits", unique, `{"ids":[170141183460469231731687303715884105727,170141183460469231731687303715884105726]}`, true},
		{"equal IDs beyond 64 bits", unique, `{"ids":[170141183460469231731687303715884105727,170141183460469231731687303715884105727]}`, false},
		{"integer and equal float", unique, `{"ids":[1,1.0]}`, false},
		{"nested big IDs", `{"type":"object","properties":{"ids":{"type":"array","uniqueItems":true}}}`, `{"ids":[{"id":9007199254740992},{"id":9007199254740993}]}`, true},
		{"at the maximum", n(`"maximum":9007199254740992`), `{"n":9007199254740992}`, true},
		{"one over the maximum", n(`"maximum":9007199254740992`), `{"n":9007199254740993}`, false},
		{"one under the minimum", n(`"minimum":-9007199254740992`), `{"n":-9007199254740993}`, false},
		{"largest int64", n(`"type":"integer","maximum":9223372036854775807`), `{"n":9223372036854775807}`, true},

		// Fractions stay float64, like the numbers of the schema: 0.1 has to
		// equal 0.1.
		{"fraction at the minimum", n(`"minimum":0.1`), `{"n":0.1}`, true},
		{"fraction at the maximum", n(`"maximum":0.7`), `{"n":0.7}`, true},
		{"fraction in enum", n(`"enum":[0.1,0.7]`), `{"n":0.7}`, true},
		{"exponent is an integer", n(`"type":"integer"`), `{"n":1e3}`, true},
		{"multipleOf", n(`"multipleOf":0.01`), `{"n":4.02}`, false},
		{"integer in enum", n(`"enum":[1,2]`), `{"n":2}`, true},
		{"a number is no string", n(`"type":"string"`), `{"n":9007199254740993}`, false},

		// The schema itself has lost the last digits of these when it gets here,
		// so the argument is compared in the same precision.
		{"big ID in enum", n(`"enum":[9007199254740993,9007199254740995]`), `{"n":9007199254740993}`, true},
		{"big ID not in enum", n(`"enum":[9007199254740993]`), `{"n":9007199254741993}`, false},
		{"big ID as const", n(`"const":9007199254740993`), `{"n":9007199254740993}`, true},
		{"big ID in a nested enum", `{"type":"object","properties":{"n":{"anyOf":[{"type":"null"},{"enum":[{"id":9007199254740993}]}]}}}`, `{"n":{"id":9007199254740993}}`, true},

		// No float64 at all: not checked, as before.
		{"out of range", n(`"type":"string"`), `{"n":1e999}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			te := bareHub(&bytes.Buffer{}).validateArguments("s", schemaTool(t, "t", tc.schema), json.RawMessage(tc.args))
			if (te == nil) != tc.ok {
				t.Errorf("validateArguments(%s) = %v, want accepted = %v", tc.args, te, tc.ok)
			}
			if te != nil && te.code != CodeInvalidArguments {
				t.Errorf("code = %s, want %s", te.code, CodeInvalidArguments)
			}
		})
	}
}
