// Package examples embeds the example configuration, so that MCPortal can
// write it as the default mcp.json when there is none.
package examples

import _ "embed"

// DefaultMCPJSON is examples/mcp.json: the content of a config file that
// MCPortal creates at the first start. It lists a few servers that run in
// the container image without secrets, with pinned versions, and shows an
// unlock for a whole server (fetch) and for some tools (memory).
//
//go:embed mcp.json
var DefaultMCPJSON []byte
