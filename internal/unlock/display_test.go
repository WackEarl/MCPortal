package unlock

import "testing"

func TestEscapeInvisibleFillersSelectorsAndMarks(t *testing.T) {
	for _, tt := range []struct{ name, in, want string }{
		{"grapheme joiner", "a\u034fb", `a\u034fb`},
		{"hangul fillers", "a\u115f\u1160\u3164\uffa0b", `a\u115f\u1160\u3164\uffa0b`},
		{"khmer and mongolian", "a\u17b4\u180bb", `a\u17b4\u180bb`},
		{"blanks that print", "a\u2800\U00016fe4\U0001d159b", `a\u2800\U00016fe4\U0001d159b`},
		{"variation selectors", "a\ufe0fb\U000e0100", `a\ufe0fb\U000e0100`},
		{"emoji selector", "\u26a0\ufe0f", "\u26a0" + `\ufe0f`},
		{"mark at the start", "\u0301a", `\u0301a`},
		{"mark after a space", "a \u0301", `a \u0301`},
		{"mark after a quote", "\"\u0301\"", `"\u0301"`},
		{"mark after a symbol", "+\u20dd", `+\u20dd`},
		{"mark after a line break", "a\n\u0301", "a\n" + `\u0301`},
		{"mark after a written out character", "a\u200b\u0301", `a\u200b\u0301`},
		{"the same mark twice", "e\u0301\u0301", "e\u0301" + `\u0301`},
		{"the fifth mark in a row", "a\u0300\u0301\u0302\u0303\u0304\u0305", "a\u0300\u0301\u0302\u0303" + `\u0304\u0305`},

		{"NFC", "caf\u00e9", "caf\u00e9"},
		{"NFD", "cafe\u0301", "cafe\u0301"},
		{"Vietnamese NFD", "e\u0323\u0302", "e\u0323\u0302"},
		{"Devanagari", "\u0915\u093f", "\u0915\u093f"},
		{"Thai", "\u0e01\u0e49\u0e32", "\u0e01\u0e49\u0e32"},
		{"Burmese", "\u1019\u103c\u102d\u102f\u1037", "\u1019\u103c\u102d\u102f\u1037"},
		{"four different marks", "a\u0300\u0301\u0302\u0303", "a\u0300\u0301\u0302\u0303"},
		{"the same mark on two letters", "a\u0301e\u0301", "a\u0301e\u0301"},
		{"five accented letters", "a\u0301e\u0301i\u0301o\u0301u\u0301", "a\u0301e\u0301i\u0301o\u0301u\u0301"},
		{"a mark on a digit", "1\u0301", "1\u0301"},
		{"a mark after a spacing mark", "\u0915\u093e\u0902", "\u0915\u093e\u0902"},
	} {
		if got := EscapeInvisible(tt.in); got != tt.want {
			t.Errorf("%s: EscapeInvisible(%+q) = %+q, want %+q", tt.name, tt.in, got, tt.want)
		}
	}
}
