// Package pinhash is the hash of a pinned tool definition (see
// internal/toolpin). It is a package of its own so that the store can check a
// hash it is given without depending on the code that builds the definition.
package pinhash

import (
	"crypto/sha256"
	"encoding/hex"
)

// domain separates the hash of a definition from every other SHA-256 in
// MCPortal and carries the version of the definition format: a change of what
// the hash covers changes this string, which makes every approval unapproved
// instead of silently comparing different things.
const domain = "mcportal tool pin v1\n"

// Sum returns the hash of a canonical definition as 64 lowercase hex digits.
func Sum(definition []byte) string {
	h := sha256.New()
	h.Write([]byte(domain))
	h.Write(definition)
	return hex.EncodeToString(h.Sum(nil))
}
