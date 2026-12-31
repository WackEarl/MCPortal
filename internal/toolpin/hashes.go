package toolpin

import (
	"sync"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/WackEarl/mcportal/internal/store"
)

// maxHashes bounds [Hashes]. When it is reached, the cache starts over.
const maxHashes = 2048

// Hashes remembers the hash of each tool that a server lists, so that a tool
// is hashed once and not at every check. It holds no approvals: those are
// given to every [Hashes.Apply].
//
// The key is the tool value itself: a tool list is replaced as a whole when a
// server's tools are read again and its entries are never changed, so a pointer
// stands for exactly one definition. Only lists that are kept belong in here;
// tools that are made anew for each check would fill the cache and never be
// found again. The entries of a replaced list go with the next reset.
//
// The zero value is ready to use, also by several goroutines. A nil *Hashes
// remembers nothing and hashes every time, with the same result.
type Hashes struct {
	mu sync.Mutex
	m  map[*mcp.Tool]string
}

// Apply is [Apply] with the hashes of live remembered.
func (h *Hashes) Apply(live []*mcp.Tool, pins map[string]store.ToolPin, include func(name string) bool) View {
	return apply(live, pins, include, h.remember)
}

// Hash returns the hash of t, from the cache if t is in it. It does not add t,
// so it can be asked about a tool that is not from the list of a server, such
// as the copy that [Apply] serves for a changed tool.
func (h *Hashes) Hash(t *mcp.Tool) (string, error) {
	if hash, ok := h.lookup(t); ok {
		return hash, nil
	}
	_, hash, err := Of(t)
	return hash, err
}

// Len is the number of hashes that are remembered.
func (h *Hashes) Len() int {
	if h == nil {
		return 0
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.m)
}

func (h *Hashes) lookup(t *mcp.Tool) (string, bool) {
	if h == nil {
		return "", false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	hash, ok := h.m[t]
	return hash, ok
}

// remember is Hash that adds t. The error of a tool that cannot be hashed is
// not kept. Hashing runs without the lock: two checks that meet a new tool at
// the same time both hash it, with the same result.
func (h *Hashes) remember(t *mcp.Tool) (string, error) {
	if hash, ok := h.lookup(t); ok {
		return hash, nil
	}
	_, hash, err := Of(t)
	if err != nil || h == nil {
		return hash, err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.m == nil || len(h.m) >= maxHashes {
		h.m = make(map[*mcp.Tool]string)
	}
	h.m[t] = hash
	return hash, nil
}
