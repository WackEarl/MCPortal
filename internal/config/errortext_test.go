package config

import (
	"strings"
	"testing"
)

func TestExpandErrorHasAFixedText(t *testing.T) {
	_, err := expand("x${s3cr3t!pw}y", func(string) (string, bool) { return "", false }, nil)
	if err == nil || err.Error() != "invalid ${...} expression" {
		t.Errorf("expand() error = %v", err)
	}
	cfg, err := Parse([]byte(`{"mcpServers": {"a": {"command": "x", "env": {"PASS": "x${s3cr3t!pw}y"}}}}`),
		func(string) (string, bool) { return "", false })
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Servers["a"].Error; !strings.Contains(got, "env.PASS") || !strings.Contains(got, "invalid ${...} expression") || strings.Contains(got, "s3cr3t") {
		t.Errorf("server error = %q", got)
	}
}
