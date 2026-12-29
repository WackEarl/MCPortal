package config

import "testing"

func TestFileLinksSetting(t *testing.T) {
	for _, c := range []struct {
		value, publicURL string
		want             int
		ok               bool
	}{
		{"", "", 0, true}, // off by default
		{"0", "", 0, true},
		{"1", "https://portal.example", 1, true},
		{"90", "https://portal.example", 90, true},
		{"91", "https://portal.example", 0, false},
		{"-1", "https://portal.example", 0, false},
		{"x", "https://portal.example", 0, false},
		{"50", "", 0, false},
	} {
		s, err := LoadSettings(getenv(map[string]string{"MCPORTAL_FILE_LINKS_MB": c.value, "MCPORTAL_PUBLIC_URL": c.publicURL}))
		if (err == nil) != c.ok {
			t.Errorf("value %q, public URL %q: error = %v, want ok = %v", c.value, c.publicURL, err, c.ok)
			continue
		}
		if c.ok && s.FileLinksMB != c.want {
			t.Errorf("value %q: FileLinksMB = %d, want %d", c.value, s.FileLinksMB, c.want)
		}
	}
}
