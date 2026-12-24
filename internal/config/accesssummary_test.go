package config

import (
	"strings"
	"testing"
)

const summaryRoles = `"roles": {"dev": {"servers": {"allow": ["a", "b", "botshare"]}, "labels": {"team": "red"}},
	"ops": {"servers": {"allow": ["a", "botshare"]}}}`

func summaryOf(t *testing.T, fields, bot string) AccessSummary {
	t.Helper()
	cfg := parseRoleAccess(t, fields)
	return cfg.Access.Summary(bot, cfg.Names())
}

func TestSummaryStates(t *testing.T) {
	bots := `"bots": {"gary": {"role": "dev"}, "old": {"servers": ["a"]}, "broken": {"role": "nope"}}`
	cfg := parseRoleAccess(t, summaryRoles+", "+bots)
	for bot, want := range map[string]struct {
		state, role string
		servers     int
	}{
		"gary":   {AccessOK, "dev", 3},
		"old":    {AccessLegacy, "", 1},
		"broken": {AccessError, "", 0},
	} {
		s := cfg.Access.Summary(bot, cfg.Names())
		if s.State != want.state || s.Role != want.role || len(s.Servers) != want.servers {
			t.Errorf("Summary(%s) = %+v, want state %s role %q and %d servers", bot, s, want.state, want.role, want.servers)
		}
	}
	// No entry and no defaultRole: unrestricted, all servers.
	if s := cfg.Access.Summary("stranger", cfg.Names()); s.State != AccessUnrestricted || len(s.Servers) != len(roleTestServers) {
		t.Errorf("Summary(stranger) = %+v, want unrestricted with every server", s)
	}
	// The text of the error is never part of it.
	canon, _ := cfg.Access.Summary("broken", cfg.Names()).Encode()
	if strings.Contains(canon, "does not exist") {
		t.Errorf("summary %s holds the text of the error", canon)
	}
}

func TestSummaryDiffNamesWhatChanged(t *testing.T) {
	before := summaryOf(t, summaryRoles+`, "bots": {"gary": {"role": "dev", "tools": {"botshare": {"allowTools": ["read_*"]}}}}`, "gary")
	for name, tc := range map[string]struct {
		fields, want string
	}{
		"role": {summaryRoles + `, "bots": {"gary": {"role": "ops"}}`,
			"role dev -> ops; servers -b; tool filters changed: botshare; labels changed: team"},
		"label value": {strings.Replace(summaryRoles, "red", "blue", 1) + `, "bots": {"gary": {"role": "dev", "tools": {"botshare": {"allowTools": ["read_*"]}}}}`,
			"labels changed: team"},
	} {
		after := summaryOf(t, tc.fields, "gary")
		if got := after.Diff(before); got != tc.want {
			t.Errorf("%s: Diff() = %q, want %q", name, got, tc.want)
		}
	}
}

func TestSummaryToolFilterAndLabelChanges(t *testing.T) {
	base := `"roles": {"dev": {"servers": {"allow": ["a", "botshare"]}, "labels": {"team": "red"}}}, "bots": {"gary": {"role": "dev", "tools": {"botshare": {"allowTools": ["read_*"]}}}}`
	before := summaryOf(t, base, "gary")
	filter := strings.Replace(base, "read_*", "write_*", 1)
	if got := summaryOf(t, filter, "gary").Diff(before); got != "tool filters changed: botshare" {
		t.Errorf("Diff(tool filter) = %q", got)
	}
	value := strings.Replace(base, "red", "secret-blue", 1)
	after := summaryOf(t, value, "gary")
	got := after.Diff(before)
	if got != "labels changed: team" {
		t.Errorf("Diff(label value) = %q, want only the key", got)
	}
	canon, _ := after.Encode()
	if strings.Contains(got+canon, "secret-blue") || strings.Contains(got+canon, "read_") {
		t.Errorf("a value or pattern is in the detail or the stored summary: %q %s", got, canon)
	}
	none := summaryOf(t, base, "gary")
	if d := none.Diff(before); d != "" {
		t.Errorf("Diff(same config) = %q, want empty", d)
	}
}

func TestSummaryFingerprint(t *testing.T) {
	a := summaryOf(t, summaryRoles+`, "bots": {"gary": {"role": "dev"}}`, "gary")
	b := summaryOf(t, summaryRoles+`, "bots": {"gary": {"role": "dev"}}`, "gary")
	ca, fa := a.Encode()
	cb, fb := b.Encode()
	if ca != cb || fa != fb || len(fa) != 64 {
		t.Errorf("the same config gave %q/%q and %q/%q", ca, fa, cb, fb)
	}
	back, err := DecodeAccessSummary(ca)
	if err != nil || back.Diff(a) != "" {
		t.Errorf("DecodeAccessSummary() = %+v, %v; want the same summary", back, err)
	}
	if _, err := DecodeAccessSummary("not json"); err == nil {
		t.Error("DecodeAccessSummary(garbage) succeeded")
	}
	c := summaryOf(t, summaryRoles+`, "bots": {"gary": {"role": "ops"}}`, "gary")
	if _, fc := c.Encode(); fc == fa {
		t.Error("a different role gave the same fingerprint")
	}
}

func TestSummaryServerListSign(t *testing.T) {
	from := summaryOf(t, summaryRoles+`, "bots": {"gary": {"role": "dev"}}`, "gary")
	to := summaryOf(t, summaryRoles+`, "bots": {"gary": {"role": "ops"}}`, "gary")
	if got := to.Diff(from); !strings.Contains(got, "servers -b") {
		t.Errorf("Diff() = %q, want servers -b", got)
	}
}

func TestSummaryDetailIsCapped(t *testing.T) {
	var old, cur AccessSummary
	for i := range 200 {
		cur.Servers = append(cur.Servers, "server-number-"+strings.Repeat("x", 10)+string(rune('a'+i%26))+strings.Repeat("y", i))
	}
	got := cur.Diff(old)
	if len(got) > maxAccessDetail || !strings.Contains(got, "... (+") || !strings.HasSuffix(got, ")") {
		t.Errorf("Diff() has %d bytes and ends in %q, want at most %d with a ... (+N) suffix", len(got), got[max(0, len(got)-20):], maxAccessDetail)
	}
	// Multi-byte text is cut between runes.
	cur = AccessSummary{Role: strings.Repeat("ä", 400)}
	if got := cur.Diff(old); len(got) > maxAccessDetail || strings.ContainsRune(got, '\uFFFD') {
		t.Errorf("Diff(multi-byte) = %d bytes, cut inside a rune: %q", len(got), got)
	}
}
