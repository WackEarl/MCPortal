package hub

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"strings"
	"sync"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// maxValidationMessage caps the validator's message in an error result.
const maxValidationMessage = 400

// schemaCache keeps resolved input schemas by their JSON text, so a tool's
// schema is translated once, not per call. A schema that cannot be translated
// is cached as nil: such calls pass through unchecked.
type schemaCache struct {
	mu sync.Mutex
	m  map[string]*jsonschema.Resolved
}

const maxCachedSchemas = 2048

func (c *schemaCache) resolve(raw string, log *slog.Logger, tool string) *jsonschema.Resolved {
	c.mu.Lock()
	defer c.mu.Unlock()
	if rs, ok := c.m[raw]; ok {
		return rs
	}
	var rs *jsonschema.Resolved
	var s jsonschema.Schema
	if err := json.Unmarshal([]byte(raw), &s); err != nil {
		log.Warn("input schema not understood, arguments are not checked", "tool", tool, "error", err.Error())
	} else if r, err := s.Resolve(nil); err != nil {
		log.Warn("input schema not usable, arguments are not checked", "tool", tool, "error", err.Error())
	} else {
		rs = r
	}
	if c.m == nil || len(c.m) >= maxCachedSchemas {
		c.m = make(map[string]*jsonschema.Resolved)
	}
	c.m[raw] = rs
	return rs
}

// validateArguments checks the arguments of a call against the tool's
// inputSchema. It returns nil if the arguments fit, or if the schema cannot be
// used: a broken schema never blocks a call. It must run after the tool filter,
// so it tells a bot nothing about tools it may not see, and before the unlock
// gate, so a call that cannot work never uses up an approval.
func (h *Hub) validateArguments(server string, t *mcp.Tool, arguments json.RawMessage) *toolError {
	if t == nil || t.InputSchema == nil {
		return nil
	}
	schema, err := json.Marshal(t.InputSchema)
	if err != nil || string(schema) == "null" {
		return nil //nolint:nilerr // an unusable schema lets the call through
	}
	rs := h.schemas.resolve(string(schema), h.log, server+"/"+t.Name)
	if rs == nil {
		return nil
	}
	var instance any = map[string]any{}
	if len(arguments) > 0 && string(arguments) != "null" {
		dec := json.NewDecoder(bytes.NewReader(arguments))
		if err := dec.Decode(&instance); err != nil {
			return nil //nolint:nilerr // not valid JSON: refused earlier by Canonical
		}
	}
	if err := rs.Validate(instance); err != nil {
		msg := oneLine(err.Error())
		if len(msg) > maxValidationMessage {
			msg = msg[:maxValidationMessage] + "…"
		}
		return errorf(CodeInvalidArguments, "the arguments do not fit the input schema of %q: %s; call get_tool_schema for the schema", t.Name, strings.TrimSpace(msg))
	}
	return nil
}
