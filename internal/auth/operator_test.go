package auth

import (
	"strings"
	"testing"
	"time"
)

func TestPasswordHashing(t *testing.T) {
	hash, err := HashPassword("correct horse battery")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(hash, "$argon2id$v=19$m=65536,t=2,p=2$") {
		t.Errorf("HashPassword() = %q, want PHC argon2id with approk's parameters", hash)
	}
	if !CheckPassword(hash, "correct horse battery") {
		t.Error("CheckPassword(right) = false")
	}
	for _, pw := range []string{"", "correct horse batter", "correct horse battery ", strings.Repeat("x", 2000)} {
		if CheckPassword(hash, pw) {
			t.Errorf("CheckPassword(%q) = true", pw)
		}
	}
	for _, bad := range []string{"", "plain", "$argon2i$v=19$m=65536,t=2,p=2$c2FsdHNhbHQ$a2V5a2V5a2V5a2V5a2V5",
		"$argon2id$v=19$m=999999999,t=2,p=2$c2FsdHNhbHQ$a2V5a2V5a2V5a2V5a2V5", "$argon2id$v=19$m=65536,t=99,p=2$c2FsdHNhbHQ$a2V5a2V5a2V5a2V5a2V5"} {
		if CheckPassword(bad, "correct horse battery") {
			t.Errorf("CheckPassword(malformed %q) = true", bad)
		}
	}
	if _, err := HashPassword("short"); err == nil {
		t.Error("HashPassword(short) succeeded")
	}
	if other, _ := HashPassword("correct horse battery"); other == hash {
		t.Error("two hashes of the same password are equal (no salt)")
	}
}

// RFC 6238 appendix B, SHA-1 test vectors (last six digits).
func TestTOTPVectors(t *testing.T) {
	secret := b32.EncodeToString([]byte("12345678901234567890"))
	for _, tc := range []struct {
		unix int64
		want string
	}{{59, "287082"}, {1111111109, "081804"}, {1111111111, "050471"}, {1234567890, "005924"}, {2000000000, "279037"}} {
		got, err := TOTPCode(secret, time.Unix(tc.unix, 0))
		if err != nil || got != tc.want {
			t.Errorf("TOTPCode(%d) = %q, %v; want %q", tc.unix, got, err, tc.want)
		}
	}
}

func TestCheckTOTP(t *testing.T) {
	secret := NewTOTPSecret()
	now := time.Unix(1_800_000_000, 0)
	for _, off := range []time.Duration{-30 * time.Second, 0, 30 * time.Second} {
		code, _ := TOTPCode(secret, now.Add(off))
		step, ok := CheckTOTP(secret, code, now)
		if !ok || step != now.Add(off).Unix()/30 {
			t.Errorf("CheckTOTP(code at %v) = %d, %v; want its step", off, step, ok)
		}
	}
	for _, off := range []time.Duration{-90 * time.Second, 90 * time.Second} {
		code, _ := TOTPCode(secret, now.Add(off))
		if _, ok := CheckTOTP(secret, code, now); ok {
			t.Errorf("CheckTOTP(code at %v) accepted, want only ±1 step", off)
		}
	}
	for _, bad := range []string{"", "12345", "1234567", "abcdef"} {
		if _, ok := CheckTOTP(secret, bad, now); ok {
			t.Errorf("CheckTOTP(%q) accepted", bad)
		}
	}
	if !strings.HasPrefix(TOTPURI(secret, "MCPortal", "operator"), "otpauth://totp/MCPortal:operator?") {
		t.Errorf("TOTPURI() = %q", TOTPURI(secret, "MCPortal", "operator"))
	}
}

func TestSecretKey(t *testing.T) {
	hexKey := strings.Repeat("ab", 32)
	k, err := ParseSecretKey(hexKey)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"q6urq6urq6urq6urq6urq6urq6urq6urq6urq6urq6s=", "q6urq6urq6urq6urq6urq6urq6urq6urq6urq6urq6s"} {
		other, err := ParseSecretKey(s)
		if err != nil || *other != *k {
			t.Errorf("ParseSecretKey(base64 %q) = %v, want the same key", s, err)
		}
	}
	for _, bad := range []string{"", "short", strings.Repeat("ab", 31), strings.Repeat("zz", 32)} {
		if _, err := ParseSecretKey(bad); err == nil {
			t.Errorf("ParseSecretKey(%q) succeeded", bad)
		}
	}
	sealed := k.Seal("JBSWY3DPEHPK3PXP")
	if strings.Contains(sealed, "JBSWY3DPEHPK3PXP") {
		t.Fatal("Seal() leaks the plain text")
	}
	if got, err := k.Open(sealed); err != nil || got != "JBSWY3DPEHPK3PXP" {
		t.Errorf("Open(Seal()) = %q, %v", got, err)
	}
	wrong, _ := ParseSecretKey(strings.Repeat("cd", 32))
	if _, err := wrong.Open(sealed); err == nil {
		t.Error("Open() with the wrong key succeeded")
	}
	if _, err := k.Open("bm9wZQ=="); err == nil {
		t.Error("Open(garbage) succeeded")
	}
}
