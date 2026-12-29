package main

import (
	"log/slog"
	"testing"

	"github.com/WackEarl/mcportal/internal/config"
)

func TestFileLinksResultLimit(t *testing.T) {
	for _, c := range []struct {
		bodyMB, fileMB int
		want           int64
	}{
		{64, 0, 64 << 20},
		{64, 1, 64 << 20}, // the limit that is there is larger
		{64, 50, 50<<20*8/3 + 1<<20},
		{1, 50, 50<<20*8/3 + 1<<20},
		{256, 90, 256 << 20},
		{64, 90, 90<<20*8/3 + 1<<20},
	} {
		opts := connectorOptions(slog.New(slog.DiscardHandler), &config.Settings{MaxBodyMB: c.bodyMB, FileLinksMB: c.fileMB}, nil, nil)
		if opts.MaxResultBytes != c.want {
			t.Errorf("body %d MB, files %d MB: MaxResultBytes = %d, want %d", c.bodyMB, c.fileMB, opts.MaxResultBytes, c.want)
		}
	}
}
