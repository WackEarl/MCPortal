package auth

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"

	"golang.org/x/crypto/argon2"
)

// Argon2id parameters for the operator password: 2 passes, 64 MiB, 2 threads.
const (
	argonTime    = 2
	argonMemory  = 64 * 1024 // KiB
	argonThreads = 2
	argonKeyLen  = 32
	argonSaltLen = 16
)

// MinPasswordLen is the minimum length of the operator password.
const MinPasswordLen = 12

// maxPasswordLen bounds the work an attacker can cause per attempt.
const maxPasswordLen = 1024

// ErrWeakPassword means the password is too short or too long.
var ErrWeakPassword = fmt.Errorf("the password needs %d to %d characters", MinPasswordLen, maxPasswordLen)

// ValidatePassword returns ErrWeakPassword if pw is too short or too long
// to be an operator password.
func ValidatePassword(pw string) error {
	if len([]rune(pw)) < MinPasswordLen || len(pw) > maxPasswordLen {
		return ErrWeakPassword
	}
	return nil
}

// HashPassword returns an Argon2id hash of pw in PHC format.
func HashPassword(pw string) (string, error) {
	if err := ValidatePassword(pw); err != nil {
		return "", err
	}
	salt := make([]byte, argonSaltLen)
	_, _ = rand.Read(salt) // never fails since Go 1.24
	key := argon2.IDKey([]byte(pw), salt, argonTime, argonMemory, argonThreads, argonKeyLen)
	enc := base64.RawStdEncoding
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s", argon2.Version, argonMemory, argonTime, argonThreads,
		enc.EncodeToString(salt), enc.EncodeToString(key)), nil
}

var errBadHash = errors.New("malformed password hash")

// CheckPassword reports whether pw matches the PHC Argon2id hash. A
// malformed hash never matches.
func CheckPassword(hash, pw string) bool {
	if len(pw) > maxPasswordLen {
		DummyCheck()
		return false
	}
	salt, want, m, t, p, err := parseHash(hash)
	if err != nil {
		DummyCheck()
		return false
	}
	got := argon2.IDKey([]byte(pw), salt, t, m, p, uint32(len(want))) //nolint:gosec // G115: length of a decoded hash, bounded in parseHash
	return subtle.ConstantTimeCompare(got, want) == 1
}

func parseHash(hash string) (salt, key []byte, m, t uint32, p uint8, err error) {
	parts := strings.Split(hash, "$")
	if len(parts) != 6 || parts[1] != "argon2id" || parts[2] != fmt.Sprintf("v=%d", argon2.Version) {
		return nil, nil, 0, 0, 0, errBadHash
	}
	if _, err := fmt.Sscanf(parts[3], "m=%d,t=%d,p=%d", &m, &t, &p); err != nil {
		return nil, nil, 0, 0, 0, errBadHash
	}
	// Bounds keep a tampered hash from causing unbounded work.
	if m < 8*1024 || m > 1024*1024 || t < 1 || t > 16 || p < 1 || p > 16 {
		return nil, nil, 0, 0, 0, errBadHash
	}
	enc := base64.RawStdEncoding
	if salt, err = enc.DecodeString(parts[4]); err != nil || len(salt) < 8 {
		return nil, nil, 0, 0, 0, errBadHash
	}
	if key, err = enc.DecodeString(parts[5]); err != nil || len(key) < 16 || len(key) > 64 {
		return nil, nil, 0, 0, 0, errBadHash
	}
	return salt, key, m, t, p, nil
}

// DummyCheck costs as much as CheckPassword, so that a missing password or
// operator cannot be told apart by timing.
func DummyCheck() {
	argon2.IDKey([]byte("dummy"), make([]byte, argonSaltLen), argonTime, argonMemory, argonThreads, argonKeyLen)
}
