package approk

import (
	"context"
	"errors"
	"fmt"
	"net/http"
)

// Failure kinds inside ErrUnavailable, so that Reason can tell them apart.
var (
	errConnection = errors.New("connection failed")
	errUnreadable = errors.New("reading the answer failed")
	errInvalid    = errors.New("invalid answer")
)

// Failure is how a failed call to approk is told apart for the status page.
type Failure int

const (
	// Unreachable means no connection, or no answer in time.
	Unreachable Failure = iota
	// Unexpected means approk answered, but not with what a working approk
	// answers: a redirect, a server error, a body that is not the API's.
	Unexpected
	// Refused means approk answered 4xx.
	Refused
)

// Classify tells what kind of failure err is.
func Classify(err error) Failure {
	var he *httpError
	switch {
	case errors.Is(err, ErrRefused):
		return Refused
	case errors.As(err, &he), errors.Is(err, errInvalid), errors.Is(err, errUnreadable):
		return Unexpected
	default:
		return Unreachable
	}
}

// Reason is a short description of a failed call that is safe to show and to
// log: it names the kind of failure and the HTTP status, never an address, a
// token or the text of the underlying error.
func Reason(err error) string {
	var he *httpError
	switch {
	case err == nil:
		return ""
	case errors.Is(err, context.DeadlineExceeded):
		return "no answer in time"
	case errors.As(err, &he):
		switch {
		case he.status >= 300 && he.status < 400:
			return fmt.Sprintf("approk answered with a redirect (HTTP %d); check that MCPORTAL_APPROK_URL has the right scheme (http or https) and no path", he.status)
		case he.status == http.StatusUnauthorized, he.status == http.StatusForbidden:
			return fmt.Sprintf("approk does not accept the token (HTTP %d)", he.status)
		case he.status == http.StatusNotFound:
			return "approk has no such unlock action for this client (HTTP 404); check MCPORTAL_APPROK_ACTION and the client's permissions"
		case he.status >= 500:
			return fmt.Sprintf("approk answered with an error (HTTP %d)", he.status)
		}
		return fmt.Sprintf("approk answered HTTP %d", he.status)
	case errors.Is(err, errInvalid):
		return "the answer is not from approk's API; check that MCPORTAL_APPROK_URL points at approk itself, not at a proxy page"
	case errors.Is(err, errUnreadable):
		return "reading the answer failed"
	case errors.Is(err, errConnection):
		return "connection failed"
	}
	return "no answer"
}
