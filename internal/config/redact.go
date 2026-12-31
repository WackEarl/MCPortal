package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"github.com/WackEarl/mcportal/internal/toolfilter"
)

// Limits of "redactResults" and "omitResultFields".
const (
	maxFieldRules = 32
	maxFieldNames = 64
)

// FieldRule names fields in the results of some tools, for "redactResults" and
// "omitResultFields".
type FieldRule struct {
	Tools  []string // patterns as in allowTools
	Fields []string
}

// RedactFields returns the names of the fields that are redacted in the results
// of tool: those of every rule that matches it, nil if none does.
func (s *Server) RedactFields(tool string) []string {
	if s == nil {
		return nil
	}
	return ruleFields(s.RedactResults, tool)
}

// OmitFields returns the names of the fields that are left out of the results of
// tool: those of every rule that matches it, nil if none does.
func (s *Server) OmitFields(tool string) []string {
	if s == nil {
		return nil
	}
	return ruleFields(s.OmitResultFields, tool)
}

func ruleFields(rules []FieldRule, tool string) []string {
	var out []string
	for _, r := range rules {
		if toolfilter.MatchAny(r.Tools, tool) {
			out = append(out, r.Fields...)
		}
	}
	return out
}

// parseFieldRules reads "redactResults" or "omitResultFields" of a server: null
// (off) or a list of {"tools": [...], "fields": [...]}. It is strict, because a
// mistake must not let a value through that the operator wanted redacted:
// anything else, also a pattern or a name that can never match, is an error,
// which puts the server out of service. The errors name the problem, not the values.
func parseFieldRules(raw json.RawMessage) ([]FieldRule, error) {
	raw = bytes.TrimSpace(raw)
	if string(raw) == "null" {
		return nil, nil
	}
	var list []json.RawMessage
	if err := json.Unmarshal(raw, &list); err != nil {
		return nil, errors.New(`must be a list of objects with "tools" and "fields"`)
	}
	if len(list) == 0 || len(list) > maxFieldRules {
		return nil, errors.New("must have 1 to 32 rules")
	}
	out := make([]FieldRule, 0, len(list))
	for _, item := range list {
		r, err := parseFieldRule(item)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, nil
}

func parseFieldRule(raw json.RawMessage) (r FieldRule, err error) {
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
	if r.Tools, err = ruleNames(fields["tools"]); err != nil {
		return r, errors.New(`"tools" of a rule must be a list of tool names, not empty, without spaces around a name`)
	}
	if !validToolPatterns(r.Tools) {
		return r, errors.New(`"tools" of a rule ` + invalidToolPattern)
	}
	if r.Fields, err = ruleNames(fields["fields"]); err != nil || len(r.Fields) > maxFieldNames {
		return r, errors.New(`"fields" of a rule must be a list of 1 to 64 field names, without spaces around a name`)
	}
	return r, nil
}

// ruleNames reads a list of at least one name. The elements are read as
// pointers, because null would otherwise be read as "".
func ruleNames(raw json.RawMessage) ([]string, error) {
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

func fieldRulesEqual(a, b []FieldRule) bool {
	return slices.EqualFunc(a, b, func(x, y FieldRule) bool {
		return slices.Equal(x.Tools, y.Tools) && slices.Equal(x.Fields, y.Fields)
	})
}
