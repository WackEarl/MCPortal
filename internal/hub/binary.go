package hub

import (
	"encoding/base64"
	"fmt"
	"maps"
	"slices"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// minRepeatedBase64 is the shortest base64 text that is taken for a repetition
// of binary data: a shorter one could be equal to an ordinary value by chance.
const minRepeatedBase64 = 256

// binaryPart is the binary data of the content item with the given index.
type binaryPart struct {
	index int
	data  []byte
}

// omitRepeatedBinary replaces every string in structuredContent that is exactly
// the base64 of the data of an image, audio or binary resource in content by a
// short reference to that item: some servers send the data in both places, and a
// model would read the second one as text. res is never changed; without a
// match it is returned as it is.
func omitRepeatedBinary(res *mcp.CallToolResult) *mcp.CallToolResult {
	if res == nil || res.StructuredContent == nil {
		return res
	}
	var parts []binaryPart
	for i, c := range res.Content {
		if data := binaryData(c); base64.StdEncoding.EncodedLen(len(data)) >= minRepeatedBase64 {
			parts = append(parts, binaryPart{i, data})
		}
	}
	if len(parts) == 0 {
		return res
	}
	structured, changed := omitParts(res.StructuredContent, parts)
	if !changed {
		return res
	}
	cp := *res
	cp.StructuredContent = structured
	return &cp
}

// binaryData is the binary data of c, nil if it has none.
func binaryData(c mcp.Content) []byte {
	switch v := c.(type) {
	case *mcp.ImageContent:
		return v.Data
	case *mcp.AudioContent:
		return v.Data
	case *mcp.EmbeddedResource:
		if v.Resource != nil {
			return v.Resource.Blob
		}
	}
	return nil
}

// omitParts walks a decoded JSON value and reports whether it replaced
// something. Maps and slices are copied before the first replacement in them.
// Values of other types are left as they are.
func omitParts(v any, parts []binaryPart) (any, bool) {
	switch v := v.(type) {
	case string:
		for _, p := range parts {
			if isBase64Of(v, p.data) {
				return fmt.Sprintf("[base64 data omitted: same as content[%d]]", p.index), true
			}
		}
	case map[string]any:
		var out map[string]any
		for k, e := range v {
			if r, ok := omitParts(e, parts); ok {
				if out == nil {
					out = maps.Clone(v)
				}
				out[k] = r
			}
		}
		if out != nil {
			return out, true
		}
	case []any:
		var out []any
		for i, e := range v {
			if r, ok := omitParts(e, parts); ok {
				if out == nil {
					out = slices.Clone(v)
				}
				out[i] = r
			}
		}
		if out != nil {
			return out, true
		}
	}
	return v, false
}

// isBase64Of reports whether s is the standard base64 of data. It compares
// block by block, so that the encoding of a large item is never held in memory.
func isBase64Of(s string, data []byte) bool {
	if len(s) != base64.StdEncoding.EncodedLen(len(data)) {
		return false
	}
	var buf [4096]byte
	for len(data) > 0 {
		// A multiple of 3 bytes encodes without padding, so blocks join up.
		n := min(len(data), len(buf)/4*3)
		m := base64.StdEncoding.EncodedLen(n)
		base64.StdEncoding.Encode(buf[:m], data[:n])
		if s[:m] != string(buf[:m]) {
			return false
		}
		s, data = s[m:], data[n:]
	}
	return true
}
