package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/netip"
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
)

// eventNamePattern is the pattern of receiver names; they appear in metrics
// and logs.
var eventNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)

var eventFields = map[string]bool{"url": true, "secret": true, "events": true, "bots": true, "servers": true, "timeoutSeconds": true, "retries": true}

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
