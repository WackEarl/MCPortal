package secretscan

import (
	"regexp"
	"strings"
)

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
	// Go has no look-behind, so find looks at the character in code.
	lead bool
	// jump: see nested.
	jump bool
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
// before the match.
func (r rule) leadAlnum() rule {
	r.lead = true
	return r
}

// nested marks a rule whose match has no bound and whose class contains the
// characters of its own prefix ("sk-" and "eyJ" are made of characters of their
// own keys): without it a refused match is searched again from its second
// character, and a chain of prefixes costs time in proportion to the square of
// its length. After a refusal the search goes on at the next prefix.
//
// It needs a rule with exactly one literal, and that literal must be what the
// match starts with (nextLead looks only at lits[0]): a rule such as telegram
// ("[0-9]{8,10}:AA", whose literal is inside the match) must never have it, so
// this panics when the rule is built.
func (r rule) nested() rule {
	prefix, _ := r.re.LiteralPrefix()
	if len(r.lits) != 1 || r.fold || !r.lead || !strings.HasPrefix(prefix, r.lits[0]) {
		panic("secretscan: nested needs a lead rule with one literal that starts the match: " + r.kind)
	}
	r.jump = true
	return r
}

func leadOK(str string, start int) bool { return start == 0 || !isAlnum(str[start-1]) }

// nextLead returns the next place at or after from where the (only) literal of
// the rule starts and a lead is fine, or len(str).
func (r rule) nextLead(str string, from int) int {
	for from < len(str) {
		i := strings.Index(str[from:], r.lits[0])
		if i < 0 {
			break
		}
		if q := from + i; leadOK(str, q) {
			return q
		}
		from += i + 1
	}
	return len(str)
}

// find returns the spans of the matches in str. A match that the lead or the tail
// refuses is skipped, and the search goes on right behind its first character (a
// valid secret may start inside it: "task-sk-<key>"). The expression itself has
// no lead group, because that would take away its fixed prefix, which is what
// keeps a large text fast; the lead is looked at in code, before anything that
// costs time.
func (r rule) find(str string) [][2]int {
	var out [][2]int
	if !r.lead {
		for _, loc := range r.re.FindAllStringIndex(str, maxMatchesPerRule) {
			out = append(out, [2]int{loc[0], loc[1]})
		}
		return out
	}
	for pos := 0; pos < len(str) && len(out) < maxMatchesPerRule; {
		loc := r.re.FindStringIndex(str[pos:])
		if loc == nil {
			break
		}
		start, end := pos+loc[0], pos+loc[1]
		if leadOK(str, start) && r.accepts(str, end) {
			out = append(out, [2]int{start, end})
			pos = end
			continue
		}
		pos = start + 1
		if r.jump {
			pos = r.nextLead(str, pos)
		}
	}
	return out
}

func (r rule) tailOf(t tailSet) rule { r.tail = t; return r }

func isAlnum(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
}

// accepts applies the check of tail to a match that ends at end.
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
	newRule("sk-api-key", []string{"sk-"}, `sk-[A-Za-z0-9_-]{32,}`).leadAlnum().nested(),
	newRule("npm-token", []string{"npm_"}, `npm_[A-Za-z0-9]{36}`).leadAlnum(),
	newRule("pypi-token", []string{"pypi-AgE"}, `pypi-AgE[A-Za-z0-9_-]{50,}`),
	newRule("huggingface-token", []string{"hf_"}, `hf_[A-Za-z0-9]{34,}`).leadAlnum(),
	newRule("sendgrid-key", []string{"SG."}, `SG\.[A-Za-z0-9_-]{22}\.[A-Za-z0-9_-]{43}`).leadAlnum(),
	newRule("digitalocean-token", []string{"dop_v1_", "doo_v1_"}, `do[op]_v1_[a-f0-9]{64}`),
	newRule("docker-hub-token", []string{"dckr_pat_"}, `dckr_pat_[A-Za-z0-9_-]{20,}`),
	// The address of the Telegram API has "bot" right before the token
	// (".../bot<token>/sendMessage"); the lead then applies to "bot", so that
	// "robot123456789:AA..." stays out.
	newRule("telegram-bot-token", []string{":AA"}, `(?:bot)?[0-9]{8,10}:AA[A-Za-z0-9_-]{33}`).leadAlnum(),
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
	newRule("jwt", []string{"eyJ"}, `eyJ[A-Za-z0-9_-]{8,}\.eyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]*`).leadAlnum().nested(),
	// The user name may be empty ("redis://:<password>@host").
	newRule("url-credentials", []string{"://"}, `[A-Za-z][A-Za-z0-9+.-]{1,20}://[^\s/:@"'<>]{0,64}:[^\s/@"'<>]{3,}@[^\s/"'<>]`),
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
