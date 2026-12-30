package config

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"path/filepath"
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
	// FileLinksMB (MCPORTAL_FILE_LINKS_MB) is the largest file, in MiB, that
	// bots may transfer over short-lived links (12.13); 0 turns the links off.
	FileLinksMB int
	// MaxBotInstances (MCPORTAL_MAX_BOT_INSTANCES) is the most upstream instances
	// of servers with bot variables (12.3b).
	MaxBotInstances int
	// AuditRetentionDays (MCPORTAL_AUDIT_RETENTION_DAYS) is how many days audit
	// entries and unlock requests that are over are kept; 0 keeps them forever.
	AuditRetentionDays int
	ChildUID           *uint32
	ChildGID           *uint32
	LogLevel           slog.Level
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
	// MetricsToken (MCPORTAL_METRICS_TOKEN) turns on GET /metrics and is the
	// Bearer token that scrapers must send. MetricsListen
	// (MCPORTAL_METRICS_LISTEN, host:port) serves /metrics on a separate
	// address instead of the main one; the token is then optional. With
	// neither there is no /metrics.
	MetricsToken  string
	MetricsListen string
	// OperatorFile (MCPORTAL_OPERATOR_PASSWORD_FILE) is the path of
	// a file with the operator password. At start MCPortal sets it when no
	// operator password exists yet; an existing one is never changed. The
	// path is kept as a path (the generic NAME_FILE form would read the
	// content here, without the permission check and the checks of the
	// provisioning).
	OperatorFile string
	// PackagesDir (MCPORTAL_PACKAGES) is where the packages of servers with
	// "package" are installed; PackagesLock (MCPORTAL_PACKAGES_LOCK) is the
	// lock file, default lock.json inside PackagesDir.
	PackagesDir  string
	PackagesLock string
	// SecretsDir (MCPORTAL_SECRETS_DIR, default /secrets) is the directory
	// that the files of ${file:...} references in mcp.json must be in.
	SecretsDir string
	// UpdateCheck (MCPORTAL_UPDATE_CHECK) lets the status page ask GitHub,
	// now and then, for the latest release. On by default.
	UpdateCheck bool
}

// ParseOptions are the options of Parse, Load and NewWatcher that come from
// the settings: the directory of the ${file:...} references, the IDs of the
// servers (for the permission warning of the secret files) and the directories
// that a download server must not write to.
func (s *Settings) ParseOptions() []Option {
	return []Option{WithSecretsDir(s.SecretsDir), WithChildIDs(s.ChildUID, s.ChildGID), WithProtectedDirs(s.DataDir, s.PackagesDir, s.SecretsDir)}
}

// MaxFileLinksMB is the largest accepted MCPORTAL_FILE_LINKS_MB: a file is held
// in memory as base64 while it is passed on, and the answer of a server that
// sends it twice must stay below 256 MiB.
const MaxFileLinksMB = 90

// Limits of MCPORTAL_AUDIT_RETENTION_DAYS; 0 (never delete) is accepted too.
const (
	MinAuditRetentionDays = 7
	MaxAuditRetentionDays = 3650
)

// MinMetricsTokenLength is the shortest accepted MCPORTAL_METRICS_TOKEN.
const MinMetricsTokenLength = 16

// MetricsEnabled reports whether /metrics is served at all.
func (s *Settings) MetricsEnabled() bool { return s.MetricsToken != "" || s.MetricsListen != "" }

// GetenvFunc reads one environment variable.
type GetenvFunc func(string) string

// LoadSettings reads the settings. For every variable NAME, NAME_FILE may
// name a file with the value instead; a file without a value is an error.
func LoadSettings(getenv GetenvFunc) (*Settings, error) {
	get := func(name, def string) (string, error) {
		if f := getenv(name + "_FILE"); f != "" {
			b, err := os.ReadFile(f)
			if err != nil {
				return "", fmt.Errorf("%s_FILE: %w", name, err)
			}
			if len(bytes.TrimSpace(b)) == 0 {
				return "", fmt.Errorf("%s_FILE: the file is empty", name)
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
	num(&s.FileLinksMB, "MCPORTAL_FILE_LINKS_MB", 0, 0, MaxFileLinksMB)
	num(&s.MaxBotInstances, "MCPORTAL_MAX_BOT_INSTANCES", 64, 1, 4096)
	var retention string
	str(&retention, "MCPORTAL_AUDIT_RETENTION_DAYS", "365")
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
	str(&s.MetricsToken, "MCPORTAL_METRICS_TOKEN", "")
	str(&s.MetricsListen, "MCPORTAL_METRICS_LISTEN", "")
	s.OperatorFile = getenv("MCPORTAL_OPERATOR_PASSWORD_FILE")
	str(&s.PackagesDir, "MCPORTAL_PACKAGES", "/packages")
	str(&s.PackagesLock, "MCPORTAL_PACKAGES_LOCK", "")
	str(&s.SecretsDir, "MCPORTAL_SECRETS_DIR", DefaultSecretsDir)
	var update string
	str(&update, "MCPORTAL_UPDATE_CHECK", "true")
	num(&s.BotRate, "MCPORTAL_BOT_RATE", 50, 0, 100000)
	num(&s.BotBurst, "MCPORTAL_BOT_BURST", 200, 1, 100000)
	num(&s.BotConcurrency, "MCPORTAL_BOT_CONCURRENCY", 64, 0, 100000)
	if err != nil {
		return nil, err
	}
	if s.AuditRetentionDays, err = parseRetention(retention); err != nil {
		return nil, err
	}
	if s.UpdateCheck, err = parseSwitch(update); err != nil {
		return nil, fmt.Errorf("MCPORTAL_UPDATE_CHECK must be true or false (also yes/no, on/off or 1/0), not %q", update)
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
	if s.FileLinksMB > 0 && s.PublicURL == "" {
		return nil, errors.New("MCPORTAL_FILE_LINKS_MB needs MCPORTAL_PUBLIC_URL: the links for the bots are made from it")
	}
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
	if err := checkMetrics(s); err != nil {
		return nil, err
	}
	if !filepath.IsAbs(s.PackagesDir) {
		return nil, errors.New("MCPORTAL_PACKAGES must be an absolute path")
	}
	if s.PackagesLock != "" && !filepath.IsAbs(s.PackagesLock) {
		return nil, errors.New("MCPORTAL_PACKAGES_LOCK must be an absolute path")
	}
	if !filepath.IsAbs(s.SecretsDir) || filepath.Clean(s.SecretsDir) == "/" {
		return nil, errors.New("MCPORTAL_SECRETS_DIR must be an absolute path to a directory, not /")
	}
	s.SecretsDir = filepath.Clean(s.SecretsDir)
	if err := s.LogLevel.UnmarshalText([]byte(level)); err != nil {
		return nil, fmt.Errorf("MCPORTAL_LOG_LEVEL: unknown level %q", level)
	}
	return s, nil
}

// parseRetention reads MCPORTAL_AUDIT_RETENTION_DAYS. A value outside the range
// is an error and is not moved to a limit: it decides what is deleted.
func parseRetention(v string) (int, error) {
	n, err := strconv.Atoi(v)
	if err != nil || (n != 0 && (n < MinAuditRetentionDays || n > MaxAuditRetentionDays)) {
		return 0, fmt.Errorf("MCPORTAL_AUDIT_RETENTION_DAYS must be 0 (never delete) or an integer from %d to %d", MinAuditRetentionDays, MaxAuditRetentionDays)
	}
	return n, nil
}

// checkMetrics validates the metrics settings.
func checkMetrics(s *Settings) error {
	if t := s.MetricsToken; t != "" {
		if len(t) < MinMetricsTokenLength {
			return fmt.Errorf("MCPORTAL_METRICS_TOKEN must have at least %d characters (for example openssl rand -hex 32)", MinMetricsTokenLength)
		}
		for i := range len(t) {
			if t[i] <= ' ' || t[i] > '~' {
				return errors.New("MCPORTAL_METRICS_TOKEN must only contain printable ASCII characters without spaces")
			}
		}
	}
	if s.MetricsListen == "" {
		return nil
	}
	host, port, err := net.SplitHostPort(s.MetricsListen)
	if err != nil {
		return errors.New("MCPORTAL_METRICS_LISTEN must be host:port, for example 127.0.0.1:9100 or :9100")
	}
	if n, convErr := strconv.ParseUint(port, 10, 16); convErr != nil || n == 0 {
		return errors.New("MCPORTAL_METRICS_LISTEN needs a port between 1 and 65535")
	}
	mainHost, mainPort, err := net.SplitHostPort(s.Listen)
	if err == nil && mainPort == port && (mainHost == host || isWildcard(mainHost) || isWildcard(host)) {
		return errors.New("MCPORTAL_METRICS_LISTEN must not use the address of MCPORTAL_LISTEN: the metrics are meant for a separate address")
	}
	return nil
}

func isWildcard(host string) bool {
	if host == "" {
		return true
	}
	ip, err := netip.ParseAddr(host)
	return err == nil && ip.IsUnspecified()
}

// parseSwitch reads a yes/no setting: true, yes, on and 1 are true, false,
// no, off and 0 are false, in any letter case and with surrounding spaces.
func parseSwitch(v string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "true", "yes", "on", "1", "t", "y":
		return true, nil
	case "false", "no", "off", "0", "f", "n":
		return false, nil
	}
	return false, errors.New("not a yes/no value")
}
