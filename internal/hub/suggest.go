package hub

import (
	"sort"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// maxSuggestions is how many similar names an unknown-tool error offers.
const maxSuggestions = 3

// maxTypedLen is the longest name worth comparing. It is the limit of
// validToolName: a longer string is no tool name, and the request body allows
// far more (up to MaxBodyBytes), so it must not reach the edit distance.
const maxTypedLen = 128

// suggestTools returns up to maxSuggestions names from visible that look like
// what the bot typed, best first. visible must only hold tools this bot may
// see (after the tool filter): a name that is filtered for the bot is never
// offered, so the error reveals nothing list_tools does not.
func suggestTools(typed string, visible []*mcp.Tool) []string {
	raw := typed
	typed = strings.TrimSpace(typed)
	if typed == "" || len(typed) > maxTypedLen {
		return nil
	}
	typed = strings.ToLower(typed)
	type cand struct {
		name  string
		score int
	}
	var cands []cand
	for _, t := range visible {
		name := strings.ToLower(t.Name)
		score := -1
		switch {
		case t.Name == raw:
			// The exact name is a visible tool: nothing to suggest. (Compared
			// as typed: a name that differs in case is a typo to help with.)
			continue
		case name == typed:
			score = 0 // only the case (or surrounding spaces) differs: the best hit
		case normalize(name) == normalize(typed):
			score = 1 // separators differ
		case len(typed) >= 3 && (strings.HasPrefix(name, typed) || strings.Contains(name, typed)):
			score = 2
		case len(name) >= 3 && len(name)*2 >= len(typed) && strings.Contains(typed, name):
			// The tool name is most of what was typed ("echo_tool" for echo).
			// A short name inside a long input says nothing: "env" is in
			// "get_environment" without being what was meant.
			score = 1
		default:
			limit := max(max(len(typed), len(name))/3, 1)
			if abs(len(name)-len(typed)) > limit {
				continue // the distance is at least the length difference
			}
			if d := editDistance(name, typed); d <= limit {
				score = 2 + d
			}
		}
		if score >= 0 {
			cands = append(cands, cand{t.Name, score})
		}
	}
	sort.SliceStable(cands, func(i, j int) bool {
		if cands[i].score != cands[j].score {
			return cands[i].score < cands[j].score
		}
		return cands[i].name < cands[j].name
	})
	var out []string
	for _, c := range cands {
		if len(out) == maxSuggestions {
			break
		}
		out = append(out, c.name)
	}
	return out
}

// normalize drops the separators that bots mix up (get-tool, get_tool, get.tool).
func normalize(s string) string {
	return strings.Map(func(r rune) rune {
		switch r {
		case '_', '-', '.', ' ', '/':
			return -1
		}
		return r
	}, s)
}

func abs(n int) int {
	if n < 0 {
		return -n
	}
	return n
}

// editDistance is the optimal-string-alignment distance between a and b
// (bytes; tool names are ASCII): insert, delete, substitute and swapping two
// neighbours each cost 1, so "ecoh" is one step from "echo". It keeps three
// rows of the table, not all of it, so the memory is O(len(b)).
func editDistance(a, b string) int {
	if a == b {
		return 0
	}
	// prev2, prev and cur are the rows i-2, i-1 and i.
	prev2 := make([]int, len(b)+1)
	prev := make([]int, len(b)+1)
	cur := make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		cur[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
			if i > 1 && j > 1 && a[i-1] == b[j-2] && a[i-2] == b[j-1] {
				cur[j] = min(cur[j], prev2[j-2]+1)
			}
		}
		prev2, prev, cur = prev, cur, prev2
	}
	return prev[len(b)]
}
