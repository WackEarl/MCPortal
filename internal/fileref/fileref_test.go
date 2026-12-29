package fileref

import (
	"strings"
	"testing"
)

func TestParse(t *testing.T) {
	sum := strings.Repeat("0a", 32)
	for s, ok := range map[string]bool{
		"mcportal-file:sha256:" + sum + ":0":                     true,
		"mcportal-file:sha256:" + sum + ":50000000":              true,
		"mcportal-file:sha256:" + sum + ":9223372036854775807":   true,
		"mcportal-file:sha256:" + sum + ":9223372036854775808":   false,
		"mcportal-file:sha256:" + sum + ":-1":                    false,
		"mcportal-file:sha256:" + sum + ":+1":                    false,
		"mcportal-file:sha256:" + sum + ":01":                    false,
		"mcportal-file:sha256:" + sum + ":":                      false,
		"mcportal-file:sha256:" + sum:                            false,
		"mcportal-file:sha256:" + sum[1:] + ":1":                 false,
		"mcportal-file:sha256:" + strings.ToUpper(sum) + ":1":    false,
		"mcportal-file:sha256:" + strings.Repeat("x", 64) + ":1": false,
		"mcportal-file:sha256:" + sum + ":1 ":                    false,
		"mcportal-file:md5:" + sum + ":1":                        false,
		" mcportal-file:sha256:" + sum + ":1":                    false,
		"":                                                       false,
	} {
		ref, got := Parse(s)
		if got != ok {
			t.Errorf("Parse(%q) ok = %v, want %v", s, got, ok)
		}
		if ok && ref.String() != s {
			t.Errorf("Parse(%q).String() = %q", s, ref.String())
		}
	}
}
