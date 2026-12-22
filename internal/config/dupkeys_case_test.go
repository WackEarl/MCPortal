package config

import (
	"testing"
)

// encoding/json matches the key of a struct field without regard to case, so
// {"maxMinutes": 5, "MAXMINUTES": 240} sets the same field twice and the last
// one wins without a word. In the objects that are decoded into a struct
// ("unlock" and "wake" of a server) two keys that differ only in case are a
// duplicate (N-A).
func TestFindDuplicateKeysFoldsInStructObjects(t *testing.T) {
	for _, tc := range []struct {
		name, in, want string
	}{
		{"maxMinutes", `{"mcpServers":{"s":{"command":"x","unlock":{"maxMinutes":5,"MAXMINUTES":240}}}}`, `key "MAXMINUTES" is listed twice in "unlock"`},
		{"tools", `{"mcpServers":{"s":{"unlock":{"Tools":[],"tools":["rm"]}}}}`, `key "tools" is listed twice in "unlock"`},
		{"lockUnlessReadOnly", `{"mcpServers":{"s":{"unlock":{"lockUnlessReadOnly":true,"LOCKUNLESSREADONLY":false}}}}`, `key "LOCKUNLESSREADONLY" is listed twice in "unlock"`},
		{"long s", `{"mcpServers":{"s":{"unlock":{"tools":[],"tool\u017f":["rm"]}}}}`, "key \"tool\u017f\" is listed twice in \"unlock\""},
		{"wake", `{"mcpServers":{"s":{"wake":{"containers":["a"],"Containers":["b"]}}}}`, `key "Containers" is listed twice in "wake"`},
		{"wake idleMinutes", `{"mcpServers":{"s":{"wake":{"containers":["a"],"idleMinutes":1,"IDLEMINUTES":9}}}}`, `key "IDLEMINUTES" is listed twice in "wake"`},
	} {
		got := findDuplicateKeys([]byte(tc.in))
		if got.outside != "" || got.inServer["s"] != tc.want {
			t.Errorf("%s: outside %q, inServer[s] %q, want %q", tc.name, got.outside, got.inServer["s"], tc.want)
		}
	}
}

// The same keys in a map are different keys: Go reads env, headers, the names
// under mcpServers, the tool names of rateLimit and the fields of a server
// exactly. Folding there would refuse configs that work (http_proxy next to
// HTTP_PROXY is common).
func TestFindDuplicateKeysKeepsMapKeysExact(t *testing.T) {
	for name, in := range map[string]string{
		"env":              `{"mcpServers":{"s":{"env":{"http_proxy":"a","HTTP_PROXY":"a"}}}}`,
		"headers":          `{"mcpServers":{"s":{"headers":{"x":"1","X":"2"}}}}`,
		"rateLimit":        `{"mcpServers":{"s":{"rateLimit":{"Send":{"calls":1},"send":{"calls":1}}}}}`,
		"server names":     `{"mcpServers":{"S":{},"s":{}}}`,
		"unlock rule keys": `{"mcpServers":{"s":{"unlock":{"rules":[{"tools":["a"],"Tools":["b"]}]}}}}`,
		"event headers":    `{"events":{"r":{"headers":{"x":"1","X":"2"}}}}`,
		"top level":        `{"hub":1,"HUB":2}`,
		"provision":        `{"provision":{"bots":{"a":{"path":"x","PATH":"y"}}}}`,
	} {
		got := findDuplicateKeys([]byte(in))
		if got.outside != "" || len(got.inServer) != 0 || len(got.inBot) != 0 || len(got.inReceiver) != 0 {
			t.Errorf("%s: found %+v, want no duplicate (the keys differ in case only)", name, got)
		}
	}
}

func TestFoldKeyIsTheFoldOfEncodingJSON(t *testing.T) {
	for _, pair := range [][2]string{{"maxMinutes", "MAXMINUTES"}, {"tools", "tool\u017f"}, {"unloc\u212a", "UNLOCK"}, {"a", "A"}} {
		if foldKey(pair[0]) != foldKey(pair[1]) {
			t.Errorf("foldKey(%+q) != foldKey(%+q)", pair[0], pair[1])
		}
	}
	if foldKey("tools") == foldKey("tool") || foldKey("a_b") == foldKey("ab") {
		t.Error("foldKey merges names that differ in more than case")
	}
}

// Acceptance (c): a key listed twice in unlock with different case puts that
// server out of service, and nothing that works before is refused.
func TestCaseDuplicateInUnlockPutsTheServerOutOfService(t *testing.T) {
	cfg, err := Parse([]byte(`{"mcpServers":{"s":{"command":"x","unlock":{"maxMinutes":5,"MAXMINUTES":240}},"ok":{"command":"x"}}}`), env(nil))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := cfg.Servers["s"].Error, `key "MAXMINUTES" is listed twice in "unlock"`; got != want {
		t.Errorf("s.Error = %q, want %q", got, want)
	}
	if cfg.Servers["ok"].Error != "" {
		t.Errorf("the other server: %q", cfg.Servers["ok"].Error)
	}
	cfg, err = Parse([]byte(`{"mcpServers":{"s":{"command":"x","unlock":{"Tools":[],"tools":["rm"]}}}}`), env(nil))
	if err != nil || cfg.Servers["s"].Error == "" {
		t.Errorf("Tools/tools in unlock: err %v, error %q, want a config error", err, cfg.Servers["s"].Error)
	}
}

// The counter-probe of the decision on #402: configs whose keys differ in case
// only in maps stay valid.
func TestKeysThatDifferInCaseInMapsStayValid(t *testing.T) {
	in := `{"mcpServers":{"S":{"command":"x","env":{"http_proxy":"a","HTTP_PROXY":"b"},"rateLimit":{"Send":{"calls":1,"perMinutes":1},"send":{"calls":2,"perMinutes":1}}},"s":{"command":"x"}}}`
	cfg, err := Parse([]byte(in), env(nil))
	if err != nil {
		t.Fatalf("Parse() = %v", err)
	}
	for _, n := range []string{"S", "s"} {
		if cfg.Servers[n] == nil || cfg.Servers[n].Error != "" {
			t.Errorf("server %s: %+v", n, cfg.Servers[n])
		}
	}
	if s := cfg.Servers["S"]; s.Env["http_proxy"] != "a" || s.Env["HTTP_PROXY"] != "b" || len(s.RateLimits) != 2 {
		t.Errorf("S: env %v, rate limits %v", s.Env, s.RateLimits)
	}
}
