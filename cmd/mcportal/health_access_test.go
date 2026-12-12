package main

import (
	"encoding/json"
	"slices"
	"testing"
)

// /hub hides servers that are not on a bot's list "so
// that the list cannot be used to find out which servers exist". /health with
// the same bot token lists every server with its status and config error.
func TestHealthEndpointHonoursTheBotsAccessList(t *testing.T) {
	_, base, _ := startServe(t, writeConfig(t, `{"mcpServers": {"alpha": {"command": "x"}, "secret": {"command": "y"}},
		"bots": {"test-bot": {"servers": ["alpha"]}}}`))
	code, body := get(t, base+"/health", "Bearer "+botToken(t))
	if code != 200 {
		t.Fatalf("GET /health with a token = %d %q, want 200", code, body)
	}
	var got struct{ Servers []struct{ Name string } }
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, s := range got.Servers {
		names = append(names, s.Name)
	}
	if want := []string{"alpha"}; !slices.Equal(names, want) {
		t.Errorf("GET /health for test-bot lists servers %v, want %v (only those on its list)", names, want)
	}
}
