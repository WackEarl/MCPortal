package toolpin

import (
	"fmt"
	"reflect"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/WackEarl/mcportal/internal/store"
)

// The view does not depend on the cache: not on an empty one, a filled one or
// none.
func TestPinCacheGivesTheSameView(t *testing.T) {
	bad := tool("bad", "d")
	bad.InputSchema = make(chan int) // cannot be hashed
	live := []*mcp.Tool{tool("same", "d"), tool("changed", "new"), tool("fresh", "d"), bad, tool("twice", "a"), tool("twice", "b")}
	pins := pinsOf(t, tool("same", "d"), tool("changed", "old"), tool("twice", "a"), tool("gone", "d"))
	want := Apply(live, pins, all)
	var h Hashes
	for name, c := range map[string]*Hashes{"no cache": nil, "cache": &h} {
		for i := range 3 {
			if got := c.Apply(live, pins, all); !reflect.DeepEqual(got, want) {
				t.Errorf("%s, check %d: view = %+v, want %+v", name, i+1, got, want)
			}
		}
	}
	if got := h.Len(); got != 5 {
		t.Errorf("%d hashes remembered, want 5 (every listed tool but the one that cannot be hashed)", got)
	}
	for _, tl := range live {
		if tl == bad {
			continue
		}
		if got, err := h.Hash(tl); err != nil || got != hashOf(t, tl) {
			t.Errorf("remembered hash of %s = %q, %v, want %q", tl.Name, got, err, hashOf(t, tl))
		}
	}
}

// A tool that cannot be hashed is new at every check, and never served.
func TestPinCacheNeverServesAToolThatCannotBeHashed(t *testing.T) {
	bad := tool("t", "d")
	bad.InputSchema = make(chan int)
	var h Hashes
	for i := range 3 {
		if v := h.Apply([]*mcp.Tool{bad}, nil, all); len(v.Tools) != 0 || len(v.New) != 1 {
			t.Errorf("check %d: view = %+v, want t new and not served", i+1, v)
		}
	}
}

func TestPinCacheIsBounded(t *testing.T) {
	var h Hashes
	for i := range maxHashes + 1 {
		h.Apply([]*mcp.Tool{{Name: fmt.Sprint("t", i)}}, nil, all)
		if h.Len() > maxHashes {
			t.Fatalf("%d hashes remembered, want at most %d", h.Len(), maxHashes)
		}
	}
	if h.Len() != 1 {
		t.Errorf("%d hashes after the limit was passed, want 1 (the cache starts over)", h.Len())
	}
}

func manyTools(tb testing.TB, n int) ([]*mcp.Tool, map[string]store.ToolPin) {
	tb.Helper()
	live := make([]*mcp.Tool, n)
	pins := make(map[string]store.ToolPin, n)
	for i := range live {
		live[i] = tool(fmt.Sprintf("tool_%03d", i), "Does one thing and describes it in a sentence of the usual length.")
		def, hash, err := Of(live[i])
		if err != nil {
			tb.Fatal(err)
		}
		pins[live[i].Name] = store.ToolPin{Tool: live[i].Name, Hash: hash, Definition: def}
	}
	return live, pins
}

func TestPinCacheSavesTheWorkOfTheSecondCheck(t *testing.T) {
	live, pins := manyTools(t, 50)
	first := testing.AllocsPerRun(5, func() { new(Hashes).Apply(live, pins, all) })
	var h Hashes
	h.Apply(live, pins, all)
	second := testing.AllocsPerRun(5, func() { h.Apply(live, pins, all) })
	if second > first/10 {
		t.Errorf("allocations: first check %.0f, second %.0f, want at most 10 %%", first, second)
	}
}

// BenchmarkPinCheck compares the check of 50 tools without the read of the
// approvals: without a cache, the first one with it, and a later one.
func BenchmarkPinCheck(b *testing.B) {
	live, pins := manyTools(b, 50)
	b.Run("uncached", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			Apply(live, pins, all)
		}
	})
	b.Run("first", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			new(Hashes).Apply(live, pins, all)
		}
	})
	b.Run("second", func(b *testing.B) {
		b.ReportAllocs()
		var h Hashes
		h.Apply(live, pins, all)
		for b.Loop() {
			h.Apply(live, pins, all)
		}
	})
}
