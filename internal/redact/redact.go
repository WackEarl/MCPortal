// Package redact takes the values of named fields out of JSON and text, such as
// YAML, that a server answered.
//
// It has no parser for YAML: in text, everything after a name and its ":" or "="
// is taken out, together with the lines that can belong to the value. In doubt it
// takes out too much. What it cannot look at is an error, never "nothing found".
//
// The package only depends on the standard library.
package redact

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Placeholder stands in the place of a value.
const Placeholder = "[redacted]"

// Limits.
const (
	// MaxBytes is the largest text or JSON document that is looked at.
	MaxBytes = 8 << 20
	// maxNesting is how deep objects and arrays may be nested.
	maxNesting = 1000
	// maxEmbedded is how often JSON may hold JSON in a string.
	maxEmbedded = 4
)

// Errors: the input was not looked at (completely) and must not be passed on.
var (
	ErrTooLarge = errors.New("too large to be redacted")
	ErrTooDeep  = errors.New("nested too deeply to be redacted")
	ErrInvalid  = errors.New("not valid JSON")
)

// Redactor knows the names of the fields. It may be used concurrently.
type Redactor struct {
	names  map[string]bool   // folded
	byLast map[rune][][]rune // folded, by their last rune
}

// New returns a Redactor for the fields with these names, nil if there are none.
// Upper and lower case are the same.
func New(names []string) *Redactor {
	if len(names) == 0 {
		return nil
	}
	r := &Redactor{names: map[string]bool{}, byLast: map[rune][][]rune{}}
	for _, name := range names {
		f := strings.Map(fold, name)
		if f == "" || r.names[f] {
			continue
		}
		r.names[f] = true
		runes := []rune(f)
		last := runes[len(runes)-1]
		r.byLast[last] = append(r.byLast[last], runes)
	}
	return r
}

// Fold is the form in which the names of fields are compared: upper and lower
// case are the same.
func Fold(name string) string { return strings.Map(fold, name) }

// TooDeep reports whether the brackets of the JSON in s are nested deeper than
// what is looked at.
func TooDeep(s string) bool { return tooDeep(s) }

// StringEnd is the position after the JSON string that starts at i.
func StringEnd(s []byte, i int) int { return stringEnd(s, i) }

// fold maps the upper and lower case forms of a letter to one of them.
func fold(r rune) rune {
	if r < utf8.RuneSelf {
		if 'a' <= r && r <= 'z' {
			r -= 'a' - 'A'
		}
		return r
	}
	for {
		next := unicode.SimpleFold(r)
		if next <= r {
			return next
		}
		r = next
	}
}

// Text redacts s and says how many values it took out. A text that is a JSON
// object or array is handled as such. Without a match s is returned as it is.
func (r *Redactor) Text(s string) (out string, n int, err error) {
	if len(s) > MaxBytes {
		return "", 0, ErrTooLarge
	}
	return r.text(s, 0)
}

// JSON is Text for a JSON document of any type. All bytes that are not taken out
// stay as they are, numbers and the order of the fields too.
func (r *Redactor) JSON(doc []byte) (out []byte, n int, err error) {
	switch {
	case len(doc) > MaxBytes:
		return nil, 0, ErrTooLarge
	case tooDeep(string(doc)):
		return nil, 0, ErrTooDeep
	case !json.Valid(doc):
		return nil, 0, ErrInvalid
	}
	return r.document(doc, 0)
}

// text redacts a string that is embedded in level JSON documents.
func (r *Redactor) text(s string, level int) (string, int, error) {
	body := strings.TrimSpace(strings.TrimPrefix(s, "\ufeff"))
	if body != "" && (body[0] == '{' || body[0] == '[') {
		if tooDeep(body) {
			return "", 0, ErrTooDeep
		}
		if doc := []byte(body); json.Valid(doc) {
			if level > maxEmbedded {
				return "", 0, ErrTooDeep
			}
			out, n, err := r.document(doc, level)
			if err != nil {
				return "", 0, err
			}
			if n == 0 {
				return s, 0, nil
			}
			before, after, _ := strings.Cut(s, body)
			return before + string(out) + after, n, nil
		}
	}
	out, n := r.lines(s)
	return out, n, nil
}

// tooDeep reports whether the brackets of JSON are nested deeper than maxNesting.
func tooDeep(s string) bool {
	depth := 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '"':
			i = stringEnd(s, i) - 1
		case '{', '[':
			if depth++; depth > maxNesting {
				return true
			}
		case '}', ']':
			depth--
		}
	}
	return false
}

// stringEnd is the position after the JSON string that starts at i.
func stringEnd[T string | []byte](s T, i int) int {
	for i++; i < len(s); i++ {
		switch s[i] {
		case '\\':
			i++
		case '"':
			return i + 1
		}
	}
	return len(s)
}

// document redacts valid JSON.
func (r *Redactor) document(doc []byte, level int) ([]byte, int, error) {
	w := &walker{r: r, src: doc, level: level}
	if _, err := w.value(0); err != nil {
		return nil, 0, err
	}
	if w.n == 0 {
		return doc, 0, nil
	}
	return append(w.out, doc[w.copied:]...), w.n, nil
}

// walker goes through valid JSON and copies it to out with the values replaced.
type walker struct {
	r      *Redactor
	src    []byte
	out    []byte
	copied int // src is copied to out up to here
	level  int
	n      int
}

func (w *walker) replace(start, end int, by string) {
	w.out = append(append(w.out, w.src[w.copied:start]...), by...)
	w.copied = end
}

func (w *walker) skip(i int, chars string) int {
	for i < len(w.src) && strings.IndexByte(chars, w.src[i]) >= 0 {
		i++
	}
	return i
}

// value handles the value at i, which may have white space in front of it, and
// returns the position after it.
func (w *walker) value(i int) (int, error) {
	i = w.skip(i, " \t\r\n")
	switch w.src[i] {
	case '"':
		end := stringEnd(w.src, i)
		_, err := w.str(i, end)
		return end, err
	case '{', '[':
		return w.members(i)
	}
	return w.end(i), nil
}

// members handles the object or array at i.
func (w *walker) members(i int) (int, error) {
	object := w.src[i] == '{'
	for {
		// Behind the opening bracket or a comma, or at the closing bracket.
		i = w.skip(i+1, " \t\r\n")
		if w.src[i] == '}' || w.src[i] == ']' {
			return i + 1, nil
		}
		listed := false
		if object {
			end := stringEnd(w.src, i)
			key, err := w.str(i, end)
			if err != nil {
				return 0, err
			}
			listed = w.r.names[strings.Map(fold, key)]
			i = w.skip(w.skip(end, " \t\r\n")+1, " \t\r\n") // the colon
		}
		if listed {
			end := w.end(i)
			if v := string(w.src[i:end]); v != "null" && v != `"`+Placeholder+`"` {
				w.replace(i, end, `"`+Placeholder+`"`)
				w.n++
			}
			i = end
		} else {
			end, err := w.value(i)
			if err != nil {
				return 0, err
			}
			i = end
		}
		i = w.skip(i, " \t\r\n")
		if w.src[i] != ',' {
			return i + 1, nil
		}
	}
}

// str redacts the string from i to end like a text and returns what it was.
func (w *walker) str(i, end int) (string, error) {
	var s string
	if err := json.Unmarshal(w.src[i:end], &s); err != nil {
		return "", ErrInvalid
	}
	out, n, err := w.r.text(s, w.level+1)
	if err != nil || n == 0 {
		return s, err
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(out); err != nil {
		return "", ErrInvalid
	}
	w.replace(i, end, strings.TrimSuffix(buf.String(), "\n"))
	w.n += n
	return s, nil
}

// end is the position after the value at i.
func (w *walker) end(i int) int {
	depth := 0
	for i < len(w.src) {
		switch w.src[i] {
		case '"':
			i = stringEnd(w.src, i)
		case '{', '[':
			depth++
			i++
		case '}', ']':
			if depth == 0 {
				return i // behind a number, true, false or null
			}
			depth--
			i++
		case ',', ' ', '\t', '\r', '\n':
			if depth == 0 {
				return i
			}
			i++
			continue
		default:
			i++
			continue
		}
		if depth == 0 {
			return i
		}
	}
	return i
}
