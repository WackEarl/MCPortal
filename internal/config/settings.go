package config

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"
)

// Settings are read from the environment of MCPortal. Settings of later
// packages are added when they are implemented.
type Settings struct {
	ConfigPath  string
	DataDir     string
	Listen      string
	PublicURL   string
	IdleMinutes int
	MaxBodyMB   int
	ChildUID    *uint32
	ChildGID    *uint32
	LogLevel    slog.Level
	// approk binding (all optional). Without URL and token the approk path
	// is off; without the callback secret there is no callback endpoint and
	// MCPortal only polls.
	ApprokURL            string
	ApprokToken          string
	ApprokCallbackSecret string
	ApprokAction         string
	// TrustedProxies (MCPORTAL_TRUSTED_PROXIES, comma-separated CIDRs):
	// only requests from there may set the client address with
	// X-Forwarded-For.
	TrustedProxies string
	// SecretKey (MCPORTAL_SECRET_KEY) encrypts the operator's TOTP secret.
	SecretKey string
	// Per-bot limits: requests per second, burst and concurrent requests.
	BotRate        int
	BotBurst       int
	BotConcurrency int
	// DockerURL (MCPORTAL_DOCKER_URL) is the Docker socket proxy for
	// container wake and the sandbox; empty means both are off.
	DockerURL string
	// DockerSandboxURL (MCPORTAL_DOCKER_SANDBOX_URL) is the Docker socket
	// proxy of the docker sandbox. It needs create rights and is always a
	// separate instance from DockerURL. http://, https:// or
	// unix:///absolute/path.
	DockerSandboxURL string
}

// GetenvFunc reads one environment variable.
type GetenvFunc func(string) string

// LoadSettings reads the settings. For every variable NAME, NAME_FILE may
// name a file with the value instead.
func LoadSettings(getenv GetenvFunc) (*Settings, error) {
	get := func(name, def string) (string, error) {
		if f := getenv(name + "_FILE"); f != "" {
			b, err := os.ReadFile(f)
			if err != nil {
				return "", fmt.Errorf("%s_FILE: %w", name, err)
			}
			return strings.TrimRight(string(b), "\r\n"), nil
		}
		if v := getenv(name); v != "" {
			return v, nil
		}
		return def, nil
	}
	s := &Settings{}
	var err error
	str := func(dst *string, name, def string) {
		if err == nil {
			*dst, err = get(name, def)
		}
	}
	num := func(dst *int, name string, def, minVal, maxVal int) {
		if err != nil {
			return
		}
		var v string
		if v, err = get(name, strconv.Itoa(def)); err != nil {
			return
		}
		n, convErr := strconv.Atoi(v)
		if convErr != nil || n < minVal || n > maxVal {
			err = fmt.Errorf("%s must be an integer from %d to %d", name, minVal, maxVal)
			return
		}
		*dst = n
	}
	id := func(name string) *uint32 {
		if err != nil {
			return nil
		}
		v, e := get(name, "")
		if e != nil || v == "" {
			err = e
			return nil
		}
		n, convErr := strconv.ParseUint(v, 10, 32)
		if convErr != nil {
			err = fmt.Errorf("%s must be a numeric id", name)
			return nil
		}
		u := uint32(n)
		return &u
	}
	str(&s.ConfigPath, "MCPORTAL_CONFIG", "/config/mcp.json")
	str(&s.DataDir, "MCPORTAL_DATA", "/data")
	str(&s.Listen, "MCPORTAL_LISTEN", ":8080")
	str(&s.PublicURL, "MCPORTAL_PUBLIC_URL", "")
	num(&s.IdleMinutes, "MCPORTAL_IDLE_MINUTES", 60, 1, MaxIdleMinutes)
	num(&s.MaxBodyMB, "MCPORTAL_MAX_BODY_MB", 64, 1, MaxBodyMB)
	s.ChildUID = id("MCPORTAL_CHILD_UID")
	s.ChildGID = id("MCPORTAL_CHILD_GID")
	str(&s.ApprokURL, "MCPORTAL_APPROK_URL", "")
	str(&s.ApprokToken, "MCPORTAL_APPROK_TOKEN", "")
	str(&s.ApprokCallbackSecret, "MCPORTAL_APPROK_CALLBACK_SECRET", "")
	str(&s.ApprokAction, "MCPORTAL_APPROK_ACTION", "mcportal-unlock")
	var level string
	str(&level, "MCPORTAL_LOG_LEVEL", "info")
	str(&s.TrustedProxies, "MCPORTAL_TRUSTED_PROXIES", "")
	str(&s.DockerURL, "MCPORTAL_DOCKER_URL", "")
	str(&s.DockerSandboxURL, "MCPORTAL_DOCKER_SANDBOX_URL", "")
	str(&s.SecretKey, "MCPORTAL_SECRET_KEY", "")
	num(&s.BotRate, "MCPORTAL_BOT_RATE", 50, 0, 100000)
	num(&s.BotBurst, "MCPORTAL_BOT_BURST", 200, 1, 100000)
	num(&s.BotConcurrency, "MCPORTAL_BOT_CONCURRENCY", 64, 0, 100000)
	if err != nil {
		return nil, err
	}
	if (s.ChildUID == nil) != (s.ChildGID == nil) {
		return nil, errors.New("MCPORTAL_CHILD_UID and MCPORTAL_CHILD_GID must be set together")
	}
	if (s.ApprokURL == "") != (s.ApprokToken == "") {
		return nil, errors.New("MCPORTAL_APPROK_URL and MCPORTAL_APPROK_TOKEN must be set together")
	}
	if s.ApprokCallbackSecret != "" && s.ApprokURL == "" {
		return nil, errors.New("MCPORTAL_APPROK_CALLBACK_SECRET needs MCPORTAL_APPROK_URL and MCPORTAL_APPROK_TOKEN")
	}
	if s.PublicURL != "" && !strings.HasPrefix(s.PublicURL, "https://") && !strings.HasPrefix(s.PublicURL, "http://") {
		return nil, errors.New("MCPORTAL_PUBLIC_URL must start with https:// or http://")
	}
	s.PublicURL = strings.TrimRight(s.PublicURL, "/")
	if s.DockerURL != "" && !strings.HasPrefix(s.DockerURL, "http://") && !strings.HasPrefix(s.DockerURL, "https://") {
		return nil, errors.New("MCPORTAL_DOCKER_URL must start with http:// or https:// (the address of the Docker socket proxy)")
	}
	s.DockerURL = strings.TrimRight(s.DockerURL, "/")
	if u := s.DockerSandboxURL; u != "" {
		unix := strings.HasPrefix(u, "unix:///") && len(u) > len("unix:///")
		if !unix && !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
			return nil, errors.New("MCPORTAL_DOCKER_SANDBOX_URL must start with http://, https:// or unix:/// (the address of the Docker socket proxy for the sandbox)")
		}
		s.DockerSandboxURL = strings.TrimRight(u, "/")
		if s.DockerSandboxURL == s.DockerURL {
			return nil, errors.New("MCPORTAL_DOCKER_SANDBOX_URL must not be the same proxy as MCPORTAL_DOCKER_URL: the sandbox proxy may create containers, the wake proxy must not")
		}
	}
	if err := s.LogLevel.UnmarshalText([]byte(level)); err != nil {
		return nil, fmt.Errorf("MCPORTAL_LOG_LEVEL: unknown level %q", level)
	}
	return s, nil
}
