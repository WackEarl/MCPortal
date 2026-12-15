package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
)

// pinToolsKey reports whether a server field is a misspelling of "pinTools". A
// server whose tools are meant to be pinned must not run unpinned because of a
// typo, so such a field puts the server out of service instead of only warning.
func pinToolsKey(field string) bool {
	if field == "pinTools" {
		return false
	}
	switch strings.NewReplacer("_", "", "-", "").Replace(strings.ToLower(field)) {
	case "pintools", "pintool", "toolpin", "toolpins", "toolpinning", "pinning", "pin", "pins", "pinnedtools":
		return true
	}
	return false
}

// parsePinTools reads "pinTools" of a server: true or false (null is off).
// Anything else is an error, which puts the server out of service: a value
// like "true" or 1 must not be read as off.
func parsePinTools(raw json.RawMessage) (bool, error) {
	raw = bytes.TrimSpace(raw)
	switch string(raw) {
	case "true":
		return true, nil
	case "false", "null":
		return false, nil
	}
	return false, errors.New("must be true or false")
}
