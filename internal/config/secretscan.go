package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
)

// ScanMode says what MCPortal does with a secret it finds in a call.
type ScanMode uint8

// Scan modes.
const (
	// ScanOff does not scan.
	ScanOff ScanMode = iota
	// ScanWarn lets the call or the result pass and reports the finding (log,
	// audit log, event).
	ScanWarn
	// ScanBlock reports the finding and refuses the call, or withholds the
	// result.
	ScanBlock
)

// String is the word of the mode in the configuration.
func (m ScanMode) String() string {
	switch m {
	case ScanWarn:
		return "warn"
	case ScanBlock:
		return "block"
	}
	return "off"
}

// SecretScan is the secret detection of a server ("secretScan"): what happens
// with a secret in the arguments of a call to the server and in a result of
// its tools. A Server holds nil for a server that scans nothing.
type SecretScan struct {
	Arguments ScanMode
	Results   ScanMode
}

// secretScanKey reports whether a server field is a misspelling of
// "secretScan". A server that is meant to be scanned must not run unscanned
// because of a typo, so such a field puts the server out of service instead
// of only warning.
func secretScanKey(field string) bool {
	if field == "secretScan" {
		return false
	}
	switch strings.NewReplacer("_", "", "-", "").Replace(strings.ToLower(field)) {
	case "secretscan", "secretscans", "secretscanning", "secretsscan", "secretsscanning", "scansecrets",
		"secretdetection", "secretsdetection", "detectsecrets", "secretscanner", "secretfilter":
		return true
	}
	return false
}

// parseSecretScan reads "secretScan" of a server. It is strict, because a
// mistake must not leave a server unscanned or scanned in another mode than
// the operator asked for:
//
//   - true is "warn" for arguments and results, false and null scan nothing;
//   - "warn" and "block" apply to both directions;
//   - an object {"arguments": mode, "results": mode} sets each direction, with
//     mode "off", "warn" or "block"; a direction that is missing is off.
//
// Anything else (another word, a number, an unknown field, a field listed
// twice, an empty object) is an error, which puts the server out of service.
// The errors name the problem, not the values.
func parseSecretScan(raw json.RawMessage) (*SecretScan, error) {
	raw = bytes.TrimSpace(raw)
	switch string(raw) {
	case "true":
		return &SecretScan{Arguments: ScanWarn, Results: ScanWarn}, nil
	case "false", "null":
		return nil, nil
	}
	if len(raw) > 0 && raw[0] == '"' {
		m, err := parseScanMode(raw, false)
		if err != nil {
			return nil, err
		}
		return &SecretScan{Arguments: m, Results: m}, nil
	}
	fields, err := decodeHeaderObject(raw)
	switch {
	case errors.Is(err, errDuplicateKey):
		return nil, errors.New("a field is listed twice")
	case err != nil:
		return nil, errors.New(`must be true, false, "warn", "block" or an object with "arguments" and "results"`)
	case len(fields) == 0:
		return nil, errors.New(`the object needs "arguments" or "results"`)
	}
	var s SecretScan
	for name, v := range fields {
		var dst *ScanMode
		switch name {
		case "arguments":
			dst = &s.Arguments
		case "results":
			dst = &s.Results
		default:
			return nil, errors.New(`unknown field (only "arguments" and "results")`)
		}
		if *dst, err = parseScanMode(v, true); err != nil {
			return nil, err
		}
	}
	if s == (SecretScan{}) {
		return nil, nil
	}
	return &s, nil
}

// parseScanMode reads "warn" or "block" (and "off" if allowOff).
func parseScanMode(raw json.RawMessage, allowOff bool) (ScanMode, error) {
	var word string
	if err := json.Unmarshal(raw, &word); err == nil {
		switch word {
		case "warn":
			return ScanWarn, nil
		case "block":
			return ScanBlock, nil
		case "off":
			if allowOff {
				return ScanOff, nil
			}
		}
	}
	if allowOff {
		return ScanOff, errors.New(`a mode must be "off", "warn" or "block"`)
	}
	return ScanOff, errors.New(`a mode must be "warn" or "block"`)
}

// ScanModes returns what the server does with secrets in the arguments of a
// call and in a result. Both are ScanOff for a server without "secretScan".
func (s *Server) ScanModes() (arguments, results ScanMode) {
	if s == nil || s.SecretScan == nil {
		return ScanOff, ScanOff
	}
	return s.SecretScan.Arguments, s.SecretScan.Results
}

func secretScanEqual(a, b *SecretScan) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}
