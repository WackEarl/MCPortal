// Package auth authenticates bots. The bot name travels in the request
// context, the only context value MCPortal uses.
package auth

import (
	"context"
	"regexp"
)

type botKey struct{}

// WithBot returns ctx carrying the authenticated bot name.
func WithBot(ctx context.Context, bot string) context.Context {
	return context.WithValue(ctx, botKey{}, bot)
}

// Bot returns the authenticated bot name of the request.
func Bot(ctx context.Context) (string, bool) {
	bot, ok := ctx.Value(botKey{}).(string)
	return bot, ok && bot != ""
}

// botName is the pattern of bot names: lowercase letters, digits, "_" and
// "-", starting with a letter or digit, at most 64 characters. approk's
// unlock action uses the same pattern.
var botName = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)

// ValidBotName reports whether name is a valid bot name.
func ValidBotName(name string) bool { return botName.MatchString(name) }
