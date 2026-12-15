package config

import (
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
)

func rateServer(t *testing.T, fields string) *Server {
	t.Helper()
	cfg, err := Parse([]byte(`{"mcpServers": {"s": {"command": "x"`+fields+`}}}`), env(nil))
	if err != nil {
		t.Fatal(err)
	}
	return cfg.Servers["s"]
}

func TestRateLimitParses(t *testing.T) {
	s := rateServer(t, `, "rateLimit": {"send_mail": {"calls": 3, "perMinutes": 60}, "delete.file": {"calls": 1000, "perMinutes": 10080}}`)
	if s.Error != "" {
		t.Fatalf("error %q", s.Error)
	}
	want := map[string]Rate{
		"send_mail":   {Calls: 3, Window: time.Hour},
		"delete.file": {Calls: MaxRateCalls, Window: 7 * 24 * time.Hour},
	}
	if diff := cmp.Diff(want, s.RateLimits); diff != "" {
		t.Errorf("RateLimits (-want +got):\n%s", diff)
	}
	if r, ok := s.RateLimit("send_mail"); !ok || r.Calls != 3 {
		t.Errorf("RateLimit(send_mail) = %v, %v", r, ok)
	}
	if _, ok := s.RateLimit("send_mail2"); ok {
		t.Error("RateLimit matched a different name: limits are by exact name")
	}
	if _, ok := s.RateLimit("Send_Mail"); ok {
		t.Error("RateLimit matched another case")
	}
}

// Without the field there is no limit (the default), and nothing else is changed.
func TestRateLimitIsOffByDefault(t *testing.T) {
	s := rateServer(t, ``)
	if s.Error != "" || s.RateLimits != nil {
		t.Errorf("server without rateLimit: error %q, limits %v", s.Error, s.RateLimits)
	}
	if _, ok := s.RateLimit("anything"); ok {
		t.Error("a limit without any rateLimit")
	}
}

// Every mistake puts the server out of service: it must never run without the
// limit the operator asked for. The error names the problem and no value.
func TestRateLimitMistakesFailClosed(t *testing.T) {
	for name, field := range map[string]string{
		"null":              `"rateLimit": null`,
		"false":             `"rateLimit": false`,
		"true":              `"rateLimit": true`,
		"string":            `"rateLimit": "3/h"`,
		"array":             `"rateLimit": []`,
		"empty object":      `"rateLimit": {}`,
		"number as limit":   `"rateLimit": {"send_mail": 3}`,
		"null limit":        `"rateLimit": {"send_mail": null}`,
		"empty limit":       `"rateLimit": {"send_mail": {}}`,
		"no perMinutes":     `"rateLimit": {"send_mail": {"calls": 3}}`,
		"no calls":          `"rateLimit": {"send_mail": {"perMinutes": 60}}`,
		"zero calls":        `"rateLimit": {"send_mail": {"calls": 0, "perMinutes": 60}}`,
		"negative calls":    `"rateLimit": {"send_mail": {"calls": -1, "perMinutes": 60}}`,
		"too many calls":    `"rateLimit": {"send_mail": {"calls": 1001, "perMinutes": 60}}`,
		"zero minutes":      `"rateLimit": {"send_mail": {"calls": 1, "perMinutes": 0}}`,
		"too long a window": `"rateLimit": {"send_mail": {"calls": 1, "perMinutes": 10081}}`,
		"fraction":          `"rateLimit": {"send_mail": {"calls": 1.5, "perMinutes": 60}}`,
		"float integer":     `"rateLimit": {"send_mail": {"calls": 3.0, "perMinutes": 60}}`,
		"string number":     `"rateLimit": {"send_mail": {"calls": "3", "perMinutes": 60}}`,
		"huge number":       `"rateLimit": {"send_mail": {"calls": 1e400, "perMinutes": 60}}`,
		"unknown field":     `"rateLimit": {"send_mail": {"calls": 3, "perMinutes": 60, "burst": 2}}`,
		"typo in field":     `"rateLimit": {"send_mail": {"call": 3, "perMinutes": 60}}`,
		"prefix pattern":    `"rateLimit": {"send_*": {"calls": 3, "perMinutes": 60}}`,
		"star":              `"rateLimit": {"*": {"calls": 3, "perMinutes": 60}}`,
		"empty tool name":   `"rateLimit": {"": {"calls": 3, "perMinutes": 60}}`,
		"long tool name":    `"rateLimit": {"` + strings.Repeat("a", 129) + `": {"calls": 3, "perMinutes": 60}}`,
		"duplicate tool":    `"rateLimit": {"send_mail": {"calls": 3, "perMinutes": 60}, "send_mail": {"calls": 9, "perMinutes": 60}}`,
		"duplicate field":   `"rateLimit": {"send_mail": {"calls": 3, "calls": 9, "perMinutes": 60}}`,
		"one bad of two":    `"rateLimit": {"ok": {"calls": 3, "perMinutes": 60}, "bad": {"calls": 0, "perMinutes": 60}}`,
		// A misspelt field name would leave the tool unlimited.
		"typo ratelimit":  `"ratelimit": {"send_mail": {"calls": 3, "perMinutes": 60}}`,
		"typo rateLimits": `"rateLimits": {"send_mail": {"calls": 3, "perMinutes": 60}}`,
		"typo rate_limit": `"rate_limit": {"send_mail": {"calls": 3, "perMinutes": 60}}`,
		"typo rate-limit": `"Rate-Limit": {"send_mail": {"calls": 3, "perMinutes": 60}}`,
	} {
		s := rateServer(t, ", "+field)
		if s.Error == "" {
			t.Errorf("%s: server is served, want config_error", name)
			continue
		}
		if strings.Contains(s.Error, "3/h") || strings.Contains(s.Error, "1e400") {
			t.Errorf("%s: error %q repeats a value", name, s.Error)
		}
	}
}

// A broken limit takes only its own server out of service.
func TestRateLimitErrorOnlyAffectsItsServer(t *testing.T) {
	cfg, err := Parse([]byte(`{"mcpServers": {
		"bad": {"command": "x", "rateLimit": {"t": {"calls": 0, "perMinutes": 1}}},
		"good": {"command": "x", "rateLimit": {"t": {"calls": 1, "perMinutes": 1}}}}}`), env(nil))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Servers["bad"].Error == "" || cfg.Servers["good"].Error != "" {
		t.Errorf("bad error %q, good error %q", cfg.Servers["bad"].Error, cfg.Servers["good"].Error)
	}
}

// A change of the limit is applied without a restart.
func TestRateLimitChangeIsAnUpdate(t *testing.T) {
	parse := func(rl string) *Config {
		cfg, err := Parse([]byte(`{"mcpServers": {"s": {"command": "x"`+rl+`}}}`), env(nil))
		if err != nil {
			t.Fatal(err)
		}
		return cfg
	}
	a := parse(`, "rateLimit": {"t": {"calls": 1, "perMinutes": 5}}`)
	same := parse(`, "rateLimit": {"t": {"perMinutes": 5, "calls": 1}}`)
	if ch := Diff(a, same); len(ch) != 0 {
		t.Errorf("same limit: changes %v", ch)
	}
	for name, b := range map[string]*Config{
		"calls":   parse(`, "rateLimit": {"t": {"calls": 2, "perMinutes": 5}}`),
		"window":  parse(`, "rateLimit": {"t": {"calls": 1, "perMinutes": 6}}`),
		"tool":    parse(`, "rateLimit": {"u": {"calls": 1, "perMinutes": 5}}`),
		"removed": parse(``),
	} {
		ch := Diff(a, b)
		if len(ch) != 1 || ch[0].Kind != Update || strings.Join(ch[0].Fields, ",") != "rateLimit" {
			t.Errorf("%s: changes %+v, want one update of rateLimit", name, ch)
		}
		if a.Servers["s"].StartHash() != b.Servers["s"].StartHash() {
			t.Errorf("%s: the start hash changed: the server would restart", name)
		}
	}
}
