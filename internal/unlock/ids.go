package unlock

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// codeAlphabet has no characters that are easy to confuse (no I, O, 0, 1).
// approk's unlock action checks codes with the pattern ^[A-HJ-NP-Z2-9]{6}$.
const codeAlphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"

// newCode returns a 6-character code from crypto/rand. The alphabet has 32
// characters, so b%32 is uniform.
func newCode() string {
	b := make([]byte, 6)
	_, _ = rand.Read(b) // never fails since Go 1.24
	for i := range b {
		b[i] = codeAlphabet[int(b[i])%len(codeAlphabet)]
	}
	return string(b)
}

// newID returns a 128-bit random ID in hex.
func newID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b) // never fails since Go 1.24
	return hex.EncodeToString(b)
}

// ArgHash returns the SHA-256 (hex) of the canonical JSON form of tool
// arguments: object keys sorted, no insignificant whitespace, numbers kept
// exactly as written (json.Number). Missing arguments and null hash like {}.
func ArgHash(args json.RawMessage) (string, error) {
	_, hash, err := canonicalArgs(args)
	return hash, err
}

// ErrAmbiguousArgs marks arguments that different JSON parsers read
// differently: a repeated object key, invalid UTF-8 or an unpaired
// surrogate escape. They are refused, so that what an operator approves is
// what the server receives.
var ErrAmbiguousArgs = errors.New("ambiguous arguments")

// Canonical returns the canonical JSON of tool arguments (see ArgHash). It
// is what MCPortal shows to the operator, hashes and forwards. Ambiguous
// arguments (ErrAmbiguousArgs) and invalid JSON are errors. Empty and null
// arguments give {}.
func Canonical(args json.RawMessage) (json.RawMessage, error) {
	canon, _, err := canonicalArgs(args)
	if err != nil {
		return nil, err
	}
	return json.RawMessage(canon), nil
}

// checkStrict rejects what json.Unmarshal would silently repair or resolve:
// invalid UTF-8, lone surrogate escapes and repeated object keys (at any
// depth). raw must already be known to be valid JSON.
func checkStrict(raw []byte) error {
	if !utf8.Valid(raw) {
		return fmt.Errorf("%w: invalid UTF-8", ErrAmbiguousArgs)
	}
	if err := checkSurrogates(raw); err != nil {
		return err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	return checkKeys(dec)
}

// checkSurrogates walks the strings of raw and checks that every \uD800-\uDBFF
// escape is followed by a \uDC00-\uDFFF escape and that no low one stands
// alone.
func checkSurrogates(raw []byte) error {
	hex4 := func(i int) (int, bool) {
		if i+6 > len(raw) || raw[i] != '\\' || raw[i+1] != 'u' {
			return 0, false
		}
		n, err := strconv.ParseUint(string(raw[i+2:i+6]), 16, 16)
		return int(n), err == nil
	}
	inString := false
	for i := 0; i < len(raw); i++ {
		switch c := raw[i]; {
		case !inString:
			inString = c == '"'
		case c == '"':
			inString = false
		case c == '\\':
			if i+1 < len(raw) && raw[i+1] == 'u' {
				r, ok := hex4(i)
				switch {
				case !ok:
					return fmt.Errorf("%w: bad \\u escape", ErrAmbiguousArgs)
				case r >= 0xD800 && r <= 0xDBFF:
					lo, ok := hex4(i + 6)
					if !ok || lo < 0xDC00 || lo > 0xDFFF {
						return fmt.Errorf("%w: unpaired surrogate escape", ErrAmbiguousArgs)
					}
					i += 6
				case r >= 0xDC00 && r <= 0xDFFF:
					return fmt.Errorf("%w: unpaired surrogate escape", ErrAmbiguousArgs)
				}
				i += 5
				continue
			}
			i++ // the escaped character
		}
	}
	return nil
}

// MaxObjectKeys is the most keys one object of the arguments may have (nested
// objects count on their own). The key check runs before the gate, the call
// limit and the context check, so its cost must stay bounded; real tool
// arguments have a handful of keys per object. The check is linear in the
// number of keys, and an object at the limit takes a few milliseconds.
const MaxObjectKeys = 10000

// foldKey maps s to a key that is equal for exactly the strings that
// strings.EqualFold treats as equal: each rune becomes the smallest rune of its
// unicode.SimpleFold orbit. strings.ToLower would not do: it keeps the final
// sigma apart from sigma and does not join the Kelvin sign with k or the long
// s with s.
func foldKey(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		m := r
		for r2 := unicode.SimpleFold(r); r2 != r; r2 = unicode.SimpleFold(r2) {
			if r2 < m {
				m = r2
			}
		}
		b.WriteRune(m)
	}
	return b.String()
}

// checkKeys consumes one JSON value from dec and fails on a repeated key, on
// keys that differ only in case and on an object with more than MaxObjectKeys
// keys.
func checkKeys(dec *json.Decoder) error {
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	d, ok := tok.(json.Delim)
	if !ok {
		return nil
	}
	switch d {
	case '{':
		seen := map[string]struct{}{}
		folded := map[string]struct{}{}
		for dec.More() {
			kt, err := dec.Token()
			if err != nil {
				return err
			}
			key, _ := kt.(string)
			if _, dup := seen[key]; dup {
				return fmt.Errorf("%w: repeated key", ErrAmbiguousArgs)
			}
			// Go's encoding/json matches object keys to struct fields without
			// regard to case, so keys that differ only in case are ambiguous
			// too: a Go server reads the last of them, others the exact one.
			fk := foldKey(key)
			if _, dup := folded[fk]; dup {
				return fmt.Errorf("%w: keys differ only in case", ErrAmbiguousArgs)
			}
			if len(seen) >= MaxObjectKeys {
				return fmt.Errorf("%w: an object has more than %d keys", ErrAmbiguousArgs, MaxObjectKeys)
			}
			seen[key] = struct{}{}
			folded[fk] = struct{}{}
			if err := checkKeys(dec); err != nil {
				return err
			}
		}
	case '[':
		for dec.More() {
			if err := checkKeys(dec); err != nil {
				return err
			}
		}
	}
	if _, err := dec.Token(); err != nil && !errors.Is(err, io.EOF) { // the closing delimiter
		return err
	}
	return nil
}

// canonicalArgs returns the canonical JSON of args (sorted keys, numbers
// unchanged, no HTML escaping; empty or null as {}) and its SHA-256.
func canonicalArgs(args json.RawMessage) (canon, hash string, _ error) {
	var v any = map[string]any{}
	if trimmed := bytes.TrimSpace(args); len(trimmed) > 0 && string(trimmed) != "null" {
		dec := json.NewDecoder(bytes.NewReader(trimmed))
		dec.UseNumber()
		if err := dec.Decode(&v); err != nil {
			return "", "", fmt.Errorf("arguments are not valid JSON: %w", err)
		}
		// More() is false before a stray closing bracket, so ask for the
		// next token: only the end of the input is acceptable.
		if _, err := dec.Token(); !errors.Is(err, io.EOF) {
			return "", "", errors.New("arguments are not a single JSON value")
		}
		if err := checkStrict(trimmed); err != nil {
			return "", "", err
		}
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil { // maps are encoded with sorted keys
		return "", "", fmt.Errorf("encode arguments: %w", err)
	}
	out := bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
	sum := sha256.Sum256(out)
	return string(out), hex.EncodeToString(sum[:]), nil
}
