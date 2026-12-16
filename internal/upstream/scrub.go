package upstream

import (
	"maps"
	"net/url"
	"slices"
	"strings"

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
	var pairs []string
	add := func(secret, replacement string) {
		// A very short value would garble every error text.
		if len(secret) >= minSecretLen {
			pairs = append(pairs, secret, replacement)
		}
	}
	// Longest values first: the replacer tries its pairs in order.
	if u, err := url.Parse(srv.URL); err == nil {
		origin := u.Scheme + "://" + u.Host
		add(srv.URL, origin)
		add(u.String(), origin)
		add(u.Redacted(), origin)
		add(u.RawQuery, redacted)
		if u.User != nil {
			pw, _ := u.User.Password()
			add(pw, redacted)
			add(u.User.Username(), redacted)
		}
	} else {
		add(srv.URL, redacted)
	}
	for _, v := range srv.Headers {
		add(v, redacted)
		// "Bearer <token>": the token alone is a secret as well.
		if _, token, ok := strings.Cut(v, " "); ok {
			add(token, redacted)
		}
	}
	return scrubber{r: newReplacer(pairs)}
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
	// Longest first: the replacer tries its pairs in order.
	slices.SortStableFunc(values, func(a, b string) int { return len(b) - len(a) })
	var pairs []string
	for _, v := range values {
		// A very short value would garble every text.
		if len(v) >= minSecretLen {
			pairs = append(pairs, v, redacted)
		}
	}
	return pairs
}

// text returns s with the configured values removed.
func (s scrubber) text(in string) string {
	if s.r == nil {
		return in
	}
	return s.r.Replace(in)
}

// scrubbedError has the text of err with the configured values removed and
// keeps the error chain for errors.Is and errors.As.
type scrubbedError struct {
	msg string
	err error
}

func (e *scrubbedError) Error() string { return e.msg }
func (e *scrubbedError) Unwrap() error { return e.err }

// scrub returns err with a clean text; nil stays nil.
func (s scrubber) scrub(err error) error {
	if err == nil || s.r == nil {
		return err
	}
	msg := err.Error()
	clean := s.r.Replace(msg)
	if clean == msg {
		return err
	}
	return &scrubbedError{msg: clean, err: err}
}
