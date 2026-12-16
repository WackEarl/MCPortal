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
	re   *regexp.Regexp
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
	newRule("aws-access-key-id", []string{"AKIA", "ASIA", "ABIA", "ACCA"}, `(?:AKIA|ASIA|ABIA|ACCA)[0-9A-Z]{16}\b`),
	newRule("github-token", []string{"ghp_", "gho_", "ghu_", "ghs_", "ghr_"}, `gh[pousr]_[A-Za-z0-9]{36,255}\b`),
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
	// OpenAI, Anthropic and others: "sk-" and a long key. The word boundary
	// keeps "task-..." and "disk-..." out.
	newRule("sk-api-key", []string{"sk-"}, `\bsk-[A-Za-z0-9_-]{32,}`),
	newRule("npm-token", []string{"npm_"}, `\bnpm_[A-Za-z0-9]{36}\b`),
	newRule("pypi-token", []string{"pypi-AgE"}, `pypi-AgE[A-Za-z0-9_-]{50,}`),
	newRule("huggingface-token", []string{"hf_"}, `\bhf_[A-Za-z0-9]{34,}\b`),
	newRule("sendgrid-key", []string{"SG."}, `\bSG\.[A-Za-z0-9_-]{22}\.[A-Za-z0-9_-]{43}`),
	newRule("digitalocean-token", []string{"dop_v1_", "doo_v1_"}, `do[op]_v1_[a-f0-9]{64}`),
	newRule("docker-hub-token", []string{"dckr_pat_"}, `dckr_pat_[A-Za-z0-9_-]{20,}`),
	newRule("telegram-bot-token", []string{":AA"}, `\b[0-9]{8,10}:AA[A-Za-z0-9_-]{33}`),
	newRule("shopify-token", []string{"shpat_", "shpca_", "shppa_", "shpss_"}, `shp(?:at|ca|pa|ss)_[a-f0-9]{32}\b`),
	newRule("grafana-token", []string{"glsa_"}, `glsa_[A-Za-z0-9]{32}_[A-Fa-f0-9]{8}`),
	newRule("vault-token", []string{"hvs.", "hvb."}, `\bhv[sb]\.[A-Za-z0-9_-]{24,}`),
	newRule("linear-api-key", []string{"lin_api_"}, `lin_api_[A-Za-z0-9]{40}`),
	newRule("notion-token", []string{"secret_", "ntn_"}, `\b(?:secret_[A-Za-z0-9]{43}\b|ntn_[A-Za-z0-9]{40,})`),
	newRule("vikunja-api-token", []string{"tk_"}, `\btk_[a-f0-9]{40}\b`),
	newRule("age-secret-key", []string{"AGE-SECRET-KEY-1"}, `AGE-SECRET-KEY-1[QPZRY9X8GF2TVDW0S3JN54KHCE6MUA7L]{58}`),
	newRule("azure-storage-key", []string{"AccountKey="}, `AccountKey=[A-Za-z0-9+/]{60,}={0,2}`),
	// The token of an MCPortal bot ("mcp_" and 43 characters of base64url).
	newRule("mcportal-token", []string{"mcp_"}, `mcp_[A-Za-z0-9_-]{43}`),
	newRule("private-key", []string{"PRIVATE KEY"}, `-----BEGIN (?:[A-Z0-9]+ )*PRIVATE KEY(?: BLOCK)?-----`),
	newRule("jwt", []string{"eyJ"}, `\beyJ[A-Za-z0-9_-]{8,}\.eyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]*`),
	newRule("url-credentials", []string{"://"}, `\b[A-Za-z][A-Za-z0-9+.-]{1,20}://[^\s/:@"'<>]{1,64}:[^\s/@"'<>]{3,}@[^\s/"'<>]`),
	// The two rules below ignore case; so does their literal pre-check.
	newFoldRule("bearer-token", []string{"bearer"}, `(?i)\bbearer\s+[A-Za-z0-9._~+/-]{20,}=*`),
	newFoldRule("basic-auth-header", []string{"authorization"}, `(?i)\bauthorization\s*[:=]\s*basic\s+[A-Za-z0-9+/]{8,}={0,2}`),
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
