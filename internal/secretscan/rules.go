package secretscan

import "regexp"

// rule is one kind of secret: a regular expression and the literals of which
// every match contains at least one. A string without any of the literals is
// not given to the expression, which keeps the scan of a large text close to
// the speed of a substring search. A rule without literals always runs.
type rule struct {
	kind string
	lits []string
	// fold: the literals are lower case and match without regard to case.
	fold bool
	// lead needs the match to start the text or to follow a character that is no
	// letter or digit: the prefix is short or a common word ("sk-" in
	// "disk-..."). An underscore or hyphen before it is fine ("key_sk-...").
	// Go has no look-behind, so the expression takes that character along in a
	// group of its own (see newRule); this way a match that is not wanted never
	// hides a valid one behind it ("task-sk-<key>").
	lead bool
	// tail rejects a match that is followed by a character of the set, for a
	// secret of one exact length whose prefix is a common word or a name that
	// can be longer ("mcp__github__..." is no token): tailAlnum or tailToken.
	tail tailSet
	re   *regexp.Regexp
}

// tailSet is the set of characters that must not follow a match.
type tailSet uint8

const (
	tailNone  tailSet = iota
	tailAlnum         // letters and digits
	tailToken         // letters, digits, "_" and "-" (base64url)
)

// leadAlnum makes the rule need a start of text or a non-alphanumeric character
// before the match. The character is part of the expression (not of the match).
func (r rule) leadAlnum() rule {
	r.lead = true
	// Flags such as (?i) stay inside the group.
	r.re = regexp.MustCompile(`(?:^|[^A-Za-z0-9])(` + r.re.String() + `)`)
	return r
}

// find returns the spans of the matches in str: of the whole secret, without the
// character before it.
func (r rule) find(str string) [][2]int {
	if !r.lead {
		var out [][2]int
		for _, loc := range r.re.FindAllStringIndex(str, maxMatchesPerRule) {
			out = append(out, [2]int{loc[0], loc[1]})
		}
		return out
	}
	var out [][2]int
	for _, loc := range r.re.FindAllStringSubmatchIndex(str, maxMatchesPerRule) {
		out = append(out, [2]int{loc[2], loc[3]})
	}
	return out
}

func (r rule) tailOf(t tailSet) rule { r.tail = t; return r }

func isAlnum(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
}

// accepts applies the check of tail to the match str[start:end]. A match that is
// refused is not searched again: it is part of something longer.
func (r rule) accepts(str string, end int) bool {
	if end < len(str) {
		c := str[end]
		switch r.tail {
		case tailAlnum:
			return !isAlnum(c)
		case tailToken:
			return !isAlnum(c) && c != '_' && c != '-'
		}
	}
	return true
}

func newRule(kind string, lits []string, expr string) rule {
	return rule{kind: kind, lits: lits, re: regexp.MustCompile(expr)}
}

func newFoldRule(kind string, lits []string, expr string) rule {
	r := newRule(kind, lits, expr)
	r.fold = true
	return r
}

// rules are the kinds of secret that are found. Each one has a fixed prefix
// or structure of its own: nothing is guessed from the entropy of a string or
// from the name of a field, because that finds too many things that are not
// secrets. The kind names are part of the audit log and of the events.
var rules = []rule{
	newRule("aws-access-key-id", []string{"AKIA", "ASIA", "ABIA", "ACCA"}, `(?:AKIA|ASIA|ABIA|ACCA)[0-9A-Z]{16}`),
	newRule("github-token", []string{"ghp_", "gho_", "ghu_", "ghs_", "ghr_"}, `gh[pousr]_[A-Za-z0-9]{36,255}`),
	newRule("github-fine-grained-token", []string{"github_pat_"}, `github_pat_[A-Za-z0-9_]{40,255}`),
	newRule("gitlab-token", []string{"glpat-"}, `glpat-[A-Za-z0-9_-]{20,}`),
	newRule("slack-token", []string{"xox"}, `xox[abeoprs]-[A-Za-z0-9-]{10,}`),
	newRule("slack-app-token", []string{"xapp-"}, `xapp-[0-9]-[A-Za-z0-9]+-[0-9]+-[A-Za-z0-9]+`),
	// The webhook rules start at the path: the host is not part of the secret, and
	// a rule that names a host would have to be anchored to be a URL check.
	newRule("slack-webhook", []string{"/services/T"}, `/services/T[A-Za-z0-9]{6,}/B[A-Za-z0-9]{6,}/[A-Za-z0-9]{16,}`),
	newRule("discord-webhook", []string{"/api/webhooks/"}, `/api/webhooks/[0-9]{16,}/[A-Za-z0-9_-]{40,}`),
	newRule("stripe-key", []string{"sk_live_", "rk_live_", "sk_test_", "rk_test_"}, `[sr]k_(?:live|test)_[A-Za-z0-9]{16,}`),
	newRule("google-api-key", []string{"AIza"}, `AIza[0-9A-Za-z_-]{35}`),
	// OpenAI, Anthropic and others: "sk-" and a long key. A letter or digit before
	// the prefix keeps "task-..." and "disk-..." out; "key_sk-..." is found.
	newRule("sk-api-key", []string{"sk-"}, `sk-[A-Za-z0-9_-]{32,}`).leadAlnum(),
	newRule("npm-token", []string{"npm_"}, `npm_[A-Za-z0-9]{36}`).leadAlnum(),
	newRule("pypi-token", []string{"pypi-AgE"}, `pypi-AgE[A-Za-z0-9_-]{50,}`),
	newRule("huggingface-token", []string{"hf_"}, `hf_[A-Za-z0-9]{34,}`).leadAlnum(),
	newRule("sendgrid-key", []string{"SG."}, `SG\.[A-Za-z0-9_-]{22}\.[A-Za-z0-9_-]{43}`).leadAlnum(),
	newRule("digitalocean-token", []string{"dop_v1_", "doo_v1_"}, `do[op]_v1_[a-f0-9]{64}`),
	newRule("docker-hub-token", []string{"dckr_pat_"}, `dckr_pat_[A-Za-z0-9_-]{20,}`),
	newRule("telegram-bot-token", []string{":AA"}, `[0-9]{8,10}:AA[A-Za-z0-9_-]{33}`).leadAlnum(),
	newRule("shopify-token", []string{"shpat_", "shpca_", "shppa_", "shpss_"}, `shp(?:at|ca|pa|ss)_[a-f0-9]{32}`),
	newRule("grafana-token", []string{"glsa_"}, `glsa_[A-Za-z0-9]{32}_[A-Fa-f0-9]{8}`),
	newRule("vault-token", []string{"hvs.", "hvb."}, `hv[sb]\.[A-Za-z0-9_-]{24,}`).leadAlnum(),
	newRule("linear-api-key", []string{"lin_api_"}, `lin_api_[A-Za-z0-9]{40}`),
	newRule("notion-token", []string{"secret_", "ntn_"}, `(?:secret_[A-Za-z0-9]{43}|ntn_[A-Za-z0-9]{40,})`).leadAlnum().tailOf(tailAlnum),
	newRule("vikunja-api-token", []string{"tk_"}, `tk_[a-f0-9]{40}`).leadAlnum(),
	newRule("age-secret-key", []string{"AGE-SECRET-KEY-1"}, `AGE-SECRET-KEY-1[QPZRY9X8GF2TVDW0S3JN54KHCE6MUA7L]{58}`),
	newRule("azure-storage-key", []string{"AccountKey="}, `AccountKey=[A-Za-z0-9+/]{60,}={0,2}`),
	// The token of an MCPortal bot: "mcp_" and the base64url of 32 bytes, 43
	// characters of which the last one carries 4 bits (256 = 42*6 + 4) and is one of
	// the 16 characters of the class below.
	// Nothing may follow that continues the token: the name of an MCP tool such
	// as "mcp__github__get_automations_configuration_for_repository" is no token.
	newRule("mcportal-token", []string{"mcp_"}, `mcp_[A-Za-z0-9_-]{42}[AEIMQUYcgkosw048]`).leadAlnum().tailOf(tailToken),
	newRule("private-key", []string{"PRIVATE KEY"}, `-----BEGIN (?:[A-Z0-9]+ )*PRIVATE KEY(?: BLOCK)?-----`),
	newRule("jwt", []string{"eyJ"}, `eyJ[A-Za-z0-9_-]{8,}\.eyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]*`).leadAlnum(),
	newRule("url-credentials", []string{"://"}, `[A-Za-z][A-Za-z0-9+.-]{1,20}://[^\s/:@"'<>]{1,64}:[^\s/@"'<>]{3,}@[^\s/"'<>]`),
	// The two rules below ignore case; so does their literal pre-check.
	newFoldRule("bearer-token", []string{"bearer"}, `(?i)bearer\s+[A-Za-z0-9._~+/-]{20,}=*`).leadAlnum(),
	newFoldRule("basic-auth-header", []string{"authorization"}, `(?i)authorization\s*[:=]\s*basic\s+[A-Za-z0-9+/]{8,}={0,2}`).leadAlnum(),
}

// Kinds returns the names of the kinds of secret that are found, in the
// order of the rules.
func Kinds() []string {
	out := make([]string, len(rules))
	for i, r := range rules {
		out[i] = r.kind
	}
	return out
}
