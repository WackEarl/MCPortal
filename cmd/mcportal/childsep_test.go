package main

import (
	"bufio"
	"encoding/json"
	"os"
	"os/exec"
	"strings"
	"testing"
)

func TestChildSeparationWarning(t *testing.T) {
	tests := []struct {
		name       string
		noChildUID bool
		euid       int
		want       string
	}{
		{"separated", false, 0, ""},
		{"separated, non-root", false, 1000, ""},
		{"root", true, 0, "stdio servers run as root"},
		{"non-root", true, 1000, "stdio servers run as MCPortal's own UID 1000"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := childSeparationWarning(tt.noChildUID, tt.euid)
			if tt.want == "" && got != "" || !strings.Contains(got, tt.want) {
				t.Errorf("childSeparationWarning(%v, %d) = %q, want it to contain %q", tt.noChildUID, tt.euid, got, tt.want)
			}
		})
	}
}

// serveStderr starts serve and returns everything it logged up to and
// including "listening".
func serveStderr(t *testing.T, cfgPath string, extraEnv ...string) string {
	t.Helper()
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(),
		"MCPORTAL_TEST_AS_MAIN=1", "MCPORTAL_TEST_ARGS=serve",
		"MCPORTAL_CONFIG="+cfgPath, "MCPORTAL_DATA="+testData(t),
		"MCPORTAL_LISTEN=127.0.0.1:0")
	cmd.Env = append(cmd.Env, extraEnv...)
	stderr, err := cmd.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	var all strings.Builder
	sc := bufio.NewScanner(stderr)
	for sc.Scan() {
		all.WriteString(sc.Text() + "\n")
		var rec map[string]any
		if json.Unmarshal(sc.Bytes(), &rec) == nil && rec["msg"] == "listening" {
			return all.String()
		}
	}
	t.Fatalf("serve did not log its address:\n%s", all.String())
	return ""
}

// Without MCPORTAL_CHILD_UID, serve warns at startup even when it does not
// run as root: the stdio servers then run as its own user.
func TestServeWarnsWithoutChildUID(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("this test is about the non-root case")
	}
	cfg := writeConfig(t, `{"mcpServers": {"a": {"command": "x"}}}`)
	if out := serveStderr(t, cfg); !strings.Contains(out, "MCPORTAL_CHILD_UID/GID are not set") {
		t.Errorf("serve did not warn about the missing child UID:\n%s", out)
	}
	if out := serveStderr(t, cfg, "MCPORTAL_CHILD_UID=4242", "MCPORTAL_CHILD_GID=4242"); strings.Contains(out, "MCPORTAL_CHILD_UID/GID are not set") {
		t.Errorf("serve warned although the child UID is set:\n%s", out)
	}
}
