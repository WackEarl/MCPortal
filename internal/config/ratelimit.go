package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
)

// Limits of the call limits ("rateLimit").
const (
	// MaxRateCalls is the largest number of calls of one limit. It also bounds
	// the memory the counter of one bot and tool needs.
	MaxRateCalls = 1000
	// MaxRateMinutes is the longest window of a limit (one week).
	MaxRateMinutes = 7 * 24 * 60
)

// Rate is the call limit of one tool: at most Calls calls of one bot within
// any Window.
type Rate struct {
	Calls  int
	Window time.Duration
}

// RateLimit returns the call limit of tool, if the server has one. The tool is
// matched by its exact name.
func (s *Server) RateLimit(tool string) (Rate, bool) {
	r, ok := s.RateLimits[tool]
	return r, ok
}

// rateLimitKey reports whether a server field is a misspelling of "rateLimit".
// A limit that silently does not apply would leave the tool unlimited, so such
// a field puts the server out of service instead of only warning.
func rateLimitKey(field string) bool {
	if field == "rateLimit" {
		return false
	}
	n := strings.NewReplacer("_", "", "-", "").Replace(strings.ToLower(field))
	return n == "ratelimit" || n == "ratelimits"
}

// parseRateLimit reads "rateLimit" of a server: tool name to {calls,
// perMinutes}. It is strict, because a mistake must not leave a tool without
// the limit the operator asked for: anything but a non-empty object of exact
// tool names with a valid limit each (unknown fields, a tool listed twice, a
// pattern, calls or perMinutes missing or out of range) is an error, which
// puts the server out of service. The errors name the problem, not the values.
func parseRateLimit(raw json.RawMessage) (map[string]Rate, error) {
	perTool, err := decodeHeaderObject(bytes.TrimSpace(raw))
	switch {
	case errors.Is(err, errDuplicateKey):
		return nil, errors.New("a tool is listed twice")
	case err != nil:
		return nil, errors.New("must be an object of tool names, each with \"calls\" and \"perMinutes\"")
	case len(perTool) == 0:
		return nil, errors.New("must list at least one tool")
	}
	out := make(map[string]Rate, len(perTool))
	for _, tool := range slices.Sorted(maps.Keys(perTool)) {
		if tool == "" || len(tool) > 128 || strings.Contains(tool, "*") {
			return nil, errors.New("the keys must be exact tool names (at most 128 bytes, no \"*\")")
		}
		r, err := parseRate(perTool[tool])
		if err != nil {
			return nil, fmt.Errorf("a limit: %w", err)
		}
		out[tool] = r
	}
	return out, nil
}

func parseRate(raw json.RawMessage) (Rate, error) {
	fields, err := decodeHeaderObject(bytes.TrimSpace(raw))
	switch {
	case errors.Is(err, errDuplicateKey):
		return Rate{}, errors.New("a field is listed twice")
	case err != nil:
		return Rate{}, errors.New("must be an object with \"calls\" and \"perMinutes\"")
	}
	for k := range fields {
		if k != "calls" && k != "perMinutes" {
			return Rate{}, errors.New("unknown field (only \"calls\" and \"perMinutes\")")
		}
	}
	calls, err := intField(fields, "calls", 1, MaxRateCalls)
	if err != nil {
		return Rate{}, err
	}
	minutes, err := intField(fields, "perMinutes", 1, MaxRateMinutes)
	if err != nil {
		return Rate{}, err
	}
	return Rate{Calls: calls, Window: time.Duration(minutes) * time.Minute}, nil
}

// intField reads a required whole number in [lo, hi]. 3.0 and 3e0 are numbers
// of the JSON grammar but are refused: the field is an integer.
func intField(fields map[string]json.RawMessage, name string, lo, hi int) (int, error) {
	raw, ok := fields[name]
	if !ok {
		return 0, fmt.Errorf("%q is missing", name)
	}
	var n int
	if err := json.Unmarshal(raw, &n); err != nil || n < lo || n > hi {
		return 0, fmt.Errorf("%q must be an integer from %d to %d", name, lo, hi)
	}
	return n, nil
}
