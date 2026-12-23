package main

import (
	"fmt"

	"github.com/WackEarl/mcportal/internal/config"
)

// templateNotes tells, for each template server (one with ${bot.…}
// references), how many of the bots that have an entry in the config resolve
// to how many instances, and which of them cannot be resolved (a file that is
// missing, a label that is not set). Bots without an entry are not known
// here: they are resolved when they call. The notes name bots and files, never
// a value.
func templateNotes(cfg *config.Config) []string {
	var out []string
	for _, name := range cfg.Names() {
		s := cfg.Servers[name]
		if !s.PerBot || s.Error != "" {
			continue
		}
		hashes := map[string]struct{}{}
		bots := 0
		var failed []string
		for _, bot := range cfg.Access.Bots() {
			if !cfg.Access.Allows(bot, name) {
				continue
			}
			bots++
			role, labels, err := cfg.Access.Vars(bot)
			var inst *config.Server
			if err == nil {
				inst, _, err = s.ForBot(config.BotVars{Name: bot, Role: role, Labels: labels})
			}
			if err != nil {
				failed = append(failed, fmt.Sprintf("server %q: bot %s cannot be resolved: %v", name, bot, err))
				continue
			}
			hashes[inst.StartHash()] = struct{}{}
		}
		if bots == 0 {
			out = append(out, fmt.Sprintf("server %q is a template: no bot with an entry in the config uses it (the other bots are resolved when they call)", name))
			continue
		}
		out = append(out, fmt.Sprintf("server %q is a template: %d bots resolve to %d instances", name, bots, len(hashes)))
		out = append(out, failed...)
	}
	return out
}
