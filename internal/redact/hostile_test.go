package redact

import (
	"strings"
	"testing"
	"time"
)

// The text comes from a server that may be hostile: the time must grow with its
// size and not with the square of it. The limit is generous, for slow machines
// and the race detector; a square of these sizes takes minutes.
func TestHostileTextTakesTimeInProportion(t *testing.T) {
	const size = 1 << 18
	r := New([]string{"key", "a key", "k"})
	for name, part := range map[string]string{
		"separators": ":", "names": "key:", "names and lines": "key:\n", "values": "key: x\n", "deeper": "key:\n ", "comments": "#key: x\n#\n",
		"comment lines": "key: x\n# a\n", "blank lines": "\n", "lines and colon": "\n:", "quotes": "\"", "names in quotes": "\"key\" ",
		"open quotes": "key: \"\n", "open brackets": "key: [\n", "colours": "\x1b[1m", "digits": "1;", "backslashes": "\\", "spaces": " ", "dashes": "- ",
		"tags": "key: !", "blocks": "key: |\n", "list": "key:\n- x\n", "JSON names": "\"key\":", "words": "keykey", "equal signs": "key =", "carriage returns": "key:\r",
	} {
		in := strings.Repeat(part, size/len(part))
		for _, text := range []string{in, "key: x\n" + in + ":", "[" + in, "{\"a\":\"" + strings.NewReplacer("\\", "\\\\", "\"", "\\\"", "\n", "\\n", "\r", "\\r", "\x1b", "\\u001b").Replace(in) + "\"}"} {
			start := time.Now()
			_, _, _ = r.Text(text)
			if d := time.Since(start); d > 5*time.Second {
				t.Errorf("%s: %v for %d bytes", name, d, len(text))
			}
		}
	}
}
