package main

import (
	"strings"
	"testing"
)

func TestPublicURLWarning(t *testing.T) {
	for _, tt := range []struct {
		url  string
		warn bool
	}{
		{"", false},
		{"https://mcportal.example.com", false},
		{"http://localhost:8080", false},
		{"http://127.0.0.1:8080", false},
		{"http://[::1]:8080", false},
		{"http://mcportal.example.com", true},
		{"HTTP://mcportal.example.com", true},
		{"http://192.168.0.10:8080", true},
		{"http://100.95.249.57:18181", true},
		// The same rule as "mcportal doctor": a trailing dot and the case do not matter.
		{"http://localhost.:8080", false},
		{"http://LocalHost.:8080", false},
		{"http://mcportal.localhost.", false},
		{"http://localhost.example.com", true},
	} {
		got := publicURLWarning(tt.url)
		if (got != "") != tt.warn {
			t.Errorf("publicURLWarning(%q) = %q, want a warning: %t", tt.url, got, tt.warn)
		}
		if tt.warn && !strings.Contains(got, tt.url) {
			t.Errorf("publicURLWarning(%q) = %q, want it to name the address", tt.url, got)
		}
	}
}

// An address typed with a password in it is not written to the log.
func TestPublicURLWarningDoesNotPrintTheUserInfo(t *testing.T) {
	for _, u := range []string{
		"http://svcacct:s3cret@mcportal.example.com",
		"http://svcacct:s3cret@mcportal.example.com:8080/base",
		"http://s3cret@192.168.0.10",
	} {
		got := publicURLWarning(u)
		if got == "" {
			t.Errorf("publicURLWarning(%q) = no warning, want one", u)
		}
		if strings.Contains(got, "s3cret") || strings.Contains(got, "svcacct") || !strings.Contains(got, "http://***@") {
			t.Errorf("publicURLWarning(%q) = %q, want the user info replaced by ***@", u, got)
		}
	}
}
