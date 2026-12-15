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
