// Package secretscan finds what looks like a secret (an access token, an API
// key, a private key, a password inside a URL) in JSON: the arguments of a
// call and the result of a tool.
//
// The rules:
//
//   - A finding names a kind (a fixed name from Kinds) and a position (a path
//     into the JSON and the byte offset in that string), never the value. The
//     path names a key of an object only if the key is a plain identifier and is
//     not a finding itself, so a secret that sits in a key does not reach the
//     answer either.
//   - Only strings of the JSON are scanned, decoded: a secret written with
//     \u escapes is found like any other. Keys are scanned too.
//   - Fail closed: JSON that cannot be read, and input beyond the scan limit,
//     is a finding of its own ("scan-error", "scan-limit"), never "clean".
//   - It finds what has a recognisable form. A secret that is encoded (base64,
//     hex), split over several fields or just a password without a form is not
//     found; so this is a safety net, not a guarantee.
//
// The package only depends on the standard library.
package secretscan

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// Limits.
const (
	// MaxScanBytes is how much text (decoded strings and keys together) one
	// scan reads. More is a finding of the kind KindLimit.
	MaxScanBytes = 8 << 20
	// MaxFindings is how many findings a Result lists; Count goes on counting
	// up to MaxCount, where the scan stops.
	MaxFindings = 50
	MaxCount    = 1000
	// maxMatchesPerRule bounds the matches one rule reports in one string.
	maxMatchesPerRule = 100
	// maxPathDepth is how many levels a path shows.
	maxPathDepth = 12
	// maxKeyLabel is the longest key a path names.
	maxKeyLabel = 32
)

// Kinds that are not a secret but a statement about the scan.
const (
	// KindLimit marks input beyond MaxScanBytes: the rest was not scanned.
	KindLimit = "scan-limit"
	// KindError marks input that is not valid JSON or could not be read.
	KindError = "scan-error"
)

// Finding is one place that looks like a secret.
type Finding struct {
	// Kind is a name from Kinds, KindLimit or KindError.
	Kind string `json:"kind"`
	// Path is where it is, for example "arguments.items[2].body".
	Path string `json:"path"`
	// Offset is the byte offset inside that string (of the decoded text).
	Offset int `json:"offset"`
}

// String is "kind@path:offset".
func (f Finding) String() string {
	return f.Kind + "@" + f.Path + ":" + strconv.Itoa(f.Offset)
}

// Result is what a scan found.
type Result struct {
	// Findings are the first MaxFindings findings in document order.
	Findings []Finding
	// Count is the number of findings, up to MaxCount.
	Count int
	// Scanned is how many bytes of text (decoded strings and keys) were read.
	Scanned int
}

// Add appends the findings of o (the listed ones up to MaxFindings, the count up
// to MaxCount) and its scanned bytes: the scan of one document in several parts.
func (r *Result) Add(o Result) {
	r.Findings = append(r.Findings, o.Findings[:min(len(o.Findings), MaxFindings-len(r.Findings))]...)
	r.Count = min(r.Count+o.Count, MaxCount)
	r.Scanned += o.Scanned
}

// Clean reports whether nothing was found and nothing was left unscanned.
func (r Result) Clean() bool { return r.Count == 0 }

// KindList returns the distinct kinds of the listed findings, sorted.
func (r Result) KindList() []string {
	var out []string
	for _, f := range r.Findings {
		if !slices.Contains(out, f.Kind) {
			out = append(out, f.Kind)
		}
	}
	slices.Sort(out)
	return out
}

// plainWord is a key that a path may name: letters and underscores, no digits,
// so the id of a record (a hex or base62 string used as a key) is not named.
var plainWord = regexp.MustCompile(`^[A-Za-z][A-Za-z_]*$`)

// maxHumps is how many changes from lower to upper case a named key has: camelCase
// has a few, a random string of letters has many.
const maxHumps = 4

func isPlainKey(key string) bool {
	if len(key) > maxKeyLabel || !plainWord.MatchString(key) {
		return false
	}
	humps := 0
	for i := 1; i < len(key); i++ {
		if key[i] >= 'A' && key[i] <= 'Z' && key[i-1] >= 'a' && key[i-1] <= 'z' {
			humps++
		}
	}
	return humps <= maxHumps
}

type frame struct {
	object    bool
	expectKey bool   // object: the next string is a key
	label     string // object: the key of the value being read
	index     int    // array: index of the value being read
}

type scanner struct {
	root    string
	stack   []frame
	res     Result
	scanned int
	stopped bool
}

// ScanJSON scans the JSON document data. root is the first element of every
// path ("arguments", "result"). A nil or empty document has nothing in it.
func ScanJSON(root string, data []byte) Result {
	s := &scanner{root: root}
	if len(bytes.TrimSpace(data)) == 0 {
		return Result{}
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	for !s.stopped {
		tok, err := dec.Token()
		// A document that ends inside an object or array is cut off: that is
		// an error as well (the decoder reports a plain EOF for it).
		if errors.Is(err, io.EOF) && len(s.stack) == 0 {
			break
		}
		if err != nil {
			s.add(Finding{Kind: KindError, Path: s.path(""), Offset: 0})
			break
		}
		s.token(tok)
	}
	s.res.Scanned = s.scanned
	return s.res
}

// ScanText scans one string, as a value at path root.
func ScanText(root, text string) Result {
	s := &scanner{root: root}
	s.scanString(text, "")
	s.res.Scanned = s.scanned
	return s.res
}

func (s *scanner) token(tok json.Token) {
	switch v := tok.(type) {
	case json.Delim:
		switch v {
		case '{':
			s.stack = append(s.stack, frame{object: true, expectKey: true})
		case '[':
			s.stack = append(s.stack, frame{})
		default: // '}' or ']'
			if len(s.stack) > 0 {
				s.stack = s.stack[:len(s.stack)-1]
			}
			s.advance()
		}
	case string:
		if n := len(s.stack); n > 0 && s.stack[n-1].object && s.stack[n-1].expectKey {
			label := s.keyLabel(v)
			f := &s.stack[n-1]
			f.expectKey = false
			f.label = label
			return
		}
		s.scanString(v, "")
		s.advance()
	default: // number, true, false, null
		s.advance()
	}
}

// advance ends a value of the innermost container.
func (s *scanner) advance() {
	n := len(s.stack)
	if n == 0 {
		return
	}
	if f := &s.stack[n-1]; f.object {
		f.expectKey = true
	} else {
		f.index++
	}
}

// keyLabel scans a key and returns how a path names it: the key if it is a
// short plain identifier without a finding, otherwise "?".
func (s *scanner) keyLabel(key string) string {
	// The key is scanned as a value at the path of the object, under "?".
	before := s.res.Count
	s.scanString(key, "?")
	if s.res.Count != before || !isPlainKey(key) {
		return "?"
	}
	return key
}

// path renders the position of the value being read. last, if not empty, is
// the label of a key that is being scanned and has not been pushed yet.
func (s *scanner) path(last string) string {
	var b strings.Builder
	b.WriteString(s.root)
	depth := 0
	for _, f := range s.stack {
		if depth == maxPathDepth {
			b.WriteString(".~")
			break
		}
		depth++
		if f.object {
			if f.expectKey {
				continue // the key of this level is not known yet
			}
			b.WriteByte('.')
			b.WriteString(f.label)
		} else {
			b.WriteByte('[')
			b.WriteString(strconv.Itoa(f.index))
			b.WriteByte(']')
		}
	}
	if last != "" {
		b.WriteByte('.')
		b.WriteString(last)
	}
	return b.String()
}

func (s *scanner) add(f Finding) {
	s.res.Count++
	if len(s.res.Findings) < MaxFindings {
		s.res.Findings = append(s.res.Findings, f)
	}
	if s.res.Count >= MaxCount {
		s.stopped = true
	}
}

type match struct {
	kind       string
	start, end int
}

// scanString applies the rules to one decoded string. key, if not empty, is
// the label of the key that str is (see keyLabel).
func (s *scanner) scanString(str, key string) {
	s.scanned += len(str)
	if s.scanned > MaxScanBytes {
		s.add(Finding{Kind: KindLimit, Path: s.path(key), Offset: 0})
		s.stopped = true
		return
	}
	var found []match
	var lower string // str in lower case, made when a rule needs it
	for _, r := range rules {
		hay := str
		if r.fold {
			if lower == "" {
				lower = strings.ToLower(str)
			}
			hay = lower
		}
		if !hasLiteral(hay, r.lits) {
			continue
		}
		for _, loc := range r.re.FindAllStringIndex(str, maxMatchesPerRule) {
			if r.accepts(str, loc[0], loc[1]) {
				found = append(found, match{r.kind, loc[0], loc[1]})
			}
		}
	}
	if len(found) == 0 {
		return
	}
	// In document order; of two matches that overlap (a "sk-" key that also
	// looks like a bearer token) the first one counts.
	slices.SortStableFunc(found, func(a, b match) int { return a.start - b.start })
	end := -1
	for _, m := range found {
		if m.start < end {
			continue
		}
		end = m.end
		s.add(Finding{Kind: m.kind, Path: s.path(key), Offset: m.start})
		if s.stopped {
			return
		}
	}
}

// hasLiteral reports whether str contains one of lits; with no literals the
// rule always runs. (ToLower may change the length of the text, which does not
// matter here: only the answer is used, never a position.)
func hasLiteral(str string, lits []string) bool {
	if len(lits) == 0 {
		return true
	}
	for _, l := range lits {
		if strings.Contains(str, l) {
			return true
		}
	}
	return false
}
