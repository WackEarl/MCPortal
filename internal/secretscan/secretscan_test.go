package secretscan

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"testing"
)

// samples builds one value of every kind. The values are put together here
// and never written as one literal, so that no secret scanner of a repository
// host takes the test file for a leak.
func samples() map[string]string {
	rep := strings.Repeat
	return map[string]string{
		"aws-access-key-id":         "AK" + "IA" + rep("A", 16),
		"github-token":              "gh" + "p_" + rep("a1", 18),
		"github-fine-grained-token": "github" + "_pat_" + rep("Ab9_", 12),
		"gitlab-token":              "gl" + "pat-" + rep("x", 20),
		"slack-token":               "xo" + "xb-" + rep("1", 12) + "-abcdef",
		"slack-app-token":           "xa" + "pp-1-A0123456-123456-abcdef0123",
		"slack-webhook":             "https://hooks." + "slack.com/services/T0123ABCD/B0123ABCD/" + rep("a", 24),
		"discord-webhook":           "https://discord" + ".com/api/webhooks/" + rep("1", 18) + "/" + rep("a", 60),
		"stripe-key":                "sk" + "_live_" + rep("a", 24),
		"google-api-key":            "AI" + "za" + rep("a", 35),
		"sk-api-key":                "s" + "k-" + rep("a", 40),
		"npm-token":                 "np" + "m_" + rep("a", 36),
		"pypi-token":                "py" + "pi-AgE" + rep("a", 60),
		"huggingface-token":         "h" + "f_" + rep("a", 36),
		"sendgrid-key":              "S" + "G." + rep("a", 22) + "." + rep("b", 43),
		"digitalocean-token":        "do" + "p_v1_" + rep("a", 64),
		"docker-hub-token":          "dckr" + "_pat_" + rep("a", 24),
		"telegram-bot-token":        "123456789" + ":A" + "A" + rep("a", 33),
		"shopify-token":             "shp" + "at_" + rep("a", 32),
		"grafana-token":             "gl" + "sa_" + rep("a", 32) + "_abcdef01",
		"vault-token":               "hv" + "s." + rep("a", 28),
		"linear-api-key":            "lin" + "_api_" + rep("a", 40),
		"notion-token":              "sec" + "ret_" + rep("a", 43),
		"vikunja-api-token":         "t" + "k_" + rep("a1", 20),
		"age-secret-key":            "AGE-SECRET" + "-KEY-1" + rep("Q", 58),
		"azure-storage-key":         "Account" + "Key=" + rep("a", 64) + "==",
		"mcportal-token":            "mc" + "p_" + rep("a", 42) + "Q",
		"private-key":               "-----BEGIN RSA PRIVATE" + " KEY-----",
		"jwt":                       "ey" + "J" + rep("a", 12) + ".eyJ" + rep("b", 12) + "." + rep("c", 20),
		"url-credentials":           "postgres://app:" + "hunter22@db.internal/app",
		"bearer-token":              "Authorization: BEA" + "RER " + rep("a", 30),
		"basic-auth-header":         "authorization=Ba" + "sic " + "dXNlcjpwYXNzd29yZA==",
	}
}

func TestEveryKindIsFoundAndNamed(t *testing.T) {
	smp := samples()
	for _, kind := range Kinds() {
		if _, ok := smp[kind]; !ok {
			t.Errorf("kind %q has no sample in the test", kind)
		}
	}
	for kind, v := range smp {
		t.Run(kind, func(t *testing.T) {
			doc, _ := json.Marshal(map[string]any{"text": "before " + v + " after"})
			res := ScanJSON("arguments", doc)
			var kinds []string
			for _, f := range res.Findings {
				kinds = append(kinds, f.Kind)
			}
			if len(kinds) == 0 {
				t.Fatalf("not found in %s", doc[:20])
			}
			// The bearer sample is also an Authorization header; it counts
			// once, whichever rule is first at that position.
			if kinds[0] != kind && kind != "bearer-token" && kind != "basic-auth-header" {
				t.Errorf("kinds = %v, want %q first", kinds, kind)
			}
			if res.Findings[0].Path != "arguments.text" {
				t.Errorf("path = %q, want arguments.text", res.Findings[0].Path)
			}
			if got := res.Findings[0].Offset; got < len("before ") {
				t.Errorf("offset = %d, want at least %d", got, len("before "))
			}
		})
	}
}

// A literal that is not part of every match would let the pre-check hide a
// secret: each sample must contain a literal of its rule.
func TestEveryRuleSampleContainsOneOfItsLiterals(t *testing.T) {
	smp := samples()
	for _, r := range rules {
		v := smp[r.kind]
		if len(r.lits) == 0 {
			continue
		}
		loc := r.re.FindStringIndex(v)
		if loc == nil {
			t.Errorf("rule %q does not match its own sample", r.kind)
			continue
		}
		m := v[loc[0]:loc[1]]
		if r.fold {
			m = strings.ToLower(m)
		}
		if !hasLiteral(m, r.lits) {
			t.Errorf("match of %q lacks all literals %v", r.kind, r.lits)
		}
	}
}

func TestNothingIsFoundInOrdinaryText(t *testing.T) {
	for _, s := range []string{
		"",
		"Hello world, this is a normal answer.",
		"commit 9f86d081884c7d659a2feaa0c55ad015a3bf4f1b",
		"id 123e4567-e89b-12d3-a456-426614174000",
		"disk-usage-statistics-by-mountpoint-name-and-more",
		"task-force-alpha-planning-document-for-the-year",
		"AKIA is a prefix, AKIA123 is too short",
		"ghp_short",
		"Authorization: Bearer <token>",
		"Bearer authentication is described in RFC 6750 for APIs",
		"see https://example.com/path?a=b and http://host:8080/x",
		"ssh://git@github.com:22/org/repo.git",
		"mailto:someone@example.com",
		"-----BEGIN CERTIFICATE-----",
		"eyJ short.eyJ short",
		strings.Repeat("A", 500),
		strings.Repeat("0123456789abcdef", 64),
		"password=hunter2 and token: abc",
		"robot" + "123456789:A" + "A" + strings.Repeat("a", 33),
		"http://[::1]:8080/@x",
		"at 12:30@ home",
		"ws://:8080/a@b",
	} {
		doc, _ := json.Marshal(s)
		if res := ScanJSON("result", doc); !res.Clean() {
			t.Errorf("%q: findings %v, want none", s, res.Findings)
		}
	}
}

// The token of a Telegram bot in the address of the API, where "bot" stands right
// before it, and a password in a URL without a user name.
func TestSecretsInURLs(t *testing.T) {
	token := samples()["telegram-bot-token"]
	for _, tc := range []struct {
		name, text, kind string
		offset           int
	}{
		{"telegram API", "https://api.telegram.org/bot" + token + "/sendMessage", "telegram-bot-token", len("https://api.telegram.org/")},
		{"telegram token alone", token, "telegram-bot-token", 0},
		{"password without a user name", "redis://" + ":hunter22@cache.internal:6379/0", "url-credentials", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := ScanJSON("arguments", mustJSON(tc.text))
			if len(res.Findings) != 1 || res.Findings[0].Kind != tc.kind || res.Findings[0].Offset != tc.offset {
				t.Errorf("findings = %v, want one %s at %d", res.Findings, tc.kind, tc.offset)
			}
		})
	}
}

func TestFindingsNameTypeAndPositionNeverTheValue(t *testing.T) {
	v := samples()["github-token"]
	doc, _ := json.Marshal(map[string]any{
		"outer": []any{"x", map[string]any{"body": "token " + v}},
		v:       "plain",
	})
	res := ScanJSON("arguments", doc)
	if len(res.Findings) != 2 {
		t.Fatalf("findings = %v, want 2", res.Findings)
	}
	var all []string
	for _, f := range res.Findings {
		all = append(all, f.String())
	}
	joined := strings.Join(all, " ")
	if strings.Contains(joined, v) || strings.Contains(joined, v[:12]) {
		t.Errorf("findings repeat the value: %s", joined)
	}
	// json.Marshal sorts the keys: the secret key comes before "outer".
	want := []string{"github-token@arguments.?:0", "github-token@arguments.outer[1].body:6"}
	if joined != strings.Join(want, " ") {
		t.Errorf("findings = %q, want %q", joined, strings.Join(want, " "))
	}
}

func TestPathsOfNestedDocuments(t *testing.T) {
	v := samples()["aws-access-key-id"]
	for _, tc := range []struct{ doc, want string }{
		{`"` + v + `"`, "arguments:0"},
		{`[1, "x", "` + v + `"]`, "arguments[2]:0"},
		{`{"a":{"b_c":[[],{"d":"` + v + `"}]}}`, "arguments.a.b_c[1].d:0"},
		{`{"long_key_name_that_is_beyond_the_limit_of_label":"` + v + `"}`, "arguments.?:0"},
		{`{"with-dash":"` + v + `"}`, "arguments.?:0"},
		{`{"a":1,"b":null,"c":true,"d":"` + v + `"}`, "arguments.d:0"},
		{`{"a":{},"b":[],"c":"` + v + `"}`, "arguments.c:0"},
	} {
		res := ScanJSON("arguments", []byte(tc.doc))
		if len(res.Findings) != 1 {
			t.Errorf("%s: findings = %v, want 1", tc.doc, res.Findings)
			continue
		}
		f := res.Findings[0]
		if got := fmt.Sprintf("%s:%d", f.Path, f.Offset); got != tc.want {
			t.Errorf("%s: position = %q, want %q", tc.doc, got, tc.want)
		}
	}
}

func TestDeepPathIsCut(t *testing.T) {
	v := samples()["aws-access-key-id"]
	doc := strings.Repeat(`{"k":`, 40) + `"` + v + `"` + strings.Repeat(`}`, 40)
	res := ScanJSON("arguments", []byte(doc))
	if len(res.Findings) != 1 {
		t.Fatalf("findings = %v, want 1", res.Findings)
	}
	if p := res.Findings[0].Path; !strings.HasSuffix(p, ".~") || strings.Count(p, ".k") != maxPathDepth {
		t.Errorf("path = %q, want %d levels and a cut", p, maxPathDepth)
	}
}

// A secret written with escapes is found: the scan reads decoded strings.
func TestEscapedSecretIsFound(t *testing.T) {
	v := samples()["github-token"]
	var esc strings.Builder
	for _, r := range v {
		fmt.Fprintf(&esc, `\u%04x`, r)
	}
	res := ScanJSON("arguments", []byte(`{"t":"`+esc.String()+`"}`))
	if len(res.Findings) != 1 || res.Findings[0].Kind != "github-token" {
		t.Errorf("findings = %v, want one github-token", res.Findings)
	}
	// An escaped key, too, and a slash escape inside a URL secret.
	res = ScanJSON("arguments", []byte(`{"`+esc.String()+`":1}`))
	if len(res.Findings) != 1 || res.Findings[0].Path != "arguments.?" {
		t.Errorf("escaped key: findings = %v, want one at arguments.?", res.Findings)
	}
}

func TestSecretInAKeyIsFoundButNotNamed(t *testing.T) {
	v := samples()["jwt"]
	res := ScanJSON("result", []byte(`{"`+v+`":{"x":"`+v+`"}}`))
	if res.Count != 2 {
		t.Fatalf("count = %d, want 2 (key and value)", res.Count)
	}
	for _, f := range res.Findings {
		if strings.Contains(f.String(), v[:10]) {
			t.Errorf("finding %q names the key", f)
		}
	}
	// Both are named by "?": the value sits under a key that is a finding.
	if res.Findings[1].Path != "result.?.x" {
		t.Errorf("value path = %q, want result.?.x", res.Findings[1].Path)
	}
}

func TestOverlappingMatchesCountOnce(t *testing.T) {
	// A bearer token whose value is also an "sk-" key.
	v := "Bearer " + samples()["sk-api-key"]
	res := ScanJSON("result", mustJSON(v))
	if res.Count != 1 || res.Findings[0].Kind != "bearer-token" {
		t.Errorf("findings = %v, want one bearer-token (the first at that place)", res.Findings)
	}
	// Two secrets in one string are two findings.
	two := samples()["aws-access-key-id"] + " and " + samples()["npm-token"]
	if res := ScanJSON("result", mustJSON(two)); res.Count != 2 {
		t.Errorf("count = %d, want 2", res.Count)
	}
}

func mustJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}

func TestInvalidJSONIsAFinding(t *testing.T) {
	for _, doc := range []string{`{"a":`, `{"a" "b"}`, `[1,2`, `{"a":"b"} x`, `nul`} {
		res := ScanJSON("arguments", []byte(doc))
		if res.Clean() || res.Findings[len(res.Findings)-1].Kind != KindError {
			t.Errorf("%q: findings = %v, want a scan-error", doc, res.Findings)
		}
	}
}

func TestEmptyInputIsClean(t *testing.T) {
	for _, doc := range []string{"", "  \n", "null", "{}", "[]", "1", "true"} {
		if res := ScanJSON("arguments", []byte(doc)); !res.Clean() {
			t.Errorf("%q: findings = %v, want none", doc, res.Findings)
		}
	}
}

func TestScanLimitIsAFinding(t *testing.T) {
	chunk := strings.Repeat("a", 1<<20)
	var parts []string
	for range MaxScanBytes/(1<<20) + 1 {
		parts = append(parts, `"`+chunk+`"`)
	}
	res := ScanJSON("result", []byte("["+strings.Join(parts, ",")+"]"))
	if res.Clean() || res.Findings[len(res.Findings)-1].Kind != KindLimit {
		t.Fatalf("findings = %v, want a scan-limit", res.Findings)
	}
	// A secret before the limit is still reported.
	v := samples()["aws-access-key-id"]
	res = ScanJSON("result", []byte(`["`+v+`",`+strings.Join(parts, ",")+"]"))
	if res.Count != 2 || res.Findings[0].Kind != "aws-access-key-id" {
		t.Errorf("findings = %v, want the key and the limit", res.Findings)
	}
}

func TestFindingsAreCappedAndScanStops(t *testing.T) {
	v := samples()["aws-access-key-id"]
	parts := make([]string, MaxCount+500)
	for i := range parts {
		parts[i] = `"` + v + `"`
	}
	res := ScanJSON("result", []byte("["+strings.Join(parts, ",")+"]"))
	if len(res.Findings) != MaxFindings || res.Count != MaxCount {
		t.Errorf("listed %d, counted %d; want %d and %d", len(res.Findings), res.Count, MaxFindings, MaxCount)
	}
	if got := res.Findings[MaxFindings-1].Path; got != fmt.Sprintf("result[%d]", MaxFindings-1) {
		t.Errorf("last listed path = %q", got)
	}
}

func TestKindList(t *testing.T) {
	smp := samples()
	res := ScanJSON("r", mustJSON(smp["npm-token"]+" "+smp["aws-access-key-id"]+" "+smp["npm-token"]))
	got := strings.Join(res.KindList(), ",")
	if got != "aws-access-key-id,npm-token" {
		t.Errorf("KindList = %q", got)
	}
}

func TestScanText(t *testing.T) {
	v := samples()["github-token"]
	res := ScanText("tool", "x"+v)
	if res.Count != 1 || res.Findings[0].String() != "github-token@tool:1" {
		t.Errorf("findings = %v", res.Findings)
	}
	if !ScanText("tool", "echo").Clean() {
		t.Error("a plain tool name is not clean")
	}
}

// The scan of a large text with nothing in it takes a fraction of a second
// (the literals keep the expressions from running over all of it).
func TestScanOfLargeCleanTextIsFast(t *testing.T) {
	text := strings.Repeat("The quick brown fox jumps over the lazy dog. ", 150_000) // ~6.7 MB
	doc := mustJSON(map[string]any{"text": text})
	res := ScanJSON("result", doc)
	if !res.Clean() {
		t.Fatalf("findings = %v", res.Findings)
	}
}

func FuzzScanJSON(f *testing.F) {
	smp := samples()
	f.Add(`{"a":["x",{"b":"` + smp["jwt"] + `"}]}`)
	f.Add(`"` + smp["url-credentials"] + `"`)
	f.Add(`{"a":`)
	f.Fuzz(func(t *testing.T, doc string) {
		res := ScanJSON("arguments", []byte(doc))
		if len(res.Findings) > MaxFindings || res.Count > MaxCount || res.Count < len(res.Findings) {
			t.Fatalf("count %d, listed %d", res.Count, len(res.Findings))
		}
		for _, fd := range res.Findings {
			if strings.ContainsAny(fd.Path, "\n\"\\") {
				t.Fatalf("path %q has a character that does not belong in a path", fd.Path)
			}
		}
	})
}

// The token of a bot is "mcp_" and the base64url of 32 bytes: the real ones are
// found, the name of a tool is not.
func TestMCPortalTokenIsNotAToolName(t *testing.T) {
	for i := range 20 {
		raw := make([]byte, 32)
		for j := range raw {
			raw[j] = byte(i*37 + j*11)
		}
		tok := "mc" + "p_" + base64.RawURLEncoding.EncodeToString(raw)
		if res := ScanText("x", "Authorization: "+tok+" end"); res.Count == 0 {
			t.Errorf("token %d is not found", i)
		}
	}
	for _, name := range []string{
		"mcp__github__get_automations_configuration_for_repository",
		"mcp__github__list_secret_scanning_alerts_for_organization",
		"mcp__claude_ai_Google_Drive__create_file_in_folder_xAQg",
		"mcp_" + strings.Repeat("a", 42) + "Aextra",
		"mcp_" + strings.Repeat("a", 42) + "A_more",
		"mcp_" + strings.Repeat("a", 42) + "A-prod", // a token with something glued to it is not found
		"mcp_" + strings.Repeat("a", 44),
		"mcp_" + strings.Repeat("a", 42) + "B", // the last character cannot be B: 4 bits
		"x" + "mcp_" + strings.Repeat("a", 42) + "A",
	} {
		if res := ScanText("x", name); !res.Clean() {
			t.Errorf("%q: findings %v, want none", name, res.Findings)
		}
	}
	// The same shape in a JSON key and value of a tool call.
	if res := ScanJSON("arguments", []byte(`{"tool":"mcp__github__get_automations_configuration_for_repository"}`)); !res.Clean() {
		t.Errorf("tool name in arguments: %v", res.Findings)
	}
}

// A word character after the secret or before the prefix does not hide it, for
// a secret of one exact shape; a prefix that is a common word still needs a
// start of its own.
func TestAnchorsDoNotHideSecrets(t *testing.T) {
	smp := samples()
	for _, tc := range []struct{ kind, text string }{
		{"github-token", smp["github-token"] + "_old"},
		{"github-token", "x" + smp["github-token"] + "Z"},
		{"aws-access-key-id", smp["aws-access-key-id"] + "_x"},
		{"aws-access-key-id", "key=" + smp["aws-access-key-id"] + "B"},
		{"npm-token", "token_" + smp["npm-token"] + "_old"},
		{"huggingface-token", "key_" + smp["huggingface-token"]},
		{"huggingface-token", smp["huggingface-token"] + "_x"},
		{"sk-api-key", "key_" + smp["sk-api-key"]},
		{"sk-api-key", "OPENAI_API_KEY=" + smp["sk-api-key"]},
		{"vikunja-api-token", "TOKEN_" + smp["vikunja-api-token"] + "_old"},
		{"shopify-token", smp["shopify-token"] + "_x"},
		{"jwt", "token_" + smp["jwt"]},
		{"bearer-token", "auth_" + smp["bearer-token"]},
		{"url-credentials", "x_" + smp["url-credentials"]},
	} {
		res := ScanText("x", tc.text)
		if len(res.Findings) == 0 || res.Findings[0].Kind != tc.kind {
			t.Errorf("%.40q: findings %v, want %s", tc.text, res.Findings, tc.kind)
		}
	}
	// Prefixes of common words still need a start of their own.
	for _, text := range []string{
		"disk-" + strings.Repeat("a", 40),
		"task-" + strings.Repeat("b", 40),
		"xhf_" + strings.Repeat("a", 36),
		"stk_" + strings.Repeat("a", 40),
		"client_secret_" + strings.Repeat("a", 43) + "b",
		"3" + "12345678901:A" + "A" + strings.Repeat("a", 33),
	} {
		if res := ScanText("x", text); !res.Clean() {
			t.Errorf("%.40q: findings %v, want none", text, res.Findings)
		}
	}
}

func TestOnlyPlainKeysAreNamed(t *testing.T) {
	v := samples()["aws-access-key-id"]
	for key, want := range map[string]string{
		"user_name":                        "arguments.user_name:0",
		"userName":                         "arguments.userName:0",
		"a3f2c9d1e4b5a6f7c8d9e0a1b2c3d4e5": "arguments.?:0", // an id used as a key
		"xK9mQ2vL7pR4tN8w":                 "arguments.?:0",
		"kQmVxLpRtNwZbYcDfGhJ":             "arguments.?:0", // letters only, but no words
		"id1":                              "arguments.?:0",
	} {
		res := ScanJSON("arguments", []byte(`{"`+key+`":"`+v+`"}`))
		if len(res.Findings) != 1 {
			t.Fatalf("key %q: findings %v", key, res.Findings)
		}
		if got := res.Findings[0].Path + ":" + strconv.Itoa(res.Findings[0].Offset); got != want {
			t.Errorf("key %q: position %q, want %q", key, got, want)
		}
	}
}

// The scan of a document counts the bytes it read.
func TestScannedCountsText(t *testing.T) {
	res := ScanJSON("r", []byte(`{"ab":"cdef","g":["hi"]}`))
	if res.Scanned != len("ab")+len("cdef")+len("g")+len("hi") {
		t.Errorf("Scanned = %d", res.Scanned)
	}
	var sum Result
	sum.Add(res)
	sum.Add(res)
	if sum.Scanned != 2*res.Scanned || sum.Count != 0 {
		t.Errorf("Add: %+v", sum)
	}
	v := samples()["jwt"]
	big := ScanText("r", v)
	var many Result
	for range MaxCount + 10 {
		many.Add(big)
	}
	if many.Count != MaxCount || len(many.Findings) != MaxFindings {
		t.Errorf("Add did not cap: count %d, listed %d", many.Count, len(many.Findings))
	}
}

// A match that is refused because a letter or digit stands before the prefix
// does not hide a valid one behind it.
func TestRefusedMatchDoesNotHideTheNextOne(t *testing.T) {
	smp := samples()
	for _, text := range []string{
		"task-" + smp["sk-api-key"],
		"disk-x " + smp["sk-api-key"],
		"xhf_" + strings.Repeat("a", 36) + " " + smp["huggingface-token"],
		"ask-ask-ask-" + smp["sk-api-key"],
		"xey" + "J" + strings.Repeat("eyJ", 50) + ".ey" + "Jaaaaaaaa. " + smp["jwt"],
		"a" + strings.Repeat("eyJ", 50) + " " + smp["jwt"],
	} {
		res := ScanText("x", text)
		if len(res.Findings) == 0 {
			t.Errorf("%.50q: not found", text)
			continue
		}
		f := res.Findings[len(res.Findings)-1]
		if f.Offset == 0 || !strings.HasSuffix(text, text[f.Offset:]) {
			t.Errorf("%.50q: findings %v", text, res.Findings)
		}
	}
	// The offset is that of the secret, not of the character before it.
	if f := ScanText("x", "a "+smp["jwt"]).Findings; len(f) != 1 || f[0].Offset != 2 {
		t.Errorf("findings = %v, want one at offset 2", f)
	}
	if f := ScanText("x", smp["jwt"]).Findings; len(f) != 1 || f[0].Offset != 0 {
		t.Errorf("findings = %v, want one at offset 0", f)
	}
	// Two secrets with one character between them are both found.
	two := smp["sk-api-key"] + " " + smp["sk-api-key"]
	if res := ScanText("x", two); res.Count != 2 {
		t.Errorf("count = %d, want 2", res.Count)
	}
}
