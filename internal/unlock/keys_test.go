package unlock

import (
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"strconv"
	"strings"
	"testing"
	"time"
)

// refKeysError is the check that checkKeys replaced, kept as the reference: a
// loop over all earlier keys with strings.EqualFold. It returns the text of
// the error that checkStrict gives for the flat object with these keys, or
// "" for none.
func refKeysError(keys []string) string {
	seen := map[string]struct{}{}
	var earlier []string
	for _, key := range keys {
		if _, dup := seen[key]; dup {
			return ErrAmbiguousArgs.Error() + ": repeated key"
		}
		for _, k := range earlier {
			if strings.EqualFold(k, key) {
				return ErrAmbiguousArgs.Error() + ": keys differ only in case"
			}
		}
		seen[key] = struct{}{}
		earlier = append(earlier, key)
	}
	return ""
}

// objectOf writes a flat JSON object with the given keys (as strings, so the
// escaping is the encoder's) and the value 1 for each.
func objectOf(tb testing.TB, keys []string) []byte {
	tb.Helper()
	var b strings.Builder
	b.WriteByte('{')
	for i, k := range keys {
		if i > 0 {
			b.WriteByte(',')
		}
		enc, err := json.Marshal(k)
		if err != nil {
			tb.Fatal(err)
		}
		b.Write(enc)
		b.WriteString(":1")
	}
	b.WriteByte('}')
	return []byte(b.String())
}

func keysError(tb testing.TB, keys []string) string {
	tb.Helper()
	if err := checkStrict(objectOf(tb, keys)); err != nil {
		return err.Error()
	}
	return ""
}

// checkKeys must give the same answer as the loop it replaced, also for the
// characters where strings.ToLower is not the same as strings.EqualFold.
func TestCheckKeysMatchesEqualFoldLoop(t *testing.T) {
	for name, keys := range map[string][]string{
		"ascii case":               {"a", "A"},
		"sigma, final sigma":       {"σ", "ς"},
		"sigma, capital":           {"Σ", "ς"},
		"capital sigma, sigma":     {"Σ", "σ"},
		"kelvin sign":              {"k", "\u212a"},
		"kelvin sign, capital":     {"K", "\u212a"},
		"long s":                   {"s", "ſ"},
		"long s, capital":          {"S", "ſ"},
		"sharp s, capital sharp s": {"ß", "ẞ"},
		"umlaut":                   {"ä", "Ä"},
		"umlaut, other letter":     {"ä", "a"},
		"different words":          {"path", "paths", "pat"},
		"longer, same prefix":      {"Path", "pathology", "PATHOLOGY"},
		"exactly repeated":         {"a", "b", "a"},
		"exact before case":        {"ab", "aB", "ab"},
		"case before exact":        {"ab", "AB", "AB"},
		"empty key":                {"", "x"},
		"empty key twice":          {"", ""},
		"no case":                  {"日本", "語"},
		"long keys, differ late":   {strings.Repeat("k", 300) + "a", strings.Repeat("K", 300) + "A"},
		"long keys, distinct":      {strings.Repeat("k", 300) + "a", strings.Repeat("K", 300) + "b"},
		"orbit of three plus one":  {"k", "x", "\u212a", "K"},
	} {
		t.Run(name, func(t *testing.T) {
			if got, want := keysError(t, keys), refKeysError(keys); got != want {
				t.Errorf("checkStrict(%q) = %q, reference loop gives %q", keys, got, want)
			}
		})
	}
}

// The same comparison over 10,000 random objects (fixed seed) built from the
// characters that fold in interesting ways.
func TestCheckKeysMatchesEqualFoldLoopRandom(t *testing.T) {
	alphabet := []rune("aAbBkK\u212aσςΣsSſßẞäÄzZ_1")
	rng := rand.New(rand.NewSource(556))
	errs := map[string]int{}
	for i := range 10000 {
		keys := make([]string, 2+rng.Intn(4))
		for j := range keys {
			r := make([]rune, 1+rng.Intn(3))
			for k := range r {
				r[k] = alphabet[rng.Intn(len(alphabet))]
			}
			keys[j] = string(r)
		}
		got, want := keysError(t, keys), refKeysError(keys)
		if got != want {
			t.Fatalf("case %d: checkStrict(%q) = %q, reference loop gives %q", i, keys, got, want)
		}
		errs[want]++
	}
	// The draw must reach all three outcomes, or the comparison proves little.
	for _, want := range []string{"", ErrAmbiguousArgs.Error() + ": repeated key", ErrAmbiguousArgs.Error() + ": keys differ only in case"} {
		if errs[want] < 100 {
			t.Errorf("only %d of 10000 random objects give %q", errs[want], want)
		}
	}
}

func TestFoldKeyGroupsWhatEqualFoldGroups(t *testing.T) {
	for _, tc := range [][2]string{{"σ", "ς"}, {"k", "\u212a"}, {"s", "ſ"}, {"ß", "ẞ"}, {"Ab", "aB"}} {
		if foldKey(tc[0]) != foldKey(tc[1]) {
			t.Errorf("foldKey(%q) != foldKey(%q), but strings.EqualFold says equal", tc[0], tc[1])
		}
	}
	if foldKey("ab") == foldKey("ac") {
		t.Error("foldKey joins different keys")
	}
}

func numberedKeys(n int) []string {
	keys := make([]string, n)
	for i := range keys {
		keys[i] = "key" + strconv.Itoa(i)
	}
	return keys
}

// bestOf returns the shortest of runs timings of f.
func bestOf(runs int, f func()) time.Duration {
	best := time.Duration(1<<63 - 1)
	for range runs {
		start := time.Now()
		f()
		if d := time.Since(start); d < best {
			best = d
		}
	}
	return best
}

// The time of the key check must grow in proportion to the number of keys. An
// object has at most MaxObjectKeys keys, so the sizes are n and 8n with 8n =
// MaxObjectKeys: a linear check takes about 8 times as long for the larger
// object, a quadratic one about 64 times. No absolute time is compared.
func TestCheckKeysScalesLinearly(t *testing.T) {
	const n = MaxObjectKeys / 8
	small, large := objectOf(t, numberedKeys(n)), objectOf(t, numberedKeys(8*n))
	run := func(raw []byte) func() {
		return func() {
			if err := checkStrict(raw); err != nil {
				t.Fatal(err)
			}
		}
	}
	ts, tl := bestOf(5, run(small)), bestOf(5, run(large))
	ratio := float64(tl) / float64(ts)
	t.Logf("%d keys: %v, %d keys: %v, ratio %.1f", n, ts, 8*n, tl, ratio)
	if ratio >= 20 {
		t.Errorf("time for %d keys is %.1f times the time for %d keys; a linear check gives about 8, a quadratic one about 64", 8*n, ratio, n)
	}
}

func BenchmarkCheckKeys(b *testing.B) {
	for _, n := range []int{MaxObjectKeys / 8, MaxObjectKeys} {
		raw := objectOf(b, numberedKeys(n))
		b.Run(fmt.Sprintf("%d keys", n), func(b *testing.B) {
			for range b.N {
				if err := checkStrict(raw); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func TestCheckKeysLimitsKeysPerObject(t *testing.T) {
	if err := checkStrict(objectOf(t, numberedKeys(MaxObjectKeys))); err != nil {
		t.Errorf("%d keys: %v, want ok", MaxObjectKeys, err)
	}
	err := checkStrict(objectOf(t, numberedKeys(MaxObjectKeys+1)))
	if !errors.Is(err, ErrAmbiguousArgs) {
		t.Fatalf("%d keys: error = %v, want ErrAmbiguousArgs", MaxObjectKeys+1, err)
	}
	want := fmt.Sprintf("%s: an object has more than %d keys", ErrAmbiguousArgs, MaxObjectKeys)
	if err.Error() != want {
		t.Errorf("error = %q, want %q", err, want)
	}

	// Keys count per object, not in total: two nested objects and an array of
	// two more, each at the limit, under an outer object with a few keys.
	full := string(objectOf(t, numberedKeys(MaxObjectKeys)))
	nested := `{"a":` + full + `,"b":` + full + `,"c":[` + full + `,` + full + `]}`
	if err := checkStrict([]byte(nested)); err != nil {
		t.Errorf("four objects with %d keys each: %v, want ok", MaxObjectKeys, err)
	}

	// An object over the limit is refused at any depth.
	over := string(objectOf(t, numberedKeys(MaxObjectKeys+1)))
	if err := checkStrict([]byte(`{"a":[{"b":` + over + `}]}`)); !errors.Is(err, ErrAmbiguousArgs) {
		t.Errorf("nested object over the limit: error = %v, want ErrAmbiguousArgs", err)
	}

	// A repeated key is still reported as that, also at the limit.
	repeated := append(numberedKeys(MaxObjectKeys), "key0")
	if err := checkStrict(objectOf(t, repeated)); err == nil || !strings.HasSuffix(err.Error(), "repeated key") {
		t.Errorf("repeated key past the limit: error = %v, want repeated key", err)
	}
}
