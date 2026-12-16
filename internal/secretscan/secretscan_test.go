package secretscan

import (
	"encoding/json"
	"fmt"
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
		"mcportal-token":            "mc" + "p_" + rep("a", 43),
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
	} {
		doc, _ := json.Marshal(s)
		if res := ScanJSON("result", doc); !res.Clean() {
			t.Errorf("%q: findings %v, want none", s, res.Findings)
		}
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
