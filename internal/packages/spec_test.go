package packages

import (
	"errors"
	"testing"
)

func TestParseSpec(t *testing.T) {
	tests := []struct {
		in      string
		want    Spec
		wantErr bool
	}{
		{in: "npm:left-pad@1.3.0", want: Spec{NPM, "left-pad", "1.3.0"}},
		{in: "npm:@modelcontextprotocol/server-github@2025.4.8", want: Spec{NPM, "@modelcontextprotocol/server-github", "2025.4.8"}},
		{in: "npm:pkg@1.0.0-rc.1", want: Spec{NPM, "pkg", "1.0.0-rc.1"}},
		{in: "pypi:mcp-server-fetch==2025.4.7", want: Spec{PyPI, "mcp-server-fetch", "2025.4.7"}},
		{in: "pypi:Some_Pkg==1.0rc1.post2", want: Spec{PyPI, "Some_Pkg", "1.0rc1.post2"}},

		{in: "", wantErr: true},
		{in: "left-pad@1.3.0", wantErr: true},
		{in: "npm:left-pad", wantErr: true},
		{in: "npm:left-pad@", wantErr: true},
		{in: "npm:@scope/pkg", wantErr: true},
		{in: "npm:left-pad@latest", wantErr: true},
		{in: "npm:left-pad@^1.3.0", wantErr: true},
		{in: "npm:left-pad@1.3", wantErr: true},
		{in: "npm:left-pad@1.3.0+build", wantErr: true},
		{in: "npm:Left-Pad@1.3.0", wantErr: true},
		{in: "npm:../evil@1.0.0", wantErr: true},
		{in: "npm:@scope/a/b@1.0.0", wantErr: true},
		{in: "npm:-flag@1.0.0", wantErr: true},
		{in: "pypi:pkg", wantErr: true},
		{in: "pypi:pkg>=1.0", wantErr: true},
		{in: "pypi:pkg==1.*", wantErr: true},
		{in: "pypi:pkg==1.0+local", wantErr: true},
		{in: "pypi:pkg==latest", wantErr: true},
		{in: "pypi:-e==1.0", wantErr: true},
		{in: "pypi:pkg[extra]==1.0", wantErr: true},
		{in: "pypi:git+https://example.org/x==1.0", wantErr: true},
		{in: "cargo:pkg@1.0.0", wantErr: true},
	}
	for _, tt := range tests {
		got, err := ParseSpec(tt.in)
		if (err != nil) != tt.wantErr {
			t.Errorf("ParseSpec(%q) error = %v, want error: %t", tt.in, err, tt.wantErr)
			continue
		}
		if err != nil {
			if !errors.Is(err, ErrInvalidSpec) {
				t.Errorf("ParseSpec(%q) error = %v, want ErrInvalidSpec", tt.in, err)
			}
			continue
		}
		if got != tt.want {
			t.Errorf("ParseSpec(%q) = %+v, want %+v", tt.in, got, tt.want)
		}
		if got.String() != tt.in {
			t.Errorf("ParseSpec(%q).String() = %q, want the input back", tt.in, got.String())
		}
	}
}
