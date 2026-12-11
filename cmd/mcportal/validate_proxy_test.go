package main

import (
	"bytes"
	"strings"
	"testing"
)

func envOf(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

// validate must not say ok for a docker server that cannot run because the
// sandbox proxy is not configured.
func TestValidateReportsMissingSandboxProxy(t *testing.T) {
	path := writeConfig(t, `{"mcpServers": {"box": {"type": "docker", "image": "`+serveSandboxImage+`"}, "plain": {"command": "x"}}}`)
	var out, errOut bytes.Buffer
	code := run(t.Context(), []string{"validate", "--config", path}, strings.NewReader(""), &out, &errOut, envOf(nil))
	if code != 1 {
		t.Errorf("validate = %d, want 1: the docker server has no sandbox proxy\n%s", code, out.String())
	}
	if !strings.Contains(out.String(), "error   box (docker): MCPORTAL_DOCKER_SANDBOX_URL is not set") {
		t.Errorf("validate output does not report the missing sandbox proxy:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "ok      plain (stdio)") {
		t.Errorf("validate output lost the stdio server:\n%s", out.String())
	}

	out.Reset()
	code = run(t.Context(), []string{"validate", "--config", path}, strings.NewReader(""), &out, &errOut,
		envOf(map[string]string{"MCPORTAL_DOCKER_SANDBOX_URL": "http://127.0.0.1:2375"}))
	if code != 0 || !strings.Contains(out.String(), "ok      box (docker)") {
		t.Errorf("validate with the proxy set = %d, want 0 and ok:\n%s", code, out.String())
	}
}
