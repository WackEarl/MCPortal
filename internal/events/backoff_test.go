package events

import (
	"testing"
	"time"
)

func TestDefaultBackoff(t *testing.T) {
	want := map[int]time.Duration{0: time.Second, 1: time.Second, 2: 2 * time.Second, 3: 4 * time.Second, 5: 16 * time.Second, 6: MaxBackoff, 50: MaxBackoff}
	for n, d := range want {
		if got := defaultBackoff(n); got != d {
			t.Errorf("defaultBackoff(%d) = %v, want %v", n, got, d)
		}
	}
}

func TestValidType(t *testing.T) {
	for _, typ := range Types {
		if !ValidType(typ) {
			t.Errorf("ValidType(%q) = false", typ)
		}
	}
	for _, typ := range []string{"", "server", "SERVER_DOWN", "unlock_denied", "*"} {
		if ValidType(typ) {
			t.Errorf("ValidType(%q) = true", typ)
		}
	}
}

func TestIDsAreUnique(t *testing.T) {
	seen := map[string]bool{}
	for range 1000 {
		id := newID()
		if seen[id] || len(id) != len("evt_")+16 {
			t.Fatalf("id %q duplicated or malformed", id)
		}
		seen[id] = true
	}
}
