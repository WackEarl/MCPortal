package auth

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"strings"

	"golang.org/x/crypto/nacl/secretbox"
)

// SecretKey encrypts secrets at rest (the operator's TOTP secret) with
// NaCl secretbox.
type SecretKey [32]byte

// ErrSecretKey means MCPORTAL_SECRET_KEY is missing or malformed.
var ErrSecretKey = errors.New("MCPORTAL_SECRET_KEY must be 32 bytes, as 64 hex characters or base64")

// ParseSecretKey parses 32 bytes given as hex or (raw/padded, std/url)
// base64.
func ParseSecretKey(s string) (*SecretKey, error) {
	s = strings.TrimSpace(s)
	var b []byte
	if len(s) == 64 {
		b, _ = hex.DecodeString(s)
	}
	for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
		if len(b) == 32 {
			break
		}
		b, _ = enc.DecodeString(s)
	}
	if len(b) != 32 {
		return nil, ErrSecretKey
	}
	var k SecretKey
	copy(k[:], b)
	return &k, nil
}

var errDecrypt = errors.New("the secret cannot be decrypted with MCPORTAL_SECRET_KEY")

// Seal encrypts plain; the result is base64 of nonce and box.
func (k *SecretKey) Seal(plain string) string {
	var nonce [24]byte
	_, _ = rand.Read(nonce[:]) // never fails since Go 1.24
	key := [32]byte(*k)
	return base64.StdEncoding.EncodeToString(secretbox.Seal(nonce[:], []byte(plain), &nonce, &key))
}

// Open decrypts a value from Seal.
func (k *SecretKey) Open(sealed string) (string, error) {
	b, err := base64.StdEncoding.DecodeString(sealed)
	if err != nil || len(b) < 24+secretbox.Overhead {
		return "", errDecrypt
	}
	var nonce [24]byte
	copy(nonce[:], b[:24])
	key := [32]byte(*k)
	plain, ok := secretbox.Open(nil, b[24:], &nonce, &key)
	if !ok {
		return "", errDecrypt
	}
	return string(plain), nil
}
