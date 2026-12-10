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
	// InsecureNoAuth allows serving /hub without bot authentication. Bot
	// tokens are not implemented yet; without this switch serve refuses to
	// start.
	InsecureNoAuth bool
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
	var level string
	str(&level, "MCPORTAL_LOG_LEVEL", "info")
	var insecure string
	str(&insecure, "MCPORTAL_INSECURE_NO_AUTH", "")
	if err != nil {
		return nil, err
	}
	if (s.ChildUID == nil) != (s.ChildGID == nil) {
		return nil, errors.New("MCPORTAL_CHILD_UID and MCPORTAL_CHILD_GID must be set together")
	}
	if err := s.LogLevel.UnmarshalText([]byte(level)); err != nil {
		return nil, fmt.Errorf("MCPORTAL_LOG_LEVEL: unknown level %q", level)
	}
	s.InsecureNoAuth = insecure == "1" || insecure == "true"
	return s, nil
}
