package config

import (
	"errors"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
)

func parseProvisionCfg(t *testing.T, prov string) (*Config, error) {
	t.Helper()
	js := `{"mcpServers": {"a": {"command": "x"}}`
	if prov != "" {
		js += `, "provision": ` + prov
	}
	return Parse([]byte(js+`}`), env(nil))
}

func TestProvisionAbsent(t *testing.T) {
	for _, prov := range []string{"", "{}", `{"bots": {}}`} {
		cfg, err := parseProvisionCfg(t, prov)
		if err != nil || len(cfg.Provision) != 0 || len(cfg.Warnings) != 0 {
			t.Errorf("provision %q: Provision = %v, warnings = %v, err = %v, want nothing", prov, cfg.Provision, cfg.Warnings, err)
		}
	}
}

func TestProvisionBots(t *testing.T) {
	tests := []struct {
		name         string
		provision    string
		want         []ProvisionBot
		wantWarnings []string // substrings, one per warning
	}{
		{
			name:      "two bots, sorted by name",
			provision: `{"bots": {"zed": {"tokenFile": "/run/secrets/zed"}, "alpha": {"tokenFile": "/run/secrets/alpha"}}}`,
			want:      []ProvisionBot{{Name: "alpha", TokenFile: "/run/secrets/alpha"}, {Name: "zed", TokenFile: "/run/secrets/zed"}},
		},
		{
			name:         "invalid bot name is skipped",
			provision:    `{"bots": {"Bad Name": {"tokenFile": "/x"}, "ok": {"tokenFile": "/y"}}}`,
			want:         []ProvisionBot{{Name: "ok", TokenFile: "/y"}},
			wantWarnings: []string{`provision.bots: "Bad Name" is not a valid bot name`},
		},
		{
			name:         "unknown field puts the entry out",
			provision:    `{"bots": {"a": {"tokenFile": "/x", "token": "mcp_literal"}}}`,
			wantWarnings: []string{`provision.bots.a: unknown field "token"; it is not provisioned`},
		},
		{
			name:         "missing tokenFile",
			provision:    `{"bots": {"a": {}}}`,
			wantWarnings: []string{`provision.bots.a: missing "tokenFile"`},
		},
		{
			name:         "tokenFile is not a string",
			provision:    `{"bots": {"a": {"tokenFile": 5}}}`,
			wantWarnings: []string{`provision.bots.a: "tokenFile" must be a string`},
		},
		{
			name:         "empty tokenFile",
			provision:    `{"bots": {"a": {"tokenFile": "  "}}}`,
			wantWarnings: []string{`provision.bots.a: "tokenFile" is empty`},
		},
		{
			name:         "entry is not an object",
			provision:    `{"bots": {"a": "/x"}}`,
			wantWarnings: []string{`provision.bots.a: the entry must be an object`},
		},
		{
			name:         "unknown field of provision",
			provision:    `{"operator": {}, "bots": {"a": {"tokenFile": "/x"}}}`,
			want:         []ProvisionBot{{Name: "a", TokenFile: "/x"}},
			wantWarnings: []string{`provision: field "operator" is ignored`},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, err := parseProvisionCfg(t, tt.provision)
			if err != nil {
				t.Fatalf("Parse() error = %v", err)
			}
			if diff := cmp.Diff(tt.want, cfg.Provision); diff != "" {
				t.Errorf("Provision mismatch (-want +got):\n%s", diff)
			}
			if len(cfg.Warnings) != len(tt.wantWarnings) {
				t.Fatalf("warnings = %q, want %d containing %q", cfg.Warnings, len(tt.wantWarnings), tt.wantWarnings)
			}
			for i, want := range tt.wantWarnings {
				if !strings.Contains(cfg.Warnings[i], want) {
					t.Errorf("warning %d = %q, want it to contain %q", i, cfg.Warnings[i], want)
				}
			}
		})
	}
}

func TestProvisionWrongShapeInvalidatesTheFile(t *testing.T) {
	for _, prov := range []string{`[]`, `"x"`, `{"bots": []}`, `{"bots": "x"}`} {
		if _, err := parseProvisionCfg(t, prov); !errors.Is(err, ErrInvalidConfig) {
			t.Errorf("provision %s: error = %v, want ErrInvalidConfig", prov, err)
		}
	}
}
