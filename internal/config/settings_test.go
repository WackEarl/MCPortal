package config

import (
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func getenv(m map[string]string) GetenvFunc { return func(k string) string { return m[k] } }

func TestLoadSettingsDefaults(t *testing.T) {
	s, err := LoadSettings(getenv(nil))
	if err != nil {
		t.Fatalf("LoadSettings() error = %v", err)
	}
	if s.ConfigPath != "/config/mcp.json" || s.Listen != ":8080" || s.IdleMinutes != 60 || s.MaxBodyMB != 64 || s.LogLevel != slog.LevelInfo {
		t.Errorf("LoadSettings() = %+v, want defaults", s)
	}
	if s.ChildUID != nil || s.BotRate != 50 || s.BotBurst != 200 || s.BotConcurrency != 64 || s.TrustedProxies != "" {
		t.Errorf("LoadSettings() = %+v, want default limits and no child uid", s)
	}
}

func TestLoadSettingsUpdateCheck(t *testing.T) {
	s, err := LoadSettings(getenv(nil))
	if err != nil || !s.UpdateCheck {
		t.Errorf("default: UpdateCheck = %v, %v; want true (on by default)", s.UpdateCheck, err)
	}
	// An empty variable is unset, so the default applies.
	if s, err := LoadSettings(getenv(map[string]string{"MCPORTAL_UPDATE_CHECK": ""})); err != nil || !s.UpdateCheck {
		t.Errorf("empty: UpdateCheck = %v, %v; want true", s.UpdateCheck, err)
	}
	// The value can come from a file, and an explicit false switches it off.
	f := filepath.Join(t.TempDir(), "update")
	if err := os.WriteFile(f, []byte("false\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if s, err := LoadSettings(getenv(map[string]string{"MCPORTAL_UPDATE_CHECK_FILE": f})); err != nil || s.UpdateCheck {
		t.Errorf("file false: UpdateCheck = %v, %v; want false", s.UpdateCheck, err)
	}
	for v, want := range map[string]bool{
		"true": true, "1": true, "false": false, "0": false,
		"off": false, "no": false, "OFF": false, "No": false, "False": false, " false ": false, "n": false,
		"on": true, "yes": true, "YES": true, " true ": true,
	} {
		s, err := LoadSettings(getenv(map[string]string{"MCPORTAL_UPDATE_CHECK": v}))
		if err != nil || s.UpdateCheck != want {
			t.Errorf("MCPORTAL_UPDATE_CHECK=%s: %v, %v; want %v", v, s.UpdateCheck, err, want)
		}
	}
	if _, err := LoadSettings(getenv(map[string]string{"MCPORTAL_UPDATE_CHECK": "maybe"})); err == nil || !strings.Contains(err.Error(), "MCPORTAL_UPDATE_CHECK") {
		t.Errorf("MCPORTAL_UPDATE_CHECK=maybe: error = %v, want one that names the variable", err)
	}
}

func TestLoadSettingsValuesAndFile(t *testing.T) {
	f := filepath.Join(t.TempDir(), "listen")
	if err := os.WriteFile(f, []byte(":9090\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := LoadSettings(getenv(map[string]string{
		"MCPORTAL_LISTEN_FILE": f, "MCPORTAL_IDLE_MINUTES": "5",
		"MCPORTAL_CHILD_UID": "1000", "MCPORTAL_CHILD_GID": "100", "MCPORTAL_LOG_LEVEL": "debug",
		"MCPORTAL_TRUSTED_PROXIES": "10.0.0.0/8", "MCPORTAL_BOT_RATE": "0",
		"MCPORTAL_DOCKER_URL": "http://docker-proxy:2375/",
	}))
	if err != nil {
		t.Fatalf("LoadSettings() error = %v", err)
	}
	if s.Listen != ":9090" || s.IdleMinutes != 5 || *s.ChildUID != 1000 || *s.ChildGID != 100 || s.LogLevel != slog.LevelDebug || s.TrustedProxies != "10.0.0.0/8" || s.BotRate != 0 || s.DockerURL != "http://docker-proxy:2375" {
		t.Errorf("LoadSettings() = %+v, want values from env and file", s)
	}
}

func TestLoadSettingsErrors(t *testing.T) {
	for _, m := range []map[string]string{
		{"MCPORTAL_IDLE_MINUTES": "0"},
		// Larger values would overflow time.Duration and the byte limit.
		{"MCPORTAL_IDLE_MINUTES": "9223372036854775807"},
		{"MCPORTAL_IDLE_MINUTES": "10081"},
		{"MCPORTAL_MAX_BODY_MB": "9223372036854775807"},
		{"MCPORTAL_MAX_BODY_MB": "4097"},
		{"MCPORTAL_MAX_BODY_MB": "x"},
		{"MCPORTAL_MAX_BOT_INSTANCES": "0"},
		{"MCPORTAL_MAX_BOT_INSTANCES": "4097"},
		{"MCPORTAL_MAX_BOT_INSTANCES": "x"},
		{"MCPORTAL_CHILD_UID": "1000"},
		{"MCPORTAL_CHILD_UID": "-1", "MCPORTAL_CHILD_GID": "1"},
		{"MCPORTAL_LOG_LEVEL": "loud"},
		{"MCPORTAL_LISTEN_FILE": "/nonexistent/file"},
		{"MCPORTAL_BOT_BURST": "0"},
		{"MCPORTAL_PUBLIC_URL": "portal.example"},
		{"MCPORTAL_DOCKER_URL": "tcp://proxy:2375"},
		{"MCPORTAL_DOCKER_SANDBOX_URL": "tcp://proxy:2375"},
		{"MCPORTAL_DOCKER_SANDBOX_URL": "unix://"},
		{"MCPORTAL_DOCKER_SANDBOX_URL": "unix://relative/path"},
		{"MCPORTAL_DOCKER_SANDBOX_URL": "/var/run/docker.sock"},
		// One proxy for wake and sandbox would give the wake proxy create rights.
		{"MCPORTAL_DOCKER_URL": "http://proxy:2375", "MCPORTAL_DOCKER_SANDBOX_URL": "http://proxy:2375/"},
		{"MCPORTAL_BOT_RATE": "-1"},
		{"MCPORTAL_APPROK_URL": "https://approk.example"},
		{"MCPORTAL_APPROK_TOKEN": "t"},
		{"MCPORTAL_APPROK_CALLBACK_SECRET": "s"},
	} {
		if _, err := LoadSettings(getenv(m)); err == nil {
			t.Errorf("LoadSettings(%v) error = nil, want error", m)
		}
	}
}

func TestLoadSettingsApprok(t *testing.T) {
	f := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(f, []byte("tok\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := LoadSettings(getenv(map[string]string{
		"MCPORTAL_APPROK_URL": "https://approk.example", "MCPORTAL_APPROK_TOKEN_FILE": f,
		"MCPORTAL_APPROK_CALLBACK_SECRET": "whsec_x",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if s.ApprokToken != "tok" || s.ApprokAction != "mcportal-unlock" || s.ApprokCallbackSecret != "whsec_x" {
		t.Errorf("approk settings = %q %q %q", s.ApprokToken, s.ApprokAction, s.ApprokCallbackSecret)
	}
}

func TestLoadSettingsSandboxURL(t *testing.T) {
	for in, want := range map[string]string{
		"http://sandbox-proxy:2375/": "http://sandbox-proxy:2375",
		"unix:///run/sandbox.sock":   "unix:///run/sandbox.sock",
		"https://proxy.example":      "https://proxy.example",
	} {
		s, err := LoadSettings(getenv(map[string]string{"MCPORTAL_DOCKER_URL": "http://docker-proxy:2375", "MCPORTAL_DOCKER_SANDBOX_URL": in}))
		if err != nil || s.DockerSandboxURL != want || s.DockerURL != "http://docker-proxy:2375" {
			t.Errorf("sandbox URL %q = %q, %v; want %q", in, s.DockerSandboxURL, err, want)
		}
	}
	if s, err := LoadSettings(getenv(nil)); err != nil || s.DockerSandboxURL != "" {
		t.Errorf("default sandbox URL = %q, %v; want empty", s.DockerSandboxURL, err)
	}
}

func TestLoadSettingsMetrics(t *testing.T) {
	s, err := LoadSettings(getenv(nil))
	if err != nil || s.MetricsEnabled() {
		t.Fatalf("defaults: %+v, %v; metrics must be off", s, err)
	}
	valid := []map[string]string{
		{"MCPORTAL_METRICS_TOKEN": "0123456789abcdef"},
		{"MCPORTAL_METRICS_LISTEN": "127.0.0.1:9100"},
		{"MCPORTAL_METRICS_LISTEN": ":9100", "MCPORTAL_METRICS_TOKEN": "0123456789abcdef"},
		{"MCPORTAL_METRICS_LISTEN": "[::1]:9100"},
		{"MCPORTAL_METRICS_LISTEN": "127.0.0.1:8080", "MCPORTAL_LISTEN": "10.0.0.5:8080"}, // another interface
	}
	for _, m := range valid {
		s, err := LoadSettings(getenv(m))
		if err != nil || !s.MetricsEnabled() {
			t.Errorf("LoadSettings(%v) = %+v, %v; want metrics on", m, s, err)
		}
	}
	invalid := []map[string]string{
		{"MCPORTAL_METRICS_TOKEN": "short"},
		{"MCPORTAL_METRICS_TOKEN": "0123456789abcde f"},
		{"MCPORTAL_METRICS_TOKEN": "0123456789abcdé"},
		{"MCPORTAL_METRICS_LISTEN": "9100"},
		{"MCPORTAL_METRICS_LISTEN": "localhost"},
		{"MCPORTAL_METRICS_LISTEN": "127.0.0.1:0"},
		{"MCPORTAL_METRICS_LISTEN": "127.0.0.1:99999"},
		{"MCPORTAL_METRICS_LISTEN": "127.0.0.1:http"},
		{"MCPORTAL_METRICS_LISTEN": ":8080"},                                               // the default main address
		{"MCPORTAL_METRICS_LISTEN": "127.0.0.1:8080"},                                      // inside the wildcard of :8080
		{"MCPORTAL_METRICS_LISTEN": "127.0.0.1:9000", "MCPORTAL_LISTEN": "127.0.0.1:9000"}, // same
	}
	for _, m := range invalid {
		if s, err := LoadSettings(getenv(m)); err == nil {
			t.Errorf("LoadSettings(%v) = %+v, want an error", m, s)
		}
	}
}

func TestMetricsTokenFromFile(t *testing.T) {
	f := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(f, []byte("0123456789abcdef\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := LoadSettings(getenv(map[string]string{"MCPORTAL_METRICS_TOKEN_FILE": f}))
	if err != nil || s.MetricsToken != "0123456789abcdef" {
		t.Errorf("LoadSettings() = %+v, %v; want the token from the file", s, err)
	}
}

// The operator password file is kept as a path: the provisioning reads it
// with its own checks, LoadSettings must not read it (and so cannot fail on
// it or leak it).
func TestLoadSettingsOperatorFile(t *testing.T) {
	s, err := LoadSettings(getenv(nil))
	if err != nil || s.OperatorFile != "" {
		t.Errorf("LoadSettings() = %q, %v, want no operator password file", s.OperatorFile, err)
	}
	s, err = LoadSettings(getenv(map[string]string{"MCPORTAL_OPERATOR_PASSWORD_FILE": "/run/secrets/operator_password"}))
	if err != nil || s.OperatorFile != "/run/secrets/operator_password" {
		t.Errorf("LoadSettings() = %q, %v, want the path unread (the file does not exist)", s.OperatorFile, err)
	}
}

func TestLoadSettingsPackages(t *testing.T) {
	s, err := LoadSettings(getenv(nil))
	if err != nil || s.PackagesDir != "/packages" || s.PackagesLock != "" {
		t.Errorf("LoadSettings() = %+v, %v; want /packages and no lock path", s, err)
	}
	s, err = LoadSettings(getenv(map[string]string{"MCPORTAL_PACKAGES": "/srv/pkgs", "MCPORTAL_PACKAGES_LOCK": "/config/packages.lock.json"}))
	if err != nil || s.PackagesDir != "/srv/pkgs" || s.PackagesLock != "/config/packages.lock.json" {
		t.Errorf("LoadSettings() = %+v, %v; want the values from env", s, err)
	}
	for _, m := range []map[string]string{
		{"MCPORTAL_PACKAGES": "relative/dir"},
		{"MCPORTAL_PACKAGES_LOCK": "lock.json"},
	} {
		if _, err := LoadSettings(getenv(m)); err == nil {
			t.Errorf("LoadSettings(%v) error = nil, want an error for a relative path", m)
		}
	}
}
