// Package toolpin implements tool pinning: the definition of every tool of a
// server is hashed, the operator approves a definition once, and what a server
// lists later (a tool whose definition changed, a tool that is new) does not
// reach a bot until the operator approves it as well. A tool that changed keeps
// being served with the definition that was approved.
//
// The package is pure: it hashes, compares and builds the view of a tool
// list. Reading and writing the approvals is the store's job.
package toolpin

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/WackEarl/mcportal/internal/pinhash"
	"github.com/WackEarl/mcportal/internal/store"
	"github.com/WackEarl/mcportal/internal/toolhint"
)

// core is what a pin covers: everything a bot or the gate reads from a tool
// definition. It leaves out what is not part of the definition's meaning and
// may differ between two lists of the same tool (_meta, icons), so that a
// server does not trigger a change by stamping its metadata.
type core struct {
	Name         string               `json:"name"`
	Title        string               `json:"title,omitempty"`
	Description  string               `json:"description,omitempty"`
	InputSchema  any                  `json:"inputSchema"`
	OutputSchema any                  `json:"outputSchema,omitempty"`
	Annotations  *mcp.ToolAnnotations `json:"annotations,omitempty"`
}

// Definition returns the canonical JSON of the pinned part of t: object keys
// sorted at every depth, no white space, numbers as the server wrote them.
// Two tools with the same pinned part have the same bytes, whatever order
// their schemas were written in.
func Definition(t *mcp.Tool) ([]byte, error) {
	raw, err := json.Marshal(core{
		Name: t.Name, Title: t.Title, Description: t.Description,
		InputSchema: t.InputSchema, OutputSchema: t.OutputSchema, Annotations: t.Annotations,
	})
	if err != nil {
		return nil, fmt.Errorf("tool definition: %w", err)
	}
	// Marshal sorts the keys of maps but keeps a json.RawMessage as it is, so
	// decode once more into generic values (numbers as written) and encode
	// that.
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, fmt.Errorf("tool definition: %w", err)
	}
	out, err := json.Marshal(v)
	if err != nil {
		return nil, fmt.Errorf("tool definition: %w", err)
	}
	return out, nil
}

// Hash returns the hash of a definition from [Definition], as 64 hex digits.
func Hash(definition []byte) string { return pinhash.Sum(definition) }

// Of returns the definition of t and its hash.
func Of(t *mcp.Tool) (definition []byte, hash string, err error) {
	definition, err = Definition(t)
	if err != nil {
		return nil, "", err
	}
	return definition, Hash(definition), nil
}

// Parse returns the tool a stored definition describes.
func Parse(definition []byte) (*mcp.Tool, error) {
	var t mcp.Tool
	if err := json.Unmarshal(definition, &t); err != nil {
		return nil, fmt.Errorf("stored tool definition: %w", err)
	}
	return &t, nil
}

// State says how a tool of the server stands against the approvals.
type State string

// States of a tool.
const (
	// Approved: the server lists exactly the approved definition.
	Approved State = "approved"
	// Changed: the tool is approved, but the server lists another definition.
	// The approved one is still served.
	Changed State = "changed"
	// New: the tool has no approval. It is not served.
	New State = "new"
	// Gone: the tool is approved but the server does not list it (any more).
	Gone State = "gone"
)

// Entry is one tool of a server and its state.
type Entry struct {
	Name  string
	State State
	// Hash is the hash of the definition the server lists; empty for Gone and
	// for a definition that cannot be hashed.
	Hash string
	// PinnedHash is the hash of the approved definition; empty for New.
	PinnedHash string
	// Live is the definition the server lists (nil for Gone). If the server
	// lists a name twice, the first entry that differs from the approval. It
	// is what is shown; for the read-only decision Apply counts, which looks
	// at every entry of the name, not at Live alone.
	Live *mcp.Tool
	// Pinned is the approved definition (nil for New or when the stored
	// definition cannot be read).
	Pinned *mcp.Tool
	// Ambiguous is set if the server lists the name more than once with
	// different definitions. Such a tool cannot be approved (which entry
	// would it be?) and stays unapproved or changed until the server lists
	// the name once.
	Ambiguous bool
}

// Classify compares the tools a server lists with the approvals. Only tools
// for which include returns true are looked at (the ones that the server's own
// allowTools/denyTools let through; a tool that no bot can call needs no
// approval). The result is sorted by name. A tool that cannot be hashed counts
// as New, so it is never served; a name that the server lists twice is
// approved only if every entry has the approved hash. A tool in pins that the
// server does not list is Gone.
func Classify(live []*mcp.Tool, pins map[string]store.ToolPin, include func(name string) bool) []Entry {
	return classify(live, pins, include, (*Hashes)(nil).Hash)
}

func classify(live []*mcp.Tool, pins map[string]store.ToolPin, include func(name string) bool, hashOf func(*mcp.Tool) (string, error)) []Entry {
	byName := map[string]*Entry{}
	first := map[string]string{} // name -> hash of its first entry
	var names []string
	for _, t := range live {
		if t == nil || !include(t.Name) {
			continue
		}
		hash, err := hashOf(t) // hash is "" if the definition cannot be hashed
		pin, pinned := pins[t.Name]
		e, seen := byName[t.Name]
		if !seen {
			e = &Entry{Name: t.Name, State: Approved, Live: t, Hash: hash, PinnedHash: pin.Hash}
			byName[t.Name] = e
			first[t.Name] = hash
			names = append(names, t.Name)
		} else if hash != first[t.Name] || hash == "" {
			e.Ambiguous = true
		}
		switch {
		case !pinned:
			e.State = New
		case err != nil || hash != pin.Hash:
			if e.State == Approved { // the first entry that differs is the one shown
				e.Live, e.Hash = t, hash
			}
			e.State = Changed
		}
	}
	for _, e := range byName {
		if e.State == Changed {
			e.Pinned = parsePinned(pins[e.Name])
		}
	}
	for tool, pin := range pins {
		if _, ok := byName[tool]; !ok && include(tool) {
			names = append(names, tool)
			byName[tool] = &Entry{Name: tool, State: Gone, PinnedHash: pin.Hash, Pinned: parsePinned(pin)}
		}
	}
	slices.Sort(names)
	out := make([]Entry, 0, len(names))
	for _, n := range names {
		out = append(out, *byName[n])
	}
	return out
}

func parsePinned(pin store.ToolPin) *mcp.Tool {
	t, err := Parse(pin.Definition)
	if err != nil || t.Name != pin.Tool {
		return nil
	}
	return t
}

// View is the tool list of a pinned server as it is served.
type View struct {
	// Tools are the tools to serve, in the order of the server's list: a
	// tool that is not subject to pinning (include said no) as it is, an
	// approved tool as the server lists it, a changed tool as it was approved,
	// and no new tool.
	Tools []*mcp.Tool
	// New and Changed are the names of the tools that wait for an approval,
	// sorted.
	New, Changed []string
}

// Apply builds the view of live: see [View]. A changed tool is served as it
// was approved, except that it is no longer read-only unless the server also
// claims it now (a server that drops the claim must not leave the tool open,
// and one that adds it must not open it): the claim of the approved definition
// and the claim of every entry the server lists under that name both have to
// hold, so a name that is listed twice, one entry claiming read-only and the
// other not, is served as not read-only. If a stored definition cannot be
// read, the tool counts as new.
func Apply(live []*mcp.Tool, pins map[string]store.ToolPin, include func(name string) bool) View {
	return apply(live, pins, include, (*Hashes)(nil).Hash)
}

func apply(live []*mcp.Tool, pins map[string]store.ToolPin, include func(name string) bool, hashOf func(*mcp.Tool) (string, error)) View {
	entries := classify(live, pins, include, hashOf)
	state := make(map[string]Entry, len(entries))
	var v View
	for _, e := range entries {
		state[e.Name] = e
		switch e.State {
		case New:
			v.New = append(v.New, e.Name)
		case Changed:
			if e.Pinned == nil {
				v.New = append(v.New, e.Name)
				continue
			}
			v.Changed = append(v.Changed, e.Name)
		}
	}
	served := map[string]bool{}
	for _, t := range live {
		if t == nil {
			continue
		}
		if !include(t.Name) {
			v.Tools = append(v.Tools, t)
			continue
		}
		e := state[t.Name]
		switch {
		case e.State == Approved:
			v.Tools = append(v.Tools, t)
		case e.State == Changed && e.Pinned != nil && !served[t.Name]:
			v.Tools = append(v.Tools, stillApproved(e.Pinned, toolhint.ReadOnlyTool(live, t.Name)))
		}
		served[t.Name] = true
	}
	slices.Sort(v.New)
	slices.Sort(v.Changed)
	return v
}

// stillApproved is the approved definition of a tool whose live definition
// changed. liveReadOnly says whether every live entry of the name claims
// read-only ([toolhint.ReadOnlyTool]); without it the copy is not read-only. It
// is a copy: the stored one is not shared.
func stillApproved(pinned *mcp.Tool, liveReadOnly bool) *mcp.Tool {
	t := *pinned
	if t.Annotations != nil {
		a := *t.Annotations
		if !liveReadOnly {
			a.ReadOnlyHint = false
		}
		t.Annotations = &a
	}
	return &t
}
