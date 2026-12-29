package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"github.com/WackEarl/mcportal/internal/toolfilter"
)

// Limits of "redactResults".
const (
	maxRedactRules  = 32
	maxRedactFields = 64
)

// RedactRule says which fields are redacted in the results of which tools.
type RedactRule struct {
	Tools  []string // patterns as in allowTools
	Fields []string
}

// RedactFields returns the names of the fields that are redacted in the results
// of tool: those of every rule that matches it, nil if none does.
func (s *Server) RedactFields(tool string) []string {
	if s == nil {
		return nil
	}
	var out []string
	for _, r := range s.RedactResults {
		if toolfilter.MatchAny(r.Tools, tool) {
			out = append(out, r.Fields...)
		}
	}
	return out
}

// parseRedactResults reads "redactResults" of a server: null (off) or a list of
// {"tools": [...], "fields": [...]}. It is strict, because a mistake must not
// let a value through that the operator wanted redacted: anything else, also a
// pattern or a name that can never match, is an error, which puts the server
// out of service. The errors name the problem, not the values.
func parseRedactResults(raw json.RawMessage) ([]RedactRule, error) {
	raw = bytes.TrimSpace(raw)
	if string(raw) == "null" {
		return nil, nil
	}
	var list []json.RawMessage
	if err := json.Unmarshal(raw, &list); err != nil {
		return nil, errors.New(`must be a list of objects with "tools" and "fields"`)
	}
	if len(list) == 0 || len(list) > maxRedactRules {
		return nil, errors.New("must have 1 to 32 rules")
	}
	out := make([]RedactRule, 0, len(list))
	for _, item := range list {
		r, err := parseRedactRule(item)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, nil
}

func parseRedactRule(raw json.RawMessage) (r RedactRule, err error) {
	fields, err := decodeHeaderObject(raw)
	switch {
	case errors.Is(err, errDuplicateKey):
		return r, errors.New("a field of a rule is listed twice")
	case err != nil:
		return r, errors.New(`a rule must be an object with "tools" and "fields"`)
	}
	for k := range fields {
		if k != "tools" && k != "fields" {
			return r, errors.New(`unknown field in a rule (only "tools" and "fields")`)
		}
	}
	if r.Tools, err = redactNames(fields["tools"]); err != nil {
		return r, errors.New(`"tools" of a rule must be a list of tool names, not empty, without spaces around a name`)
	}
	for _, t := range r.Tools {
		if strings.Contains(strings.TrimSuffix(t, "*"), "*") {
			return r, errors.New(`"tools" of a rule: "*" is only allowed at the end of a name`)
		}
	}
	if r.Fields, err = redactNames(fields["fields"]); err != nil || len(r.Fields) > maxRedactFields {
		return r, errors.New(`"fields" of a rule must be a list of 1 to 64 field names, without spaces around a name`)
	}
	return r, nil
}

// redactNames reads a list of at least one name. The elements are read as
// pointers, because null would otherwise be read as "".
func redactNames(raw json.RawMessage) ([]string, error) {
	errList := errors.New("not a list of names")
	var list []*string
	if err := json.Unmarshal(raw, &list); err != nil || len(list) == 0 {
		return nil, errList
	}
	out := make([]string, 0, len(list))
	for _, s := range list {
		if s == nil || *s == "" || strings.TrimSpace(*s) != *s {
			return nil, errList
		}
		out = append(out, *s)
	}
	return out, nil
}

func redactResultsEqual(a, b []RedactRule) bool {
	return slices.EqualFunc(a, b, func(x, y RedactRule) bool {
		return slices.Equal(x.Tools, y.Tools) && slices.Equal(x.Fields, y.Fields)
	})
}
