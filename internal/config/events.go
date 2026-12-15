package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"net/textproto"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/WackEarl/mcportal/internal/events"
)

// Limits of an event receiver.
const (
	// MinEventSecret is the shortest signing secret.
	MinEventSecret = 16
	// DefaultEventTimeout and MaxEventTimeoutSeconds bound one delivery attempt.
	DefaultEventTimeout    = 5 * time.Second
	MaxEventTimeoutSeconds = 30
	// DefaultEventRetries and MaxEventRetries bound the repeats after a failure.
	DefaultEventRetries = 3
	MaxEventRetries     = 5
	// MaxEventHeaders, MaxEventHeaderName and MaxEventHeaderValue bound the
	// fixed headers of a receiver (the value after ${VAR} expansion).
	MaxEventHeaders     = 8
	MaxEventHeaderName  = 64
	MaxEventHeaderValue = 4096
)

// eventNamePattern is the pattern of receiver names; they appear in metrics
// and logs.
var eventNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)

var eventFields = map[string]bool{"url": true, "secret": true, "events": true, "bots": true, "servers": true, "timeoutSeconds": true, "retries": true, "headers": true}

// parseEvents reads the top-level "events" object: signed webhook receivers
// keyed by name. The object itself must be an object (otherwise the whole
// file is invalid and a reload keeps the previous one). A problem inside one
// receiver switches that receiver off with a warning, so a typo can never
// send events to a place the operator did not mean. Warnings never contain
// URLs, secrets or other resolved values.
func parseEvents(raw json.RawMessage, lookup LookupFunc, servers map[string]*Server) ([]events.Receiver, []string, error) {
	if s := string(bytes.TrimSpace(raw)); s == "null" {
		return nil, nil, nil
	}
	var entries map[string]json.RawMessage
	if err := json.Unmarshal(raw, &entries); err != nil {
		return nil, nil, fmt.Errorf("%w: events: must be an object of receivers", ErrInvalidConfig)
	}
	var out []events.Receiver
	var warnings []string
	for _, name := range slices.Sorted(maps.Keys(entries)) {
		if !eventNamePattern.MatchString(name) {
			warnings = append(warnings, fmt.Sprintf("events: %q is not a valid receiver name (a-z, 0-9, _ and -, at most 32 characters); it is off", name))
			continue
		}
		r, err := parseReceiver(name, entries[name], lookup)
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("events.%s: %v; it is off", name, err))
			continue
		}
		// A server that does not exist (yet) is no reason to switch the
		// receiver off, but a typo would silently match nothing.
		for _, s := range r.Servers {
			if _, ok := servers[s]; !ok {
				warnings = append(warnings, fmt.Sprintf("events.%s: server %q does not exist", name, s))
			}
		}
		out = append(out, r)
	}
	return out, warnings, nil
}

func parseReceiver(name string, raw json.RawMessage, lookup LookupFunc) (events.Receiver, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		return events.Receiver{}, errors.New("the entry must be an object")
	}
	for _, k := range slices.Sorted(maps.Keys(fields)) {
		if !eventFields[k] {
			return events.Receiver{}, fmt.Errorf("unknown field %q", k)
		}
	}
	r := events.Receiver{Name: name, Timeout: DefaultEventTimeout, Retries: DefaultEventRetries}

	rawURL, err := stringField(fields, "url", lookup)
	if err != nil {
		return r, err
	}
	if r.URL, err = checkEventURL(rawURL); err != nil {
		return r, err
	}
	if r.Secret, err = stringField(fields, "secret", lookup); err != nil {
		return r, err
	}
	if len(r.Secret) < MinEventSecret {
		return r, fmt.Errorf("\"secret\" must have at least %d characters", MinEventSecret)
	}
	if v, ok := fields["events"]; ok {
		var types []string
		if err := json.Unmarshal(v, &types); err != nil || len(types) == 0 {
			return r, errors.New("\"events\" must be a non-empty list of event types")
		}
		for _, t := range types {
			if !events.ValidType(t) {
				return r, fmt.Errorf("unknown event type %q (known: %s)", t, strings.Join(events.Types, ", "))
			}
		}
		slices.Sort(types)
		r.Types = slices.Compact(types)
	}
	if v, ok := fields["bots"]; ok {
		if r.Bots, err = nameList(v, "bots", botNamePattern.MatchString); err != nil {
			return r, err
		}
		if len(r.Types) > 0 && !slices.ContainsFunc(r.Types, events.CarriesBot) {
			return r, errors.New("\"bots\" can never match: the listed event types name no bot (only the unlock events do)")
		}
	}
	if v, ok := fields["servers"]; ok {
		if r.Servers, err = nameList(v, "servers", validServerName); err != nil {
			return r, err
		}
	}
	if v, ok := fields["headers"]; ok {
		if r.Headers, err = parseEventHeaders(v, lookup); err != nil {
			return r, err
		}
	}
	if v, ok := fields["timeoutSeconds"]; ok {
		var n int
		if err := json.Unmarshal(v, &n); err != nil || n < 1 || n > MaxEventTimeoutSeconds {
			return r, fmt.Errorf("\"timeoutSeconds\" must be a whole number from 1 to %d", MaxEventTimeoutSeconds)
		}
		r.Timeout = time.Duration(n) * time.Second
	}
	if v, ok := fields["retries"]; ok {
		var n int
		if err := json.Unmarshal(v, &n); err != nil || n < 0 || n > MaxEventRetries {
			return r, fmt.Errorf("\"retries\" must be a whole number from 0 to %d", MaxEventRetries)
		}
		r.Retries = n
	}
	return r, nil
}

// reservedEventHeaders are the header names a receiver cannot set: the ones
// MCPortal sets itself and the ones that frame the request.
var reservedEventHeaders = map[string]bool{
	"Host": true, "Content-Type": true, "Content-Length": true, "User-Agent": true,
	"Transfer-Encoding": true, "Connection": true, "Keep-Alive": true, "Upgrade": true,
	"Te": true, "Trailer": true, "Expect": true,
}

// reservedHeaderPrefix is the prefix of the headers MCPortal sets
// (X-Mcportal-Signature, -Event and -Delivery), in canonical form.
const reservedHeaderPrefix = "X-Mcportal-"

// parseEventHeaders reads "headers": a non-empty object of header name to
// string, the values with ${VAR} expanded. It returns the headers under their
// canonical names. The errors name the problem and, for a valid name, the
// header; they never contain a value (usually a secret) and never echo an
// invalid name.
func parseEventHeaders(raw json.RawMessage, lookup LookupFunc) (map[string]string, error) {
	in, err := decodeHeaderObject(raw)
	switch {
	case errors.Is(err, errDuplicateKey):
		return nil, errors.New("\"headers\" lists a header name twice (names are not case-sensitive)")
	case err != nil || len(in) == 0:
		return nil, errors.New("\"headers\" must be a non-empty object of header names and string values")
	}
	if len(in) > MaxEventHeaders {
		return nil, fmt.Errorf("\"headers\" has more than %d headers", MaxEventHeaders)
	}
	out := make(map[string]string, len(in))
	for _, name := range slices.Sorted(maps.Keys(in)) {
		if len(name) > MaxEventHeaderName || !validHeaderName(name) {
			return nil, errors.New("\"headers\" has an invalid header name (letters, digits and !#$%&'*+-.^_`|~, at most 64 characters)")
		}
		canon := textproto.CanonicalMIMEHeaderKey(name)
		if reservedEventHeaders[canon] || strings.HasPrefix(canon, reservedHeaderPrefix) {
			return nil, fmt.Errorf("header %q is set by MCPortal and cannot be overridden", canon)
		}
		if _, dup := out[canon]; dup {
			return nil, fmt.Errorf("header %q is listed twice (names are not case-sensitive)", canon)
		}
		var s string
		if err := json.Unmarshal(in[name], &s); err != nil || s == "" {
			return nil, fmt.Errorf("header %q must have a non-empty string value", canon)
		}
		v, err := Expand(s, lookup)
		if err != nil {
			if mv, ok := errors.AsType[*MissingVarError](err); ok {
				return nil, fmt.Errorf("header %q: %w", canon, mv)
			}
			return nil, fmt.Errorf("header %q: invalid ${...} expression", canon)
		}
		switch {
		case v == "":
			return nil, fmt.Errorf("header %q is empty", canon)
		case len(v) > MaxEventHeaderValue:
			return nil, fmt.Errorf("header %q is longer than %d bytes", canon, MaxEventHeaderValue)
		case strings.ContainsFunc(v, func(r rune) bool { return r < ' ' && r != '\t' || r == 0x7f }):
			return nil, fmt.Errorf("header %q contains a control character (a line break, for example, from a secret file)", canon)
		case v != strings.Trim(v, " \t"):
			return nil, fmt.Errorf("header %q must not start or end with a space", canon)
		}
		out[canon] = v
	}
	return out, nil
}

var errDuplicateKey = errors.New("duplicate key")

// decodeHeaderObject reads a JSON object of name to raw value. Unlike
// json.Unmarshal into a map, which keeps the last of two equal keys without a
// word, it refuses an object that lists a name twice.
func decodeHeaderObject(raw json.RawMessage) (map[string]json.RawMessage, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return nil, errors.New("not an object")
	}
	out := map[string]json.RawMessage{}
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		name, _ := tok.(string)
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			return nil, err
		}
		if _, dup := out[name]; dup {
			return nil, errDuplicateKey
		}
		out[name] = v
	}
	// The closing brace; raw is one JSON value, so nothing follows it.
	if _, err := dec.Token(); err != nil {
		return nil, err
	}
	return out, nil
}

// validHeaderName reports whether s is an HTTP field name (an RFC 9110 token).
func validHeaderName(s string) bool {
	if s == "" {
		return false
	}
	for i := range len(s) {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case strings.ContainsRune("!#$%&'*+-.^_`|~", rune(c)):
		default:
			return false
		}
	}
	return true
}

// nameList reads a filter list: a non-empty list of valid names without
// duplicates, returned sorted. The error names the field and the problem,
// never a value.
func nameList(raw json.RawMessage, field string, valid func(string) bool) ([]string, error) {
	var names []string
	if err := json.Unmarshal(raw, &names); err != nil || len(names) == 0 {
		return nil, fmt.Errorf("%q must be a non-empty list of names", field)
	}
	slices.Sort(names)
	if len(slices.Compact(slices.Clone(names))) != len(names) {
		return nil, fmt.Errorf("%q must not list a name twice", field)
	}
	if slices.ContainsFunc(names, func(n string) bool { return !valid(n) }) {
		return nil, fmt.Errorf("%q has an empty or invalid name", field)
	}
	return names, nil
}

// stringField reads a required string field and substitutes ${VAR}. The
// error never contains the value.
func stringField(fields map[string]json.RawMessage, key string, lookup LookupFunc) (string, error) {
	v, ok := fields[key]
	if !ok {
		return "", fmt.Errorf("missing %q", key)
	}
	var s string
	if err := json.Unmarshal(v, &s); err != nil || s == "" {
		return "", fmt.Errorf("%q must be a non-empty string", key)
	}
	out, err := Expand(s, lookup)
	if err != nil {
		if mv, ok := errors.AsType[*MissingVarError](err); ok {
			return "", fmt.Errorf("%q: %w", key, mv)
		}
		return "", fmt.Errorf("%q: invalid ${...} expression", key)
	}
	if out == "" {
		return "", fmt.Errorf("%q is empty", key)
	}
	return out, nil
}

// checkEventURL accepts https, or http for a loopback host only: the
// signature protects the body, not the privacy of the events on the way.
func checkEventURL(s string) (string, error) {
	u, err := url.Parse(s)
	if err != nil || u.Host == "" || u.Hostname() == "" {
		return "", errors.New("\"url\" is not a valid absolute URL")
	}
	switch {
	case u.User != nil:
		return "", errors.New("\"url\" must not contain credentials; the events are signed")
	case u.Fragment != "":
		return "", errors.New("\"url\" must not contain a fragment")
	case u.Scheme == "https":
	case u.Scheme == "http" && loopbackHost(u.Hostname()):
	case u.Scheme == "http":
		return "", errors.New("\"url\" must use https (http is only accepted for localhost)")
	default:
		return "", errors.New("\"url\" must use https")
	}
	return u.String(), nil
}

func loopbackHost(h string) bool {
	if strings.EqualFold(h, "localhost") {
		return true
	}
	ip, err := netip.ParseAddr(h)
	return err == nil && ip.IsLoopback()
}
