package config

import (
	"maps"
	"reflect"
	"slices"

	"github.com/WackEarl/mcportal/internal/packages"
)

// ChangeKind describes what a reload does with one server.
type ChangeKind string

// Change kinds.
const (
	Added   ChangeKind = "added"
	Removed ChangeKind = "removed"
	// Restart: start parameters changed; the server is restarted.
	Restart ChangeKind = "restart"
	// Update: only settings that take effect without a restart changed.
	Update ChangeKind = "update"
)

// Change is the reload decision for one server. Fields lists the changed
// field names (never values).
type Change struct {
	Name   string
	Kind   ChangeKind
	Fields []string
}

// Diff compares two configs per server. Unchanged servers are omitted. The
// result is sorted by name.
func Diff(oldCfg, newCfg *Config) []Change {
	var out []Change
	names := map[string]bool{}
	for n := range oldCfg.Servers {
		names[n] = true
	}
	for n := range newCfg.Servers {
		names[n] = true
	}
	for _, n := range slices.Sorted(maps.Keys(names)) {
		o, okOld := oldCfg.Servers[n]
		c, okNew := newCfg.Servers[n]
		switch {
		case !okOld:
			out = append(out, Change{Name: n, Kind: Added})
		case !okNew:
			out = append(out, Change{Name: n, Kind: Removed})
		default:
			if ch, changed := diffServer(o, c); changed {
				out = append(out, ch)
			}
		}
	}
	return out
}

func diffServer(o, c *Server) (Change, bool) {
	ch := Change{Name: c.Name, Kind: Update}
	add := func(field string, changed bool) {
		if changed {
			ch.Fields = append(ch.Fields, field)
		}
	}
	add("type", o.Kind != c.Kind)
	add("command", o.Command != c.Command)
	add("package", !packageEqual(o.Package, c.Package))
	add("args", !slices.Equal(o.Args, c.Args))
	add("env", !maps.Equal(o.Env, c.Env))
	add("url", o.URL != c.URL)
	add("headers", !maps.Equal(o.Headers, c.Headers))
	add("error", o.Error != c.Error)
	add("sandbox", !sandboxEqual(o.Sandbox, c.Sandbox))
	add("download", !downloadEqual(o.Download, c.Download))
	add("wake.containers", !slices.Equal(wakeContainers(o), wakeContainers(c)))
	if len(ch.Fields) > 0 {
		ch.Kind = Restart
	}
	add("allowTools", !slices.Equal(o.AllowTools, c.AllowTools))
	add("denyTools", !slices.Equal(o.DenyTools, c.DenyTools))
	add("unlock", !unlockEqual(o.Unlock, c.Unlock))
	add("rateLimit", !maps.Equal(o.RateLimits, c.RateLimits))
	add("pinTools", o.PinTools != c.PinTools)
	add("secretScan", !secretScanEqual(o.SecretScan, c.SecretScan))
	add("redactResults", !fieldRulesEqual(o.RedactResults, c.RedactResults))
	add("omitResultFields", !fieldRulesEqual(o.OmitResultFields, c.OmitResultFields))
	add("idleMinutes", o.IdleMinutes != c.IdleMinutes)
	add("description", o.Description != c.Description)
	add("wake", !wakeSettingsEqual(o.Wake, c.Wake))
	return ch, len(ch.Fields) > 0
}

func unlockEqual(a, b *Unlock) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.MaxMinutes == b.MaxMinutes && a.ToolLimit() == b.ToolLimit() && a.LockUnlessReadOnly == b.LockUnlessReadOnly && slices.Equal(a.Tools, b.Tools) && reflect.DeepEqual(a.Rules, b.Rules)
}

// wakeSettingsEqual compares the wake settings that take effect without a
// restart (conflicting containers, ready timeout and idle time).
func wakeSettingsEqual(a, b *Wake) bool {
	if a == nil || b == nil {
		return true // presence is part of the containers comparison
	}
	return slices.Equal(a.ConflictsWith, b.ConflictsWith) && a.ReadyTimeout == b.ReadyTimeout && a.IdleMinutes == b.IdleMinutes
}

func sandboxEqual(a, b *Sandbox) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func packageEqual(a, b *packages.Ref) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}
