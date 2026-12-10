package upstream

import (
	"net/url"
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
		return scrubber{}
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
	if len(pairs) == 0 {
		return scrubber{}
	}
	return scrubber{r: strings.NewReplacer(pairs...)}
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
