package main

import (
	"strings"
	"testing"
)

func TestTry(t *testing.T) {
	if got := try("x", func() error { return nil }); got != "PROBE x: ALLOWED" {
		t.Errorf("allowed = %q", got)
	}
	err := errString("open /data/x: permission denied")
	if got, want := try("x", func() error { return err }), "PROBE x: BLOCKED (open /data/x)"; got != want {
		t.Errorf("blocked = %q, want %q", got, want)
	}
}

type errString string

func (e errString) Error() string { return string(e) }

func TestReportListsEveryProbe(t *testing.T) {
	t.Setenv("PROBE_DATA", t.TempDir()+"/missing")
	t.Setenv("PROBE_CONFIG", t.TempDir()+"/missing.json")
	t.Setenv("PROBE_TARGET", "127.0.0.1:1") // nothing listens here: refused at once
	got := strings.Join(report(), "\n")
	for _, name := range []string{
		"uid=", "read_mcportal_db", "list_mcportal_data", "read_mcportal_config", "read_parent_environ",
		"tcp_connect", "write_home", "write_rootfs", "write_tmp", "docker_proxy_tcp", "own env: ",
	} {
		if !strings.Contains(got, name) {
			t.Errorf("report misses %q:\n%s", name, got)
		}
	}
	for _, name := range []string{"read_mcportal_db", "list_mcportal_data", "read_mcportal_config", "tcp_connect"} {
		if !strings.Contains(got, "PROBE "+name+": BLOCKED") {
			t.Errorf("%s should be BLOCKED here:\n%s", name, got)
		}
	}
}

func TestTargetDefault(t *testing.T) {
	t.Setenv("PROBE_TARGET", "")
	if target() != "1.1.1.1:80" {
		t.Errorf("target() = %q", target())
	}
	t.Setenv("PROBE_TARGET", "10.0.0.1:8080")
	if target() != "10.0.0.1:8080" {
		t.Errorf("target() = %q", target())
	}
}
