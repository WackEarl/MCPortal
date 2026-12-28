package packages

import (
	"slices"
	"strings"
	"testing"
)

func TestCompareVersions(t *testing.T) {
	big := "1" + strings.Repeat("0", 29) // 30 digits, more than an int64 holds
	// Each list is in ascending order; versions in one entry are equal.
	for eco, order := range map[Ecosystem][][]string{
		NPM: {
			{"1.0.0-1"}, {"1.0.0-2"}, {"1.0.0-10"}, {"1.0.0-alpha"}, {"1.0.0-alpha.1"}, {"1.0.0-alpha.beta"},
			{"1.0.0-beta"}, {"1.0.0-beta.2"}, {"1.0.0-beta.11"}, {"1.0.0-rc.1"}, {"1.0.0"}, {"1.0.9"}, {"1.0.10"},
			{"2.0.0"}, {"3.0.0-rc.1"}, {"10.0.0"}, {big + ".0.0"}, {big[:29] + "1.0.0"},
		},
		PyPI: {
			{"1.0.dev1"}, {"1.0a1.dev1"}, {"1.0a1"}, {"1.0a1.post1"}, {"1.0b1"}, {"1.0rc1"}, {"1.0", "1.0.0", "01.0"},
			{"1.0.post0.dev1"}, {"1.0.post0"}, {"1.0.post1.dev1"}, {"1.0.post1"}, {"1.1"}, {"1.9"}, {"1.10"}, {"2.0"},
			{big}, {big[:29] + "1"},
		},
	} {
		for i, a := range order {
			for j, b := range order {
				for _, x := range a {
					for _, y := range b {
						want := 0
						if i < j {
							want = -1
						} else if i > j {
							want = 1
						}
						if got := CompareVersions(eco, x, y); got != want {
							t.Errorf("CompareVersions(%s, %s, %s) = %d, want %d", eco, x, y, got, want)
						}
					}
				}
			}
		}
		// Every listed version is one that a config accepts.
		for _, v := range slices.Concat(order...) {
			sep := map[Ecosystem]string{NPM: "@", PyPI: "=="}[eco]
			if _, err := ParseSpec(string(eco) + ":tool" + sep + v); err != nil {
				t.Errorf("ParseSpec(%s %s) error = %v", eco, v, err)
			}
		}
	}
}

func TestLatestUsesThePythonOfTheServer(t *testing.T) {
	f := newFakeRunner(t)
	m := newTestManager(t, f)
	for _, python := range []string{"3.13", ""} {
		if _, err := m.Latest(t.Context(), pypiRef("tool", "1.0", "", python)); err != nil {
			t.Fatal(err)
		}
	}
	for _, want := range []string{"3.13", DefaultPython} {
		if !slices.ContainsFunc(f.calls, func(c string) bool { return strings.Contains(c, "--python-version "+want+" ") }) {
			t.Errorf("calls = %q, want one with --python-version %s", f.calls, want)
		}
	}
}
