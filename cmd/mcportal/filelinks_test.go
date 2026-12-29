package main

import (
	"errors"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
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

func TestFileLinksEndpoint(t *testing.T) {
	cfg := writeConfig(t, `{"mcpServers": {}}`)
	statusOf := func(base string) int {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPut, base+"/files", strings.NewReader("x"))
		if err != nil {
			t.Fatal(err)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res.StatusCode
	}
	// Off by default; what a run with links left behind is deleted.
	old := filepath.Join(testData(t), "transfers", "old")
	if err := os.MkdirAll(filepath.Dir(old), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(old, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd, base, _ := startServe(t, cfg, "MCPORTAL_PUBLIC_URL=https://portal.example")
	if got := statusOf(base); got != http.StatusNotFound {
		t.Errorf("off: %d, want 404", got)
	}
	if _, err := os.Stat(old); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("off: the file of an earlier run is still there (%v)", err)
	}
	_ = cmd.Process.Signal(os.Interrupt)
	_ = cmd.Wait()

	_, base, _ = startServe(t, cfg, "MCPORTAL_PUBLIC_URL=https://portal.example", "MCPORTAL_FILE_LINKS_MB=1")
	if got := statusOf(base); got != http.StatusUnauthorized {
		t.Errorf("on, without a token: %d, want 401", got)
	}
}
