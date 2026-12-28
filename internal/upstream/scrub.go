package upstream

import (
	"errors"
	"maps"
	"net/url"
	"slices"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"

	"github.com/WackEarl/mcportal/internal/config"
)

const (
	// redacted replaces configured values in error texts.
	redacted = "[redacted]"
	// minSecretLen is the shortest value that is scrubbed.
	minSecretLen = 4
)

// scrubber removes the resolved values of a server's configuration from
// error texts: transport errors of net/http quote the full URL, including
// its query string and credentials, and the values of ${VAR} substitution
// are secrets that must not reach logs or bots.
type scrubber struct {
	r *strings.Replacer // nil: nothing to replace
}

func newScrubber(srv *config.Server) scrubber {
	if srv.Kind != config.KindHTTP {
		return scrubber{r: newReplacer(localSecrets(srv))}
	}
	var subs []substitution
	add := func(value, replacement string) {
		subs = append(subs, substitution{value, replacement})
	}
	if u, err := url.Parse(srv.URL); err == nil {
		origin := u.Scheme + "://" + u.Host
		add(srv.URL, origin)
		add(u.String(), origin)
		add(u.Redacted(), origin)
		add(u.RawQuery, redacted)
		for _, v := range queryValues(u.RawQuery) {
			add(v, redacted)
		}
		if u.User != nil {
			pw, _ := u.User.Password()
			add(pw, redacted)
			add(u.User.Username(), redacted)
		}
	} else {
		add(srv.URL, redacted)
	}
	for _, k := range slices.Sorted(maps.Keys(srv.Headers)) {
		v := srv.Headers[k]
		add(v, redacted)
		// "Bearer <token>": the token alone is a secret as well.
		if _, token, ok := strings.Cut(v, " "); ok {
			add(token, redacted)
		}
	}
	return scrubber{r: newReplacer(replacerPairs(subs))}
}

// queryValues returns the values of the parameters of a query, as written
// and decoded.
func queryValues(rawQuery string) []string {
	var out []string
	for param := range strings.SplitSeq(rawQuery, "&") {
		_, v, ok := strings.Cut(param, "=")
		if !ok {
			continue
		}
		out = append(out, v)
		if decoded, err := url.QueryUnescape(v); err == nil && decoded != v {
			out = append(out, decoded)
		}
	}
	return out
}

// substitution replaces one configured value in a text.
type substitution struct{ value, replacement string }

// replacerPairs returns the pairs for strings.NewReplacer. The replacer tries
// them in order, so the longest values come first; values of equal length keep
// their order. Very short values are left out: they would garble every text.
func replacerPairs(subs []substitution) []string {
	slices.SortStableFunc(subs, func(a, b substitution) int { return len(b.value) - len(a.value) })
	var pairs []string
	for _, s := range subs {
		if len(s.value) >= minSecretLen {
			pairs = append(pairs, s.value, s.replacement)
		}
	}
	return pairs
}

func newReplacer(pairs []string) *strings.Replacer {
	if len(pairs) == 0 {
		return nil
	}
	return strings.NewReplacer(pairs...)
}

// localSecrets returns the replacer pairs for a stdio or docker server: the
// values of its env and of its `--name=value` arguments, which its child may
// print. Other arguments are not scrubbed: they are mostly paths, package
// names and flags, and operators put secrets in env. A value that spans
// lines (a key file) is scrubbed line by line as well, because the log is cut
// into lines.
func localSecrets(srv *config.Server) []string {
	var values []string
	for _, k := range slices.Sorted(maps.Keys(srv.Env)) {
		values = append(values, srv.Env[k])
	}
	for _, a := range srv.Args {
		if strings.HasPrefix(a, "-") {
			if _, v, ok := strings.Cut(a, "="); ok {
				values = append(values, v)
			}
		}
	}
	var lines []string
	for _, v := range values {
		if strings.Contains(v, "\n") {
			lines = append(lines, strings.Fields(v)...)
		}
	}
	values = append(values, lines...)
	subs := make([]substitution, 0, len(values))
	for _, v := range values {
		subs = append(subs, substitution{v, redacted})
	}
	return replacerPairs(subs)
}

// text returns s with the configured values removed.
func (s scrubber) text(in string) string {
	if s.r == nil {
		return in
	}
	return s.r.Replace(in)
}

// cleanError is an error built from cleaned parts only: nothing of the error
// it stands for is reachable through it.
type cleanError struct {
	msg   string
	chain []error
}

func (e *cleanError) Error() string   { return e.msg }
func (e *cleanError) Unwrap() []error { return e.chain }

// classified returns err as an error of class with a cleaned text. For
// ErrProtocol the chain also has a new JSON-RPC error with the same code and
// the cleaned message, without data. A *ResultTooLargeError stays in the
// chain: it holds only the limit.
func (s scrubber) classified(class, err error) error {
	clean := &cleanError{msg: s.text(class.Error() + ": " + err.Error()), chain: []error{class}}
	if je, ok := errors.AsType[*jsonrpc.Error](err); ok && errors.Is(class, ErrProtocol) {
		clean.chain = append(clean.chain, &jsonrpc.Error{Code: je.Code, Message: s.text(je.Message)})
	}
	if tl, ok := errors.AsType[*ResultTooLargeError](err); ok {
		clean.chain = append(clean.chain, tl)
	}
	return clean
}
