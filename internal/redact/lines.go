package redact

import (
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// lines redacts a text that is not JSON: the rest of the line after a name and
// its separator, and the lines that go on with the value.
func (r *Redactor) lines(s string) (string, int) {
	var b strings.Builder
	n := 0
	copied := 0 // s is copied to b up to here
	from := 0   // a name starts here or later: what is in front of it is dealt with
	for i := 0; i < len(s); i++ {
		if s[i] != ':' && s[i] != '=' {
			continue
		}
		name, ok := r.nameBefore(s[from:i], s[i] == ':')
		if !ok {
			continue
		}
		name += from
		// ":=", "=>" and "==" are separators too.
		value := i + 1
		for value < len(s) && strings.IndexByte(":=>", s[value]) >= 0 {
			value++
		}
		lineStart := strings.LastIndexByte(s[:name], '\n') + 1
		end := valueEnd(s, value, indentOf(s[lineStart:name]))
		gap := " "
		if first, _, _ := strings.Cut(s[value:end], "\n"); strings.TrimSpace(first) != "" {
			gap = first[:len(first)-len(strings.TrimLeft(first, " \t"))]
		}
		if v := strings.TrimSpace(s[value:end]); v != "" && v != Placeholder {
			b.WriteString(s[copied:value])
			b.WriteString(gap)
			b.WriteString(Placeholder)
			copied = end
			n++
		}
		from = max(end, value)
		i = from - 1
	}
	if n == 0 {
		return s, 0
	}
	b.WriteString(s[copied:])
	return b.String(), n
}

// nameBefore looks for a name at the end of s, which ends at a separator, and
// returns where it starts. Between them may be quotes (also escaped ones), white
// space and colours of a terminal, line breaks only if the separator is a colon.
func (r *Redactor) nameBefore(s string, colon bool) (start int, ok bool) {
	for s != "" {
		last, size := utf8.DecodeLastRuneInString(s)
		start = len(s)
		for _, name := range r.byLast[fold(last)] {
			if at, found := suffix(s, name); found && at < start && wordStart(s, at) {
				start = at
			}
		}
		if start < len(s) {
			return start, true
		}
		switch {
		case last == '\n' && !colon:
			return 0, false
		case last == '"', last == '\'', last == '\\', last == '`', last == '*', unicode.IsSpace(last):
			s = s[:len(s)-size]
		default:
			cut := cutColour(s)
			if len(cut) == len(s) {
				return 0, false
			}
			s = cut
		}
	}
	return 0, false
}

// suffix reports whether s ends with name (folded) and where it starts.
func suffix(s string, name []rune) (at int, ok bool) {
	at = len(s)
	for _, want := range slices.Backward(name) {
		c, size := utf8.DecodeLastRuneInString(s[:at])
		if size == 0 || fold(c) != want {
			return 0, false
		}
		at -= size
	}
	return at, true
}

// wordStart reports whether the name at s[at:] is not the end of a longer word.
// An escape such as \n in front of it is not a part of the word.
func wordStart(s string, at int) bool {
	before := s[:at]
	first, _ := utf8.DecodeRuneInString(s[at:])
	last, _ := utf8.DecodeLastRuneInString(before)
	if !wordRune(first) || !wordRune(last) || len(cutColour(before)) < len(before) {
		return true
	}
	if n := len(before); n >= 2 && before[n-2] == '\\' && strings.IndexByte("nrtbfv0", before[n-1]) >= 0 {
		return true
	}
	n := len(before)
	return n >= 6 && before[n-6:n-4] == `\u`
}

func wordRune(r rune) bool {
	return r != utf8.RuneError && (r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r))
}

// cutColour returns s without a terminal colour (ESC [ 0 ; 3 2 m) at its end.
func cutColour(s string) string {
	body, ok := strings.CutSuffix(s, "m")
	if !ok {
		return s
	}
	if body, ok = strings.CutSuffix(strings.TrimRight(body, "0123456789;"), "\x1b["); ok {
		return body
	}
	return s
}

// indent is how far a line is indented: with a tab as one column and as a stop at
// every eighth. Two lines can be compared either way, and either may be meant.
type indent struct {
	narrow, wide int
	comment      bool // the line is a comment
}

func (a indent) deeper(b indent) bool { return a.narrow > b.narrow || a.wide > b.wide }
func (a indent) same(b indent) bool   { return a.narrow == b.narrow || a.wide == b.wide }

func (a *indent) add(c byte) {
	a.narrow++
	if a.wide++; c == '\t' {
		a.wide = (a.wide + 7) / 8 * 8
	}
}

// indentOf is the column where the content of a line starts, of which prefix is
// what stands in front of a name. The markers of a list, a comment and an opening
// bracket belong to the indentation, a quote does not. A name in the middle of a
// line has the column of the content, which is the smaller one.
func indentOf(prefix string) (a indent) {
	for i := range len(prefix) {
		c := prefix[i]
		switch {
		case c == ' ', c == '\t', c == '{', c == '[':
		case c == '#':
			a.comment = true
		case (c == '-' || c == '?') && i+1 < len(prefix) && (prefix[i+1] == ' ' || prefix[i+1] == '\t'):
		default:
			return a
		}
		a.add(c)
	}
	return a
}

// valueEnd is the end of the value that starts at s[start:] and belongs to a name
// whose line has the indentation base. It is the end of a line. These lines
// belong to the value:
//
//   - what goes on with an open quote or bracket, however it is indented;
//   - lines that are indented deeper than the name, and list items in the same
//     column;
//   - blank lines and comments in between;
//   - if nothing stands after the name, a quote or bracket in the next line.
func valueEnd(s string, start int, base indent) int {
	lx := lexer{fresh: true}
	line, next := cutLine(s, start)
	lx.line(strings.TrimLeft(line, " \t"), base)
	end := start + len(line)
	for next < len(s) {
		at := next
		line, next = cutLine(s, at)
		body := strings.TrimLeft(line, " \t")
		if base.comment {
			body = strings.TrimLeft(line, " \t#")
		}
		var ind indent
		for i := range len(line) - len(body) {
			ind.add(line[i])
		}
		switch {
		case lx.open():
		case strings.TrimSpace(body) == "":
			continue // it belongs to the value if a later line does
		case ind.deeper(base), ind.same(base) && listItem(body):
		case body[0] == '#':
			continue
		case !lx.seen && startsValue(body):
		default:
			return end
		}
		if !lx.open() {
			lx.fresh = true
		}
		lx.line(body, ind)
		end = at + len(line)
	}
	return end
}

// cutLine returns the line at s[at:] without its end, and where the next starts.
func cutLine(s string, at int) (line string, next int) {
	line, _, _ = strings.Cut(s[at:], "\n")
	return strings.TrimSuffix(line, "\r"), at + len(line) + 1
}

func listItem(body string) bool {
	return body[0] == '-' && (len(body) == 1 || body[1] == ' ' || body[1] == '\t')
}

// startsValue reports whether a line is a quoted or bracketed value and not the
// next field with its name in quotes.
func startsValue(body string) bool {
	switch q := body[0]; q {
	case '[', '{':
		return true
	case '"', '\'':
		_, rest, _ := strings.Cut(body[1:], string(q))
		return !strings.HasPrefix(strings.TrimLeft(rest, " \t"), ":")
	}
	return false
}

// lexer follows the quotes and brackets of a value from line to line, as YAML
// reads them: a quote or bracket opens something only at the start of a value, so
// an apostrophe in a word does not.
type lexer struct {
	quote string // the open quote
	depth int    // open brackets
	fresh bool   // at the start of a value
	seen  bool   // there was something other than comments and tags
	// block is set in a block of plain text (after "|" or ">"): lines deeper than
	// blockBase are not looked at.
	block     bool
	blockBase indent
}

func (lx *lexer) open() bool { return lx.quote != "" || lx.depth > 0 }

func (lx *lexer) line(t string, ind indent) {
	if lx.block && ind.deeper(lx.blockBase) {
		return
	}
	lx.block = false
	for i := 0; i < len(t); {
		if lx.quote != "" {
			i = lx.quoted(t, i)
			continue
		}
		space := i+1 == len(t) || t[i+1] == ' ' || t[i+1] == '\t'
		c := t[i]
		i++
		switch {
		case c == ' ', c == '\t':
		case c == '#' && (i == 1 || t[i-2] == ' ' || t[i-2] == '\t'):
			return
		case c == '=', c == ':' && (space || lx.depth > 0), c == ',' && lx.depth > 0:
			lx.fresh = true
		case (c == '[' || c == '{') && (lx.fresh || lx.depth > 0):
			lx.depth++
			lx.fresh, lx.seen = true, true
		case (c == ']' || c == '}') && lx.depth > 0:
			lx.depth--
			lx.fresh = false
		case !lx.fresh:
		case c == '-' && space:
		case c == '"', c == '\'':
			lx.quote = string(c)
			if long := strings.Repeat(lx.quote, 3); strings.HasPrefix(t[i-1:], long) {
				lx.quote = long
				i += 2
			}
			lx.fresh, lx.seen = false, true
		case c == '&', c == '!':
			for i < len(t) && strings.IndexByte(" \t,[]{}", t[i]) < 0 {
				i++
			}
		case (c == '|' || c == '>') && lx.depth == 0:
			lx.block, lx.seen = true, true
			lx.blockBase = ind
			// "- name: |": the text is deeper than the name, not than the dash.
			if field := strings.TrimLeft(t[:i-1], " \t-"); field != "" {
				for j := range i - 1 - len(field) {
					lx.blockBase.add(t[j])
				}
			}
			return
		default:
			lx.fresh, lx.seen = false, true
		}
	}
}

// quoted goes on in t at i, inside a quote.
func (lx *lexer) quoted(t string, i int) int {
	switch {
	case t[i] == '\\' && lx.quote[0] == '"':
		return i + 2
	case strings.HasPrefix(t[i:], "''") && lx.quote == "'":
		return i + 2
	case strings.HasPrefix(t[i:], lx.quote):
		i += len(lx.quote)
		lx.quote = ""
		return i
	}
	return i + 1
}
