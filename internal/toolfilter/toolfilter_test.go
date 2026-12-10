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
