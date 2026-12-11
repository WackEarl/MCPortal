package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
)

// ProvisionBot is one entry of "provision.bots": a bot whose token MCPortal
// creates at start from a file.
type ProvisionBot struct {
	// Name is the bot name.
	Name string
	// TokenFile is the absolute path of the file with the bot's token. The
	// path is not a secret; the content is.
	TokenFile string
}

// provisionFields are the fields of the top-level "provision" object, and
// provisionBotFields those of one entry in "provision.bots".
var (
	provisionFields    = map[string]bool{"bots": true}
	provisionBotFields = map[string]bool{"tokenFile": true}
)

// parseProvision reads the top-level "provision" object. The object itself
// and the "bots" object must be objects (otherwise the whole file is
// invalid and a reload keeps the previous one); a problem inside one entry
// leaves that bot unprovisioned with a warning. Warnings never contain
// values, and the files are not read here.
func parseProvision(raw json.RawMessage) ([]ProvisionBot, []string, error) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil {
		return nil, nil, fmt.Errorf("%w: provision: must be an object", ErrInvalidConfig)
	}
	var warnings []string
	for _, k := range slices.Sorted(maps.Keys(top)) {
		if !provisionFields[k] {
			warnings = append(warnings, fmt.Sprintf("provision: field %q is ignored", k))
		}
	}
	rawBots, ok := top["bots"]
	if !ok {
		return nil, warnings, nil
	}
	var entries map[string]json.RawMessage
	if err := json.Unmarshal(rawBots, &entries); err != nil {
		return nil, nil, fmt.Errorf("%w: provision.bots: must be an object of bot names", ErrInvalidConfig)
	}
	var out []ProvisionBot
	for _, name := range slices.Sorted(maps.Keys(entries)) {
		if !botNamePattern.MatchString(name) {
			warnings = append(warnings, fmt.Sprintf("provision.bots: %q is not a valid bot name (a-z, 0-9, _ and -, at most 64 characters); it is not provisioned", name))
			continue
		}
		bot, err := parseProvisionBot(name, entries[name])
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("provision.bots.%s: %v; it is not provisioned", name, err))
			continue
		}
		out = append(out, bot)
	}
	return out, warnings, nil
}

func parseProvisionBot(name string, raw json.RawMessage) (ProvisionBot, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		return ProvisionBot{}, errors.New("the entry must be an object with \"tokenFile\"")
	}
	for _, k := range slices.Sorted(maps.Keys(fields)) {
		if !provisionBotFields[k] {
			return ProvisionBot{}, fmt.Errorf("unknown field %q", k)
		}
	}
	rawPath, ok := fields["tokenFile"]
	if !ok {
		return ProvisionBot{}, errors.New("missing \"tokenFile\"")
	}
	var path string
	if err := json.Unmarshal(rawPath, &path); err != nil {
		return ProvisionBot{}, errors.New("\"tokenFile\" must be a string")
	}
	if strings.TrimSpace(path) == "" {
		return ProvisionBot{}, errors.New("\"tokenFile\" is empty")
	}
	return ProvisionBot{Name: name, TokenFile: path}, nil
}
