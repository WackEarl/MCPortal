package auth

import (
	"strings"
	"testing"
)

func TestBotContext(t *testing.T) {
	if _, ok := Bot(t.Context()); ok {
		t.Error("Bot(empty ctx) ok = true")
	}
	if bot, ok := Bot(WithBot(t.Context(), "alpha")); !ok || bot != "alpha" {
		t.Errorf("Bot() = %q, %v, want alpha", bot, ok)
	}
	if _, ok := Bot(WithBot(t.Context(), "")); ok {
		t.Error("Bot(empty name) ok = true")
	}
}

func TestValidBotName(t *testing.T) {
	for name, want := range map[string]bool{
		"alpha": true, "a-1_b": true, "0": true, strings.Repeat("a", 64): true,
		"": false, "Alpha": false, "-a": false, "a b": false, strings.Repeat("a", 65): false, "a.b": false,
	} {
		if got := ValidBotName(name); got != want {
			t.Errorf("ValidBotName(%q) = %v, want %v", name, got, want)
		}
	}
}
