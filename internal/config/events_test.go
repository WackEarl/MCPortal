package config

import (
	"errors"
	"slices"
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
		"plain http":                   {`"bad": {"url": "http://hooks.example.com/x", "secret": "` + eventSecret + `"}`, "https"},
		"http lookalike host":          {`"bad": {"url": "http://localhost.evil.example/x", "secret": "` + eventSecret + `"}`, "https"},
		"ftp":                          {`"bad": {"url": "ftp://hooks.example.com/x", "secret": "` + eventSecret + `"}`, "https"},
		"credentials":                  {`"bad": {"url": "https://user:pw@hooks.example.com/x", "secret": "` + eventSecret + `"}`, "credentials"},
		"fragment":                     {`"bad": {"url": "https://hooks.example.com/x#f", "secret": "` + eventSecret + `"}`, "fragment"},
		"no host":                      {`"bad": {"url": "https:///x", "secret": "` + eventSecret + `"}`, "absolute URL"},
		"relative":                     {`"bad": {"url": "/x", "secret": "` + eventSecret + `"}`, "absolute URL"},
		"missing url":                  {`"bad": {"secret": "` + eventSecret + `"}`, `missing "url"`},
		"missing secret":               {`"bad": {"url": "https://hooks.example.com/x"}`, `missing "secret"`},
		"short secret":                 {`"bad": {"url": "https://hooks.example.com/x", "secret": "short"}`, "at least"},
		"unset variable":               {`"bad": {"url": "https://hooks.example.com/x", "secret": "${NOPE}"}`, "NOPE"},
		"empty variable":               {`"bad": {"url": "https://hooks.example.com/x", "secret": "${EMPTYVAR}"}`, "empty"},
		"bots empty list":              {`"bad": {"url": "https://hooks.example.com/x", "secret": "` + eventSecret + `", "bots": []}`, `"bots" must be a non-empty list`},
		"bots not a list":              {`"bad": {"url": "https://hooks.example.com/x", "secret": "` + eventSecret + `", "bots": "alpha"}`, `"bots" must be a non-empty list`},
		"bots null":                    {`"bad": {"url": "https://hooks.example.com/x", "secret": "` + eventSecret + `", "bots": null}`, `"bots" must be a non-empty list`},
		"bots number":                  {`"bad": {"url": "https://hooks.example.com/x", "secret": "` + eventSecret + `", "bots": [1]}`, `"bots" must be a non-empty list`},
		"bots empty name":              {`"bad": {"url": "https://hooks.example.com/x", "secret": "` + eventSecret + `", "bots": ["alpha", ""]}`, `"bots" has an empty or invalid name`},
		"bots bad name":                {`"bad": {"url": "https://hooks.example.com/x", "secret": "` + eventSecret + `", "bots": ["Alpha"]}`, `"bots" has an empty or invalid name`},
		"bots name with dot":           {`"bad": {"url": "https://hooks.example.com/x", "secret": "` + eventSecret + `", "bots": ["a.b"]}`, `"bots" has an empty or invalid name`},
		"bots name too long":           {`"bad": {"url": "https://hooks.example.com/x", "secret": "` + eventSecret + `", "bots": ["` + strings.Repeat("a", 65) + `"]}`, `"bots" has an empty or invalid name`},
		"bots duplicate":               {`"bad": {"url": "https://hooks.example.com/x", "secret": "` + eventSecret + `", "bots": ["alpha", "beta", "alpha"]}`, `"bots" must not list a name twice`},
		"bots with server events only": {`"bad": {"url": "https://hooks.example.com/x", "secret": "` + eventSecret + `", "bots": ["alpha"], "events": ["server_down", "server_up"]}`, "can never match"},
		"servers empty list":           {`"bad": {"url": "https://hooks.example.com/x", "secret": "` + eventSecret + `", "servers": []}`, `"servers" must be a non-empty list`},
		"servers not a list":           {`"bad": {"url": "https://hooks.example.com/x", "secret": "` + eventSecret + `", "servers": "a"}`, `"servers" must be a non-empty list`},
		"servers empty name":           {`"bad": {"url": "https://hooks.example.com/x", "secret": "` + eventSecret + `", "servers": [""]}`, `"servers" has an empty or invalid name`},
		"servers bad name":             {`"bad": {"url": "https://hooks.example.com/x", "secret": "` + eventSecret + `", "servers": ["a b"]}`, `"servers" has an empty or invalid name`},
		"servers duplicate":            {`"bad": {"url": "https://hooks.example.com/x", "secret": "` + eventSecret + `", "servers": ["a", "a"]}`, `"servers" must not list a name twice`},
		"typo bot":                     {`"bad": {"url": "https://hooks.example.com/x", "secret": "` + eventSecret + `", "bot": ["alpha"]}`, `unknown field "bot"`},
		"unknown type":                 {`"bad": {"url": "https://hooks.example.com/x", "secret": "` + eventSecret + `", "events": ["server_down", "nope"]}`, "unknown event type"},
		"empty type list":              {`"bad": {"url": "https://hooks.example.com/x", "secret": "` + eventSecret + `", "events": []}`, "non-empty"},
		"timeout zero":                 {`"bad": {"url": "https://hooks.example.com/x", "secret": "` + eventSecret + `", "timeoutSeconds": 0}`, "timeoutSeconds"},
		"timeout too long":             {`"bad": {"url": "https://hooks.example.com/x", "secret": "` + eventSecret + `", "timeoutSeconds": 31}`, "timeoutSeconds"},
		"timeout fraction":             {`"bad": {"url": "https://hooks.example.com/x", "secret": "` + eventSecret + `", "timeoutSeconds": 1.5}`, "timeoutSeconds"},
		"retries negative":             {`"bad": {"url": "https://hooks.example.com/x", "secret": "` + eventSecret + `", "retries": -1}`, "retries"},
		"retries too many":             {`"bad": {"url": "https://hooks.example.com/x", "secret": "` + eventSecret + `", "retries": 6}`, "retries"},
		"typo in a field":              {`"bad": {"url": "https://hooks.example.com/x", "secret": "` + eventSecret + `", "event": ["server_down"]}`, `unknown field "event"`},
		"not an object":                {`"bad": "https://hooks.example.com/x"`, "object"},
		"bad name":                     {`"Bad Name": {"url": "https://hooks.example.com/x", "secret": "` + eventSecret + `"}`, "receiver name"},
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

func TestEventFilters(t *testing.T) {
	const entry = `"url": "https://hooks.example.com/bot", "secret": "` + eventSecret + `"`
	for name, tc := range map[string]struct {
		extra string
		bots  []string
		srvs  []string
		types []string
	}{
		"bots":                   {`"bots": ["beta", "alpha"]`, []string{"alpha", "beta"}, nil, nil},
		"servers":                {`"servers": ["a"]`, nil, []string{"a"}, nil},
		"server name with dot":   {`"servers": ["my.server_1-x"]`, nil, []string{"my.server_1-x"}, nil},
		"both":                   {`"bots": ["alpha"], "servers": ["a"]`, []string{"alpha"}, []string{"a"}, nil},
		"bots with unlock types": {`"bots": ["alpha"], "events": ["unlock_granted", "server_down"]`, []string{"alpha"}, nil, []string{"server_down", "unlock_granted"}},
		"servers with all types": {`"servers": ["a"], "events": ["server_down", "server_up"]`, nil, []string{"a"}, []string{"server_down", "server_up"}},
	} {
		t.Run(name, func(t *testing.T) {
			cfg, err := parseEventsCfg(t, `{"bot": {`+entry+`, `+tc.extra+`}}`, nil)
			if err != nil {
				t.Fatal(err)
			}
			if len(cfg.Events) != 1 {
				t.Fatalf("receivers = %+v, warnings = %q, want one receiver", cfg.Events, cfg.Warnings)
			}
			got := cfg.Events[0]
			if !slices.Equal(got.Bots, tc.bots) || !slices.Equal(got.Servers, tc.srvs) || !slices.Equal(got.Types, tc.types) {
				t.Errorf("filters = bots %v, servers %v, types %v; want %v, %v, %v", got.Bots, got.Servers, got.Types, tc.bots, tc.srvs, tc.types)
			}
			for _, w := range cfg.Warnings {
				if strings.Contains(w, "events") && !strings.Contains(w, "does not exist") { // the file only defines server "a"
					t.Errorf("unexpected warning %q", w)
				}
			}
		})
	}
}

// A filter on a server the file does not define keeps the receiver on, but
// warns, because a typo would otherwise silently match nothing. The warning
// names the server, never the URL or the secret.
func TestEventFilterUnknownServerWarns(t *testing.T) {
	cfg, err := parseEventsCfg(t, `{"bot": {"url": "https://hooks.example.com/bot", "secret": "`+eventSecret+`", "servers": ["a", "mial"]}}`, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Events) != 1 {
		t.Fatalf("receivers = %+v, want the receiver to stay on", cfg.Events)
	}
	var found bool
	for _, w := range cfg.Warnings {
		if strings.Contains(w, `events.bot: server "mial" does not exist`) {
			found = true
		}
		if strings.Contains(w, `"a" does not exist`) {
			t.Errorf("warning %q is about a server that exists", w)
		}
		for _, leak := range []string{eventSecret, "hooks.example.com"} {
			if strings.Contains(w, leak) {
				t.Errorf("warning %q contains %q", w, leak)
			}
		}
	}
	if !found {
		t.Errorf("warnings = %q, want one about the unknown server mial", cfg.Warnings)
	}
}
