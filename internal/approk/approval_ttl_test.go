package approk

import (
	"testing"
	"time"
)

func TestApprovalTTL(t *testing.T) {
	tests := []struct {
		ttl  time.Duration
		want string
	}{
		{0, ""},
		{-time.Second, ""},
		{10 * time.Minute, "10m0s"},
		{10*time.Minute - 300*time.Millisecond, "10m0s"},
		{9*time.Minute + 59*time.Second + time.Millisecond, "10m0s"},
		{90 * time.Second, "1m30s"},
		{20 * time.Second, "1m0s"},
	}
	for _, tt := range tests {
		if got := approvalTTL(tt.ttl); got != tt.want {
			t.Errorf("approvalTTL(%v) = %q, want %q", tt.ttl, got, tt.want)
		}
	}
}
