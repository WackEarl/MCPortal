package config

import "testing"

// The tool list that is saved for a server belongs to the logical server: all
// instances of a template key it with the hash of the template, while their
// start hashes differ.
func TestBotVarsSnapshotBelongsToTheLogicalServer(t *testing.T) {
	dir := t.TempDir()
	tmpl := parseServerJSON(t, dir, `"url": "http://UP/mcp?user=${bot.name}"`, nil)
	if !tmpl.PerBot {
		t.Fatal("the server is no template")
	}
	gary, _, err := tmpl.ForBot(BotVars{Name: "gary", Role: "dev"})
	if err != nil {
		t.Fatal(err)
	}
	hiwy, _, err := tmpl.ForBot(hiwyVars)
	if err != nil {
		t.Fatal(err)
	}
	if gary.StartHash() == hiwy.StartHash() {
		t.Fatal("the instances of two bots have the same start hash")
	}
	for name, inst := range map[string]*Server{"gary": gary, "hiwy": hiwy} {
		if got := inst.SnapshotHash(); got != tmpl.StartHash() {
			t.Errorf("SnapshotHash() of %s = %q, want the hash of the template %q", name, got, tmpl.StartHash())
		}
	}
	plain := parseServerJSON(t, dir, `"url": "http://UP/mcp"`, nil)
	if plain.SnapshotHash() != plain.StartHash() {
		t.Error("a server without bot variables keys its snapshot with its start hash")
	}
}
