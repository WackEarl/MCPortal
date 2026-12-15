package main

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/WackEarl/mcportal/examples"
)

func TestSeedConfigLogs(t *testing.T) {
	for _, tc := range []struct {
		name     string
		existing *string
		wantLog  string
	}{
		{name: "missing", wantLog: `"action":"created"`},
		{name: "empty", existing: new(""), wantLog: `"action":"replaced empty file"`},
		{name: "only spaces", existing: new("  \n"), wantLog: `"action":"replaced empty file"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "mcp.json")
			if tc.existing != nil {
				if err := os.WriteFile(path, []byte(*tc.existing), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			var out bytes.Buffer
			seedConfig(slog.New(slog.NewJSONHandler(&out, nil)), path, examples.DefaultMCPJSON)
			for _, want := range []string{tc.wantLog, `"level":"INFO"`, `"mode":"0600"`, `"path":"` + path + `"`} {
				if !strings.Contains(out.String(), want) {
					t.Errorf("log lacks %s: %s", want, out.String())
				}
			}
			if data, _ := os.ReadFile(path); !bytes.Equal(data, examples.DefaultMCPJSON) {
				t.Errorf("file = %q, want the example config", data)
			}
		})
	}
}

func TestSeedConfigKeepsContentAndWarnsOnFailure(t *testing.T) {
	path := writeConfig(t, `{"mcpServers": {"mine": {"command": "x"}}}`)
	var out bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&out, nil))
	seedConfig(log, path, examples.DefaultMCPJSON)
	if out.Len() != 0 {
		t.Errorf("a config with content logged %q, want nothing", out.String())
	}
	if data, _ := os.ReadFile(path); !strings.Contains(string(data), `"mine"`) || bytes.Equal(data, examples.DefaultMCPJSON) {
		t.Errorf("a config with content was changed: %q", data)
	}

	missingDir := filepath.Join(t.TempDir(), "absent", "mcp.json")
	seedConfig(log, missingDir, examples.DefaultMCPJSON)
	var rec map[string]any
	if err := json.Unmarshal(out.Bytes(), &rec); err != nil || rec["level"] != "WARN" || rec["path"] != missingDir {
		t.Errorf("log = %q (%v), want one warning that names the path", out.String(), err)
	}
}

// TestServeCreatesTheDefaultConfig starts the real serve command with no
// config file, and again with an empty one: it starts with the example
// servers, and the file is private to the owner.
func TestServeCreatesTheDefaultConfig(t *testing.T) {
	for _, existing := range []*string{nil, new(""), new(" \n")} {
		path := filepath.Join(t.TempDir(), "mcp.json")
		if existing != nil {
			if err := os.WriteFile(path, []byte(*existing), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		cmd, base, _ := startServe(t, path)
		data, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(data, examples.DefaultMCPJSON) {
			t.Errorf("config file = %q, %v; want the example config", data, err)
		}
		if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o600 {
			t.Errorf("config file mode = %v, %v; want 0600", fi.Mode().Perm(), err)
		}
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, base+"/livez", nil)
		resp, err := http.DefaultClient.Do(req)
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Errorf("GET /livez = %v, %v; want 200", resp, err)
		}
		resp.Body.Close()
		start := time.Now()
		if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
			t.Fatal(err)
		}
		waitExit(t, cmd, start)
	}
}

// TestOtherCommandsLeaveTheConfigAlone: only serve writes the default file.
func TestOtherCommandsLeaveTheConfigAlone(t *testing.T) {
	data := testData(t)
	env := func(path string) func(string) string {
		return func(k string) string {
			return map[string]string{"MCPORTAL_CONFIG": path, "MCPORTAL_DATA": data}[k]
		}
	}
	for _, cmd := range [][]string{{"validate"}, {"doctor"}, {"packages", "list"}, {"unlock", "list"}} {
		t.Run(strings.Join(cmd, " "), func(t *testing.T) {
			empty := writeConfig(t, "")
			missing := filepath.Join(t.TempDir(), "mcp.json")
			_ = run(t.Context(), cmd, strings.NewReader(""), io.Discard, io.Discard, env(empty))
			_ = run(t.Context(), cmd, strings.NewReader(""), io.Discard, io.Discard, env(missing))
			if fi, err := os.Stat(empty); err != nil || fi.Size() != 0 {
				t.Errorf("the empty config was changed: %v, %v", fi, err)
			}
			if _, err := os.Stat(missing); err == nil {
				t.Error("the missing config was created")
			}
		})
	}
}
