package config

import (
	"bytes"
	"encoding/json"
	"errors"
)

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
