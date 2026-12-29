package toolfilter

import (
	"strings"
	"testing"
)

func TestStrictConfigValidPattern(t *testing.T) {
	for _, p := range []string{
		"read_file", "prefix*", "*", "a/b", "a.b-c:d", "名前", "${bot.name}",
		strings.Repeat("x", MaxPatternBytes), strings.Repeat("x", MaxPatternBytes-1) + "*",
	} {
		if !ValidPattern(p) {
			t.Errorf("ValidPattern(%q) = false, want true", p)
		}
	}
	for name, p := range map[string]string{
		"empty":                 "",
		"star first":            "*_delete",
		"star in the middle":    "delete_*_all",
		"two stars":             "delete**",
		"space inside":          "delete file",
		"space before":          " delete",
		"space after":           "delete ",
		"space before the star": "delete *",
		"tab":                   "delete\t",
		"line break":            "delete\n",
		"DEL":                   "delete\x7f",
		"no-break space":        "delete\u00a0file",
		"ideographic space":     "delete\u3000file",
		"zero-width space":      "delete\u200b",
		"zero-width joiner":     "delete\u200dfile",
		"byte order mark":       "\ufeffdelete",
		"soft hyphen":           "delete\u00adfile",
		"direction mark":        "\u202edelete",
		"variation selector":    "delete\ufe0f",
		"Hangul filler":         "delete\u3164",
		"braille blank":         "delete\u2800",
		"too long":              strings.Repeat("x", MaxPatternBytes+1),
		"too long with a star":  strings.Repeat("x", MaxPatternBytes) + "*",
	} {
		if ValidPattern(p) {
			t.Errorf("%s: ValidPattern(%q) = true, want false", name, p)
		}
	}
}
