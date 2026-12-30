package main

import (
	"bytes"
	"os"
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

// accessVars runs the command on a config whose DIR is the secret directory,
// which holds the given files.
func accessVars(t *testing.T, cfg, bot string, files map[string]string) (int, string, string) {
	t.Helper()
	dir := t.TempDir()
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	path := accessConfigFile(t, strings.ReplaceAll(cfg, "DIR", dir))
	var out, errOut bytes.Buffer
	code := run(t.Context(), []string{"access", "--bot", bot, "--config", path}, strings.NewReader(""), &out, &errOut, envOf(map[string]string{"MCPORTAL_SECRETS_DIR": dir}))
	return code, strings.ReplaceAll(out.String(), dir, "DIR"), errOut.String()
}

// hermes resolves to what gary and cody resolve to, but may not use the server.
const accessInstanceConfig = `{
	"mcpServers": {
		"plain": {"command": "x"},
		"vikunja": {"url": "http://UPSTREAM/mcp?team=${bot.label.team}", "denyTools": ["admin_*"],
			"headers": {"Authorization": "Bearer ${file:DIR/svc-${bot.name}.token}"}}
	},
	"roles": {
		"dev": {"servers": {"allow": ["plain", "vikunja"]}, "labels": {"team": "LABEL"}},
		"other": {"servers": {"allow": ["plain"]}, "labels": {"team": "LABEL"}}
	},
	"bots": {
		"gary": {"role": "dev"},
		"cody": {"role": "dev"},
		"amy": {"role": "dev"},
		"hiwy": {"role": "dev", "labels": {"team": "labelb"}},
		"hermes": {"role": "other"},
		"old": {"servers": ["vikunja"]}
	}
}`

func TestAccessCmdInstance(t *testing.T) {
	cfg := strings.ReplaceAll(accessInstanceConfig, "LABEL", "labela")
	same := func(bots ...string) map[string]string {
		files := map[string]string{}
		for _, b := range bots {
			files["svc-"+b+".token"] = "TOKENVALUE"
		}
		return files
	}
	servers := "allow  plain\nallow  vikunja\n"
	tools := "tools  vikunja  deny admin_* (server)\n"
	missing := "headers.Authorization: file secret \"DIR/svc-gary.token\": the file does not exist"
	tests := map[string]struct {
		bot   string
		files map[string]string
		code  int
		want  string
	}{
		"shared with, sorted, without a bot that has no access": {"gary", same("gary", "cody", "amy", "hiwy", "hermes"), 0,
			"bot gary role dev\n" + servers + "instance vikunja  ok shared with: amy, cody\n" + tools},
		"other label: ok, not shared": {"hiwy", same("gary", "cody", "amy", "hiwy", "hermes"), 0,
			"bot hiwy role dev\n" + servers + "instance vikunja  ok\n" + tools},
		"other file content: not shared": {"gary", map[string]string{"svc-gary.token": "TOKENVALUE", "svc-cody.token": "TOKENVALUE2", "svc-amy.token": "TOKENVALUE3"}, 0,
			"bot gary role dev\n" + servers + "instance vikunja  ok\n" + tools},
		"the error of another bot does not count": {"gary", same("gary", "amy"), 0,
			"bot gary role dev\n" + servers + "instance vikunja  ok shared with: amy\n" + tools},
		"missing file: error, the rest is shown": {"gary", same("cody", "amy"), 1,
			"bot gary role dev\n" + servers + "instance vikunja  error " + missing + "\n" + tools},
		"no line for a server without variables or access": {"hermes", same("hermes"), 0,
			"bot hermes role other\nallow  plain\ndeny   vikunja  not in allow (role other)\n"},
		"legacy entry has no labels": {"old", same("old"), 1,
			"bot old role - (list of servers in the bot entry)\ndeny   plain    not in the list (bot entry)\nallow  vikunja\n" +
				"instance vikunja  error url: the bot has no label \"team\" and the reference has no default\n" + tools},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			code, out, errOut := accessVars(t, cfg, tc.bot, tc.files)
			if code != tc.code {
				t.Errorf("exit code = %d, want %d (stderr %q)", code, tc.code, errOut)
			}
			if diff := cmp.Diff(tc.want, out); diff != "" {
				t.Errorf("output (-want +got):\n%s", diff)
			}
			for _, secret := range []string{"TOKENVALUE", "UPSTREAM", "labela", "labelb"} {
				if strings.Contains(out+errOut, secret) {
					t.Errorf("the output has %q:\n%s%s", secret, out, errOut)
				}
			}
		})
	}
}

// A bot without an entry and without a defaultRole may use every server.
func TestAccessCmdInstanceWithoutEntry(t *testing.T) {
	code, out, _ := accessVars(t, `{"mcpServers": {"v": {"url": "http://u/mcp?team=${bot.label.team:-none}"}}, "bots": {"old": {"servers": ["v"]}}}`, "nobody", nil)
	want := "bot nobody role - (no entry: all servers allowed)\nallow  v\ninstance v  ok shared with: old\n"
	if code != 0 || out != want {
		t.Errorf("access = %d, %q; want 0, %q", code, out, want)
	}
}

// A template that is out of service (here: a field written twice) is no "ok",
// and its line has no value of the config or of the secret file.
func TestAccessCmdInstanceOutOfService(t *testing.T) {
	code, out, errOut := accessVars(t, `{"mcpServers": {"v": {"url": "http://UPSTREAM/mcp?n=${bot.name}", "idleMinutes": 1, "idleMinutes": 2,
		"headers": {"Authorization": "Bearer ${file:DIR/svc-${bot.name}.token}"}}}}`, "gary", map[string]string{"svc-gary.token": "TOKENVALUE"})
	if code != 1 || !strings.Contains(out, "\ninstance v  error ") || !strings.Contains(out, "idleMinutes") {
		t.Errorf("access = %d, %q; want 1 and the error of the server", code, out)
	}
	for _, secret := range []string{"TOKENVALUE", "UPSTREAM"} {
		if strings.Contains(out+errOut, secret) {
			t.Errorf("the output has %q:\n%s%s", secret, out, errOut)
		}
	}
}

// A template whose own check fails, or is not reached, is out of service too. A
// server without bot variables gets no line, also with an error.
func TestAccessCmdInstanceBrokenTemplate(t *testing.T) {
	const header = `"headers": {"Authorization": "Bearer ${file:DIR/svc-gary.token}"}`
	tests := map[string]struct {
		server string
		want   string // part of the error, "" for no line
	}{
		"variable not set":        {`"url": "http://UPSTREAM/${MCPORTAL_TEST_UNSET}?n=${bot.name}", ` + header, "MCPORTAL_TEST_UNSET"},
		"unknown reference":       {`"url": "http://UPSTREAM/mcp?n=${bot.foo}", ` + header, "url"},
		"reference in the host":   {`"url": "http://${bot.name}.UPSTREAM/mcp", ` + header, "after the host"},
		"wake":                    {`"url": "http://UPSTREAM/mcp?n=${bot.name}", "wake": {"container": "x"}, ` + header, "wake"},
		"idleMinutes":             {`"url": "http://UPSTREAM/mcp?n=${bot.name}", "idleMinutes": "x", ` + header, "idleMinutes"},
		"reference in a header":   {`"url": "http://UPSTREAM/mcp", "idleMinutes": "x", "headers": {"X-Bot": "${bot.name}"}`, "idleMinutes"},
		"error without variables": {`"url": "http://UPSTREAM/mcp", "idleMinutes": "x", ` + header, ""},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			code, out, errOut := accessVars(t, `{"mcpServers": {"v": {`+tc.server+`}}}`, "gary", map[string]string{"svc-gary.token": "TOKENVALUE"})
			head := "bot gary role - (no entry: all servers allowed)\nallow  v\n"
			line, ok := strings.CutPrefix(out, head)
			switch {
			case !ok:
				t.Errorf("output = %q, want it to start with %q", out, head)
			case tc.want == "":
				if code != 0 || line != "" {
					t.Errorf("access = %d, %q; want 0 and no instance line", code, line)
				}
			case code != 1 || !strings.HasPrefix(line, "instance v  error ") || !strings.Contains(line, tc.want):
				t.Errorf("access = %d, %q; want 1 and an error with %q", code, line, tc.want)
			}
			for _, secret := range []string{"TOKENVALUE", "UPSTREAM"} {
				if strings.Contains(out+errOut, secret) {
					t.Errorf("the output has %q:\n%s%s", secret, out, errOut)
				}
			}
		})
	}
}
