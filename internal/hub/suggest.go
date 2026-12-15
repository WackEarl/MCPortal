package hub

import (
	"sort"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// maxSuggestions is how many similar names an unknown-tool error offers.
const maxSuggestions = 3

// suggestTools returns up to maxSuggestions names from visible that look like
// what the bot typed, best first. visible must only hold tools this bot may
// see (after the tool filter): a name that is filtered for the bot is never
// offered, so the error reveals nothing list_tools does not.
func suggestTools(typed string, visible []*mcp.Tool) []string {
	typed = strings.ToLower(strings.TrimSpace(typed))
	if typed == "" {
		return nil
	}
	type cand struct {
		name  string
		score int
	}
	var cands []cand
	for _, t := range visible {
		name := strings.ToLower(t.Name)
		score := -1
		switch {
		case name == typed:
			// The exact name is a visible tool: nothing to suggest.
			continue
		case normalize(name) == normalize(typed):
			score = 0 // only separators or case differ
		case len(typed) >= 3 && (strings.HasPrefix(name, typed) || strings.Contains(name, typed)):
			score = 1
		case len(name) >= 3 && strings.Contains(typed, name):
			score = 1
		default:
			d := editDistance(name, typed)
			limit := max(len(typed), len(name)) / 3
			if limit < 1 {
				limit = 1
			}
			if d <= limit {
				score = 1 + d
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

// editDistance is the optimal-string-alignment distance between a and b
// (bytes; tool names are ASCII): insert, delete, substitute and swapping two
// neighbours each cost 1, so "ecoh" is one step from "echo".
func editDistance(a, b string) int {
	if a == b {
		return 0
	}
	d := make([][]int, len(a)+1)
	for i := range d {
		d[i] = make([]int, len(b)+1)
		d[i][0] = i
	}
	for j := 0; j <= len(b); j++ {
		d[0][j] = j
	}
	for i := 1; i <= len(a); i++ {
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			d[i][j] = min(d[i-1][j]+1, d[i][j-1]+1, d[i-1][j-1]+cost)
			if i > 1 && j > 1 && a[i-1] == b[j-2] && a[i-2] == b[j-1] {
				d[i][j] = min(d[i][j], d[i-2][j-2]+1)
			}
		}
	}
	return d[len(a)][len(b)]
}
