package config

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
)

// Access states of an AccessSummary.
const (
	AccessOK           = "ok"           // a role (or the defaultRole) decides
	AccessUnrestricted = "unrestricted" // no entry, no defaultRole: every server
	AccessLegacy       = "legacy"       // the entry lists its servers itself
	AccessError        = "error"        // the bot gets no server at all
)

// maxAccessDetail is the most bytes of the text of a change.
const maxAccessDetail = 500

// AccessSummary is what the config gives one bot, kept for the audit: names
// only, plus hashes of the patterns and of the label values so that a change
// of those is noticed without being stored. The reason of an error is not
// part of it (it can quote the config).
type AccessSummary struct {
	// Role is the role of the bot; "" if it has none.
	Role string `json:"role"`
	// State is one of the Access constants.
	State string `json:"state"`
	// Servers are the servers the bot may use, sorted.
	Servers []string `json:"servers"`
	// Tools maps each allowed server that has a tool filter of a role or of
	// the entry to a hash of its patterns.
	Tools map[string]string `json:"tools"`
	// Labels maps each label key to a hash of key and value.
	Labels map[string]string `json:"labels"`
}

// Summary returns the access of bot to servers (the names of the servers of
// the config), from the config alone: never from a request.
func (a *Access) Summary(bot string, servers []string) AccessSummary {
	s := AccessSummary{Servers: []string{}, Tools: map[string]string{}, Labels: map[string]string{}}
	v := a.View(bot)
	s.Role = v.Role
	switch {
	case v.Error != "":
		s.State = AccessError
		return s
	case v.Unrestricted:
		s.State = AccessUnrestricted
	case v.Legacy:
		s.State = AccessLegacy
	default:
		s.State = AccessOK
	}
	for _, name := range slices.Sorted(slices.Values(servers)) {
		if !a.Decide(bot, name).Allowed {
			continue
		}
		s.Servers = append(s.Servers, name)
		var b strings.Builder
		for _, src := range a.ToolSources(bot, name) {
			// Length-prefixed, so that no pattern can pose as the next field.
			fmt.Fprintf(&b, "%d:%s|allow", len(src.Origin), src.Origin)
			for _, p := range src.Allow {
				fmt.Fprintf(&b, " %d:%s", len(p), p)
			}
			b.WriteString("|deny")
			for _, p := range src.Deny {
				fmt.Fprintf(&b, " %d:%s", len(p), p)
			}
			b.WriteString("\n")
		}
		if b.Len() > 0 {
			s.Tools[name] = hashOf(b.String())
		}
	}
	if _, labels, err := a.Vars(bot); err == nil {
		for k, val := range labels {
			s.Labels[k] = hashOf(fmt.Sprintf("%d:%s=%s", len(k), k, val))
		}
	}
	return s
}

func hashOf(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// Encode returns the canonical form of s (what is stored) and its fingerprint,
// the SHA-256 of that form.
func (s AccessSummary) Encode() (canonical, fingerprint string) {
	b, err := json.Marshal(s) // maps are written in key order
	if err != nil {
		panic(err) // a struct of strings and maps of strings
	}
	return string(b), hashOf(string(b))
}

// DecodeAccessSummary reads what Encode returned.
func DecodeAccessSummary(canonical string) (AccessSummary, error) {
	var s AccessSummary
	if err := json.Unmarshal([]byte(canonical), &s); err != nil {
		return AccessSummary{}, fmt.Errorf("read access summary: %w", err)
	}
	return s, nil
}

// Describe is the one-line summary of s, for the operator: no values.
func (s AccessSummary) Describe() string {
	var b strings.Builder
	role := s.Role
	if role == "" {
		role = "-"
	}
	fmt.Fprintf(&b, "role %s, %s, servers %s", role, s.State, joinNames(s.Servers))
	if len(s.Tools) > 0 {
		fmt.Fprintf(&b, ", tool filters on %s", joinNames(slices.Sorted(maps.Keys(s.Tools))))
	}
	if len(s.Labels) > 0 {
		fmt.Fprintf(&b, ", labels %s", joinNames(slices.Sorted(maps.Keys(s.Labels))))
	}
	return b.String()
}

func joinNames(names []string) string {
	if len(names) == 0 {
		return "-"
	}
	return strings.Join(names, ",")
}

// Diff says what changed from old to s, in names only, for example
// "role dev -> ops; servers +a,b -c; tool filters changed: botshare; labels
// changed: team". It is capped at 500 bytes ("... (+N)" for the rest). The
// result is empty if nothing in it changed.
func (s AccessSummary) Diff(old AccessSummary) string {
	var parts []string
	if old.Role != s.Role {
		parts = append(parts, fmt.Sprintf("role %s -> %s", dash(old.Role), dash(s.Role)))
	}
	if old.State != s.State {
		parts = append(parts, fmt.Sprintf("state %s -> %s", dash(old.State), dash(s.State)))
	}
	added, removed := setDiff(old.Servers, s.Servers)
	if len(added)+len(removed) > 0 {
		p := "servers"
		if len(added) > 0 {
			p += " +" + strings.Join(added, ",")
		}
		if len(removed) > 0 {
			p += " -" + strings.Join(removed, ",")
		}
		parts = append(parts, p)
	}
	if c := changedKeys(old.Tools, s.Tools); len(c) > 0 {
		parts = append(parts, "tool filters changed: "+strings.Join(c, ","))
	}
	if c := changedKeys(old.Labels, s.Labels); len(c) > 0 {
		parts = append(parts, "labels changed: "+strings.Join(c, ","))
	}
	return capDetail(strings.Join(parts, "; "))
}

func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// setDiff returns what is in cur and not in old (added) and the reverse.
func setDiff(old, cur []string) (added, removed []string) {
	for _, n := range cur {
		if !slices.Contains(old, n) {
			added = append(added, n)
		}
	}
	for _, n := range old {
		if !slices.Contains(cur, n) {
			removed = append(removed, n)
		}
	}
	return added, removed
}

// changedKeys returns the sorted keys that are in only one of a and b or whose
// hash differs.
func changedKeys(a, b map[string]string) []string {
	var out []string
	for k, v := range a {
		if w, ok := b[k]; !ok || w != v {
			out = append(out, k)
		}
	}
	for k := range b {
		if _, ok := a[k]; !ok {
			out = append(out, k)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// capDetail keeps at most maxAccessDetail bytes: the text is cut at a rune
// boundary and ends in "... (+N)", N being the bytes left out.
func capDetail(s string) string {
	if len(s) <= maxAccessDetail {
		return s
	}
	for cut := maxAccessDetail; cut > 0; cut-- {
		suffix := fmt.Sprintf("... (+%d)", len(s)-cut)
		if isRuneStart(s[cut]) && cut+len(suffix) <= maxAccessDetail {
			return s[:cut] + suffix
		}
	}
	return ""
}

func isRuneStart(b byte) bool { return b&0xC0 != 0x80 }
