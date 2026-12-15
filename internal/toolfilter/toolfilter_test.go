package toolfilter

import "testing"

func TestAllowed(t *testing.T) {
	tests := []struct {
		name        string
		allow, deny []string
		tool        string
		want        bool
	}{
		{name: "no lists", tool: "x", want: true},
		{name: "exact allow", allow: []string{"read"}, tool: "read", want: true},
		{name: "not in allow", allow: []string{"read"}, tool: "write", want: false},
		{name: "prefix allow", allow: []string{"get_*"}, tool: "get_item", want: true},
		{name: "prefix is not substring", allow: []string{"get_*"}, tool: "xget_item", want: false},
		{name: "deny wins", allow: []string{"*"}, deny: []string{"delete_*"}, tool: "delete_all", want: false},
		{name: "deny exact only", deny: []string{"delete"}, tool: "delete_all", want: true},
		{name: "star denies all", deny: []string{"*"}, tool: "any", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := New(tt.allow, tt.deny).Allowed(tt.tool); got != tt.want {
				t.Errorf("New(%q, %q).Allowed(%q) = %v, want %v", tt.allow, tt.deny, tt.tool, got, tt.want)
			}
		})
	}
}

func TestNilFilterAllowsAll(t *testing.T) {
	var f *Filter
	if !f.Allowed("anything") {
		t.Error("(*Filter)(nil).Allowed(\"anything\") = false, want true")
	}
}

func TestAnd(t *testing.T) {
	server := New(nil, []string{"get_secret"})
	bot := New([]string{"get_*", "echo"}, []string{"get_other"})
	both := server.And(bot)
	for tool, want := range map[string]bool{
		"echo":       true,  // both allow it
		"get_item":   true,  // both allow it
		"get_secret": false, // the server denies it, the bot's allow list does not bring it back
		"get_other":  false, // the bot denies it
		"delete":     false, // not in the bot's allow list
	} {
		if got := both.Allowed(tool); got != want {
			t.Errorf("server.And(bot).Allowed(%q) = %v, want %v", tool, got, want)
		}
	}
	// Neither filter changes, and And is the same from both sides.
	if !server.Allowed("delete") || !bot.Allowed("echo") || server.Allowed("get_secret") {
		t.Error("And changed one of its filters")
	}
	if got := bot.And(server); got.Allowed("get_secret") || !got.Allowed("echo") {
		t.Error("bot.And(server) differs from server.And(bot)")
	}
	// A chain keeps every filter.
	third := New(nil, []string{"echo"})
	if chain := server.And(bot).And(third); chain.Allowed("echo") || !chain.Allowed("get_item") {
		t.Error("a third filter is not applied")
	}
	// nil is "allow everything".
	var none *Filter
	if got := none.And(bot); got != bot {
		t.Error("nil.And(f) is not f")
	}
	if got := bot.And(nil); got != bot {
		t.Error("f.And(nil) is not f")
	}
	if !none.And(nil).Allowed("x") {
		t.Error("nil.And(nil) does not allow everything")
	}
}
