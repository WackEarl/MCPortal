// Package omit takes named fields, with their values, out of JSON that a server
// answered. It saves tokens and protects nothing: what it cannot read stays as
// it is. Fields that hold secrets belong to package redact.
package omit

import (
	"bytes"
	"encoding/json"
	"maps"
	"slices"
	"strings"

	"github.com/WackEarl/mcportal/internal/redact"
)

// MaxBytes is the largest document that is looked at. The names are compared
// and the depth is limited (1000 levels) as for redaction.
const MaxBytes = redact.MaxBytes

// Omitter knows the names of the fields. It collects the ones it has taken out,
// so one Omitter is used for all parts of one result, not concurrently.
type Omitter struct {
	names map[string]string // folded name to the spelling of the config
	found map[string]bool   // spellings that were taken out
}

// New returns an Omitter for the fields with these names, nil if there are
// none. Upper and lower case are the same.
func New(names []string) *Omitter {
	if len(names) == 0 {
		return nil
	}
	o := &Omitter{names: map[string]string{}, found: map[string]bool{}}
	for _, name := range names {
		if f := redact.Fold(name); o.names[f] == "" {
			o.names[f] = name
		}
	}
	return o
}

// Found returns the names of the fields that were taken out, sorted.
func (o *Omitter) Found() []string { return slices.Sorted(maps.Keys(o.found)) }

// Text takes the fields out of s if s as a whole is one JSON object or array,
// and reports whether it took one out. Every byte that does not belong to such
// a field stays as it is. Anything else is returned unchanged.
func (o *Omitter) Text(s string) (string, bool) {
	if body := strings.TrimLeft(s, " \t\r\n"); len(s) > MaxBytes || body == "" || (body[0] != '{' && body[0] != '[') {
		return s, false
	}
	out, ok := o.JSON([]byte(s))
	if !ok {
		return s, false
	}
	return string(out), true
}

// JSON is Text for a document. Without a change doc itself is returned.
func (o *Omitter) JSON(doc []byte) ([]byte, bool) {
	if len(doc) > MaxBytes || redact.TooDeep(string(doc)) || !json.Valid(doc) {
		return doc, false
	}
	w := &walker{o: o, src: doc}
	w.value(0, true)
	if len(w.cuts) == 0 {
		return doc, false
	}
	out := make([]byte, 0, len(doc))
	copied := 0
	for _, c := range w.cuts {
		out = append(out, doc[copied:c.start]...)
		copied = c.end
	}
	return append(out, doc[copied:]...), true
}

type span struct{ start, end int }

// walker goes through valid JSON and notes the parts to cut out, in order.
type walker struct {
	o    *Omitter
	src  []byte
	cuts []span
}

func (w *walker) space(i int) int {
	for i < len(w.src) && strings.IndexByte(" \t\r\n", w.src[i]) >= 0 {
		i++
	}
	return i
}

// value returns the position after the value at i, which may have white space in
// front of it. keep is false for a value that is cut out as a whole: nothing in
// it is looked at.
func (w *walker) value(i int, keep bool) int {
	i = w.space(i)
	switch w.src[i] {
	case '"':
		return redact.StringEnd(w.src, i)
	case '{':
		return w.object(i, keep)
	case '[':
		for {
			if i = w.space(i + 1); w.src[i] == ']' {
				return i + 1
			}
			if i = w.space(w.value(i, keep)); w.src[i] != ',' {
				return i + 1
			}
		}
	}
	for i < len(w.src) && strings.IndexByte(",]} \t\r\n", w.src[i]) < 0 {
		i++
	}
	return i
}

// object handles the object at i. A run of members that are left out is cut up
// to the next member that stays; at the end of the object it is cut from the
// end of the last member that stays, so that no comma is left over.
func (w *walker) object(i int, keep bool) int {
	run := -1     // start of the current run of members to cut
	keptEnd := -1 // end of the last member that stays
	lastEnd := 0  // end of the last member
	done := func(end int) int {
		if run >= 0 {
			if keptEnd >= 0 {
				run = keptEnd
			}
			w.cuts = append(w.cuts, span{run, lastEnd})
		}
		return end
	}
	for {
		// Behind the opening bracket or a comma, or at the closing bracket.
		if i = w.space(i + 1); w.src[i] == '}' {
			return done(i + 1)
		}
		start := i
		keyEnd := redact.StringEnd(w.src, i)
		name, listed := "", false
		if keep {
			name, listed = w.o.names[redact.Fold(key(w.src[i:keyEnd]))]
		}
		switch {
		case listed:
			w.o.found[name] = true
			if run < 0 {
				run = start
			}
		case run >= 0:
			w.cuts = append(w.cuts, span{run, start})
			run = -1
		}
		colon := w.space(keyEnd)
		lastEnd = w.value(colon+1, keep && !listed)
		if !listed {
			keptEnd = lastEnd
		}
		if i = w.space(lastEnd); w.src[i] != ',' {
			return done(i + 1)
		}
	}
}

// key is the name that the JSON string raw stands for.
func key(raw []byte) string {
	if bytes.IndexByte(raw, '\\') < 0 {
		return string(raw[1 : len(raw)-1])
	}
	var s string
	_ = json.Unmarshal(raw, &s) // raw is a valid string
	return s
}
