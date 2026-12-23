package main

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
)

const accessCmdConfig = `{
	"mcpServers": {
		"botshare": {"command": "x", "denyTools": ["admin_*"]},
		"esphome": {"command": "x"},
		"paperless": {"command": "x"},
		"smtp-wachinger": {"command": "x"}
	},
	"defaultRole": "default",
	"roles": {
		"default": {"servers": {"allow": ["botshare"]}},
		"helper": {"extends": "default", "servers": {"allow": ["esphome"], "deny": ["smtp-*"]},
			"tools": {"botshare": {"denyTools": ["delete_*"]}}},
		"broken": {"servers": {"allow": ["x-${bot.label.team}"]}}
	},
	"bots": {
		"hiwy": {"role": "helper", "servers": {"deny": ["esphome"]}, "tools": {"botshare": {"allowTools": ["read_*", "write_x"]}}},
		"gary": {"role": "helper"},
		"bad": {"role": "broken"},
		"old": {"servers": ["paperless", "botshare"]}
	}
}`

func accessConfigFile(t *testing.T, body string) string {
	t.Helper()
	return writeConfig(t, body)
}

func TestAccessCmd(t *testing.T) {
	path := accessConfigFile(t, accessCmdConfig)
	tests := map[string]struct {
		bot  string
		code int
		want string
	}{
		"role with deny of the role and of the bot entry": {"hiwy", 0, strings.Join([]string{
			"bot hiwy role helper",
			"allow  botshare",
			"deny   esphome         deny esphome (bot entry)",
			"deny   paperless       not in allow (role helper)",
			"deny   smtp-wachinger  deny smtp-* (role helper)",
			"tools  botshare        deny admin_* (server)",
			"tools  botshare        deny delete_* (role helper)",
			"tools  botshare        allow read_*, write_x (bot entry)",
			""}, "\n")},
		"role of the parent and own": {"gary", 0, strings.Join([]string{
			"bot gary role helper",
			"allow  botshare",
			"allow  esphome",
			"deny   paperless       not in allow (role helper)",
			"deny   smtp-wachinger  deny smtp-* (role helper)",
			"tools  botshare        deny admin_* (server)",
			"tools  botshare        deny delete_* (role helper)",
			""}, "\n")},
		"no entry takes the defaultRole": {"nobody", 0, strings.Join([]string{
			"bot nobody role default",
			"allow  botshare",
			"deny   esphome         not in allow (role default)",
			"deny   paperless       not in allow (role default)",
			"deny   smtp-wachinger  not in allow (role default)",
			"tools  botshare        deny admin_* (server)",
			""}, "\n")},
		"legacy list": {"old", 0, strings.Join([]string{
			"bot old role - (list of servers in the bot entry)",
			"allow  botshare",
			"deny   esphome         not in the list (bot entry)",
			"allow  paperless",
			"deny   smtp-wachinger  not in the list (bot entry)",
			"tools  botshare        deny admin_* (server)",
			""}, "\n")},
		"broken role":      {"bad", 1, "bot bad error: role \"broken\" is not usable: \"servers.allow\" has a pattern that is not a server name, \"prefix*\", \"*\" or a ${bot.name} / ${bot.role} placeholder\n"},
		"invalid bot name": {"No*", 1, "bot No* error: the bot name is not valid\n"},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			code, out, errOut := runCLI(t, "access", "--bot", tc.bot, "--config", path)
			if code != tc.code {
				t.Errorf("exit code = %d, want %d (stderr %q)", code, tc.code, errOut)
			}
			if diff := cmp.Diff(tc.want, out); diff != "" {
				t.Errorf("output (-want +got):\n%s", diff)
			}
		})
	}
}

func TestAccessCmdWithoutDefaultRole(t *testing.T) {
	path := accessConfigFile(t, `{"mcpServers": {"a": {"command": "x"}, "b": {"command": "x"}}, "roles": {"r": {"servers": {"allow": ["a"]}}}}`)
	code, out, _ := runCLI(t, "access", "--bot", "nobody", "--config", path)
	want := "bot nobody role - (no entry: all servers allowed)\nallow  a\nallow  b\n"
	if code != 0 || out != want {
		t.Errorf("access = %d, %q; want 0, %q", code, out, want)
	}
}

// A defaultRole that names no usable role gives no servers (and says why).
func TestAccessCmdDefaultRoleMissing(t *testing.T) {
	path := accessConfigFile(t, `{"mcpServers": {"a": {"command": "x"}}, "defaultRole": "gone"}`)
	code, out, _ := runCLI(t, "access", "--bot", "nobody", "--config", path)
	if code != 1 || out != "bot nobody error: role \"gone\" does not exist\n" {
		t.Errorf("access = %d, %q", code, out)
	}
}

func TestAccessCmdUsage(t *testing.T) {
	path := accessConfigFile(t, accessCmdConfig)
	for name, args := range map[string][]string{
		"no bot":       {"access", "--config", path},
		"empty bot":    {"access", "--bot", "", "--config", path},
		"extra arg":    {"access", "--bot", "gary", "--config", path, "more"},
		"unknown flag": {"access", "--bot", "gary", "--nope"},
	} {
		t.Run(name, func(t *testing.T) {
			code, out, errOut := runCLI(t, args...)
			if code != 2 || out != "" {
				t.Errorf("access %v = %d, stdout %q; want 2 and no output", args, code, out)
			}
			if !strings.Contains(errOut, "usage: mcportal access --bot NAME") && name != "unknown flag" {
				t.Errorf("stderr = %q, want the usage", errOut)
			}
		})
	}
}

func TestAccessCmdUnusableConfig(t *testing.T) {
	for name, path := range map[string]string{
		"missing file": filepath.Join(t.TempDir(), "none.json"),
		"invalid":      accessConfigFile(t, `{"mcpServers": {"a": {"command": "x"}}, "roles": []}`),
	} {
		t.Run(name, func(t *testing.T) {
			code, out, errOut := runCLI(t, "access", "--bot", "gary", "--config", path)
			if code != 1 || out != "" || !strings.HasPrefix(errOut, "config: ") {
				t.Errorf("access = %d, %q, %q; want 1 with a config message on stderr", code, out, errOut)
			}
		})
	}
}

// validate adds three notes about roles that are valid but often not meant.
func TestValidateAdvisesAboutRoles(t *testing.T) {
	path := accessConfigFile(t, `{"mcpServers": {"a": {"command": "x"}}, "roles": {"all": {"servers": {"allow": ["*"]}}, "idle": {"servers": {"allow": ["a"]}}, "parent": {}, "kid": {"extends": "parent"}},
		"bots": {"x": {"role": "all"}, "y": {"role": "kid"}}}`)
	code, out, _ := runCLI(t, "validate", "--config", path)
	if code != 0 {
		t.Errorf("validate = %d, want 0", code)
	}
	for _, want := range []string{
		"warning defaultRole is not set although roles exist: bots without an entry are not restricted\n",
		"warning roles.all: role all allows every server, including ones added later\n",
		"warning roles.idle: no bot uses this role\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("validate output does not contain %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "roles.parent") || strings.Contains(out, "roles.kid") {
		t.Errorf("a role that a bot uses, or its parent, is used:\n%s", out)
	}
	// With a defaultRole and no wildcard there is nothing to say.
	path = accessConfigFile(t, `{"mcpServers": {"a": {"command": "x"}}, "defaultRole": "r", "roles": {"r": {"servers": {"allow": ["a"]}}}}`)
	if code, out, _ = runCLI(t, "validate", "--config", path); code != 0 || !strings.Contains(out, "1 servers, 0 warnings") {
		t.Errorf("validate = %d, %q; want no warning", code, out)
	}
}
