package main

import (
	"log/slog"
	"testing"

	"github.com/WackEarl/mcportal/internal/config"
)

// TestConnectorOptions: serve hands the configured limit on to the
// connections.
func TestConnectorOptions(t *testing.T) {
	opts := connectorOptions(slog.New(slog.DiscardHandler), &config.Settings{MaxBodyMB: 64}, nil, nil)
	if opts.MaxResultBytes != 64<<20 {
		t.Errorf("MaxResultBytes = %d, want %d", opts.MaxResultBytes, 64<<20)
	}
}

func TestMaxResultBytes(t *testing.T) {
	for mb, want := range map[int]int64{1: 16 << 20, 16: 16 << 20, 64: 64 << 20, 256: 256 << 20, 4096: 256 << 20} {
		if got := maxResultBytes(mb, 0); got != want {
			t.Errorf("maxResultBytes(%d) = %d, want %d", mb, got, want)
		}
	}
}
