package hub

import (
	"fmt"
	"strings"
	"testing"

	"github.com/WackEarl/mcportal/internal/unlock"
)

// An object with more keys than unlock.MaxObjectKeys is refused as invalid
// arguments, like other ambiguous arguments, and the answer names the limit but
// no key.
func TestCallToolRefusesObjectWithTooManyKeys(t *testing.T) {
	object := func(n int) string {
		var b strings.Builder
		b.WriteByte('{')
		for i := range n {
			if i > 0 {
				b.WriteByte(',')
			}
			fmt.Fprintf(&b, `"secretkey%d":1`, i)
		}
		b.WriteByte('}')
		return b.String()
	}
	e := newEnv(t, nil)
	call := func(n int) map[string]any {
		return map[string]any{"server": "local", "tool": "raw_args", "arguments": rawJSON(`{"o":` + object(n) + `}`)}
	}
	if res := e.call(ToolCallTool, call(unlock.MaxObjectKeys)); res.IsError {
		t.Errorf("%d keys refused: %s", unlock.MaxObjectKeys, text(res))
	}
	msg := e.fails(ToolCallTool, call(unlock.MaxObjectKeys+1), CodeInvalidArguments)
	if want := fmt.Sprintf("an object has more than %d keys", unlock.MaxObjectKeys); !strings.Contains(msg, want) {
		t.Errorf("message %q does not contain %q", msg, want)
	}
	if strings.Contains(msg, "secretkey") {
		t.Errorf("the error repeats a key: %s", msg)
	}
}
