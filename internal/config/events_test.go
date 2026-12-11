package config

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/WackEarl/mcportal/internal/events"
)

const eventSecret = "0123456789abcdef-secret"

func parseEventsCfg(t *testing.T, evs string, vars map[string]string) (*Config, error) {
	t.Helper()
	js := `{"mcpServers": {"a": {"command": "x"}}`
	if evs != "" {
		js += `, "events": ` + evs
	}
	return Parse([]byte(js+`}`), env(vars))
}

func TestEventsAbsent(t *testing.T) {
	for _, evs := range []string{"", "null", "{}"} {
		cfg, err := parseEventsCfg(t, evs, nil)
		if err != nil {
			t.Fatalf("events %q: %v", evs, err)
		}
		if len(cfg.Events) != 0 {
			t.Errorf("events %q: receivers = %+v, want none", evs, cfg.Events)
		}
		for _, w := range cfg.Warnings {
			if strings.Contains(w, "events") {
				t.Errorf("events %q: unexpected warning %q", evs, w)
			}
		}
	}
}

func TestEventsValid(t *testing.T) {
	cfg, err := parseEventsCfg(t, `{
		"ops": {"url": "https://hooks.example.com/mcportal", "secret": "${EVENTS_SECRET}"},
		"local": {"url": "http://127.0.0.1:9000/in", "secret": "`+eventSecret+`", "events": ["unlock_granted", "server_down", "server_down"], "timeoutSeconds": 10, "retries": 0},
		"lo6": {"url": "http://[::1]:9000/", "secret": "`+eventSecret+`", "retries": 5},
		"host": {"url": "http://localhost/x", "secret": "`+eventSecret+`", "timeoutSeconds": 30}
	}`, map[string]string{"EVENTS_SECRET": eventSecret})
	if err != nil {
		t.Fatal(err)
	}
	want := []events.Receiver{
		{Name: "host", URL: "http://localhost/x", Secret: eventSecret, Timeout: 30 * time.Second, Retries: DefaultEventRetries},
		{Name: "lo6", URL: "http://[::1]:9000/", Secret: eventSecret, Timeout: DefaultEventTimeout, Retries: 5},
		{Name: "local", URL: "http://127.0.0.1:9000/in", Secret: eventSecret, Types: []string{"server_down", "unlock_granted"}, Timeout: 10 * time.Second, Retries: 0},
		{Name: "ops", URL: "https://hooks.example.com/mcportal", Secret: eventSecret, Timeout: DefaultEventTimeout, Retries: DefaultEventRetries},
	}
	if diff := cmp.Diff(want, cfg.Events); diff != "" {
		t.Errorf("Events (-want +got):\n%s", diff)
	}
	for _, w := range cfg.Warnings {
		if strings.Contains(w, "events") {
			t.Errorf("unexpected warning %q", w)
		}
	}
}

// A receiver with a problem is off, never half on; the others keep working;
// nothing a warning says contains a URL or a secret.
func TestEventsInvalidReceiversAreOff(t *testing.T) {
	ok := `"ok": {"url": "https://hooks.example.com/ok", "secret": "` + eventSecret + `"}`
	for name, tc := range map[string]struct{ entry, warn string }{
		"plain http":          {`"bad": {"url": "http://hooks.example.com/x", "secret": "` + eventSecret + `"}`, "https"},
		"http lookalike host": {`"bad": {"url": "http://localhost.evil.example/x", "secret": "` + eventSecret + `"}`, "https"},
		"ftp":                 {`"bad": {"url": "ftp://hooks.example.com/x", "secret": "` + eventSecret + `"}`, "https"},
		"credentials":         {`"bad": {"url": "https://user:pw@hooks.example.com/x", "secret": "` + eventSecret + `"}`, "credentials"},
		"fragment":            {`"bad": {"url": "https://hooks.example.com/x#f", "secret": "` + eventSecret + `"}`, "fragment"},
		"no host":             {`"bad": {"url": "https:///x", "secret": "` + eventSecret + `"}`, "absolute URL"},
		"relative":            {`"bad": {"url": "/x", "secret": "` + eventSecret + `"}`, "absolute URL"},
		"missing url":         {`"bad": {"secret": "` + eventSecret + `"}`, `missing "url"`},
		"missing secret":      {`"bad": {"url": "https://hooks.example.com/x"}`, `missing "secret"`},
		"short secret":        {`"bad": {"url": "https://hooks.example.com/x", "secret": "short"}`, "at least"},
		"unset variable":      {`"bad": {"url": "https://hooks.example.com/x", "secret": "${NOPE}"}`, "NOPE"},
		"empty variable":      {`"bad": {"url": "https://hooks.example.com/x", "secret": "${EMPTYVAR}"}`, "empty"},
		"unknown type":        {`"bad": {"url": "https://hooks.example.com/x", "secret": "` + eventSecret + `", "events": ["server_down", "nope"]}`, "unknown event type"},
		"empty type list":     {`"bad": {"url": "https://hooks.example.com/x", "secret": "` + eventSecret + `", "events": []}`, "non-empty"},
		"timeout zero":        {`"bad": {"url": "https://hooks.example.com/x", "secret": "` + eventSecret + `", "timeoutSeconds": 0}`, "timeoutSeconds"},
		"timeout too long":    {`"bad": {"url": "https://hooks.example.com/x", "secret": "` + eventSecret + `", "timeoutSeconds": 31}`, "timeoutSeconds"},
		"timeout fraction":    {`"bad": {"url": "https://hooks.example.com/x", "secret": "` + eventSecret + `", "timeoutSeconds": 1.5}`, "timeoutSeconds"},
		"retries negative":    {`"bad": {"url": "https://hooks.example.com/x", "secret": "` + eventSecret + `", "retries": -1}`, "retries"},
		"retries too many":    {`"bad": {"url": "https://hooks.example.com/x", "secret": "` + eventSecret + `", "retries": 6}`, "retries"},
		"typo in a field":     {`"bad": {"url": "https://hooks.example.com/x", "secret": "` + eventSecret + `", "event": ["server_down"]}`, `unknown field "event"`},
		"not an object":       {`"bad": "https://hooks.example.com/x"`, "object"},
		"bad name":            {`"Bad Name": {"url": "https://hooks.example.com/x", "secret": "` + eventSecret + `"}`, "receiver name"},
	} {
		t.Run(name, func(t *testing.T) {
			cfg, err := parseEventsCfg(t, `{`+ok+`, `+tc.entry+`}`, map[string]string{"EMPTYVAR": ""})
			if err != nil {
				t.Fatalf("Parse() error = %v; one bad receiver must not break the file", err)
			}
			if len(cfg.Events) != 1 || cfg.Events[0].Name != "ok" {
				t.Errorf("receivers = %+v, want only \"ok\"", cfg.Events)
			}
			var found bool
			for _, w := range cfg.Warnings {
				if strings.Contains(w, "events") && strings.Contains(w, tc.warn) {
					found = true
				}
				for _, leak := range []string{eventSecret, "hooks.example.com", "user:pw", "evil.example"} {
					if strings.Contains(w, leak) {
						t.Errorf("warning %q contains %q", w, leak)
					}
				}
			}
			if !found {
				t.Errorf("warnings = %q, want one about events with %q", cfg.Warnings, tc.warn)
			}
		})
	}
}

func TestEventsObjectMustBeAnObject(t *testing.T) {
	for _, evs := range []string{`[]`, `"x"`, `5`, `true`} {
		if _, err := parseEventsCfg(t, evs, nil); !errors.Is(err, ErrInvalidConfig) {
			t.Errorf("events %s: error = %v, want ErrInvalidConfig", evs, err)
		}
	}
}

func TestEventsIsAKnownTopLevelField(t *testing.T) {
	cfg, err := parseEventsCfg(t, `{}`, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range cfg.Warnings {
		if strings.Contains(w, "ignored") {
			t.Errorf("warning %q: \"events\" is a known field", w)
		}
	}
}
