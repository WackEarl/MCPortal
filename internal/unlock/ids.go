package unlock

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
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
		if dec.More() {
			return "", "", errors.New("arguments are not a single JSON value")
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
