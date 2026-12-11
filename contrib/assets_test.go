package contrib

import (
	"os"
	"strings"
	"testing"
)

// The banners show the logo only; the README prints the tagline as text, and
// the social preview image keeps its own.
func TestBannersHaveNoTagline(t *testing.T) {
	for _, name := range []string{"banner.svg", "banner-dark.svg"} {
		b, err := os.ReadFile("../assets/" + name)
		if err != nil {
			t.Fatal(err)
		}
		s := string(b)
		if got := strings.Count(s, "<path"); got != 3 {
			t.Errorf("%s: %d paths, want 3 (portal gate, \"MCP\" and \"ortal\", no tagline)", name, got)
		}
		if strings.Contains(s, "One MCP endpoint") {
			t.Errorf("%s: contains the tagline", name)
		}
	}
}
