// Package config reads, validates and reloads the Claude-style mcp.json
// ("mcpServers") and the settings from the environment.
package config

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/WackEarl/mcportal/internal/toolfilter"
)

// Kind is the transport type of a server.
type Kind string

// Server kinds.
const (
	KindStdio Kind = "stdio"
	KindHTTP  Kind = "http"
)

// Limits of the unlock settings.
const (
	DefaultUnlockMaxMinutes = 240
	MaxUnlockMinutes        = 240
)

// Limits of the numeric settings. They keep the products with time.Minute
// and the shift to bytes far away from overflowing.
const (
	// MaxIdleMinutes is the longest idle time of a server (one week).
	MaxIdleMinutes = 7 * 24 * 60
	// MaxBodyMB is the largest request body limit in MiB.
	MaxBodyMB = 4096
)

// Limits of the container wake settings.
const (
	// MaxWakeContainers is the largest number of containers per server.
	MaxWakeContainers = 8
	// DefaultWakeReadyTimeout is the default time to wait for the server
	// after the containers were started.
	DefaultWakeReadyTimeout = 120 * time.Second
	// MaxWakeReadySeconds is the largest readyTimeoutSeconds.
	MaxWakeReadySeconds = 600
)

// ErrInvalidConfig is returned when the file as a whole cannot be used.
var ErrInvalidConfig = errors.New("invalid config")

// Config is a parsed mcp.json.
type Config struct {
	// Servers by name.
	Servers map[string]*Server
	// Warnings are non-fatal findings. They never contain resolved values.
	Warnings []string
}

// Unlock holds the lock settings of a server.
type Unlock struct {
	// Tools are the locked tools (exact names or "prefix*").
	Tools []string
	// MaxMinutes is the longest time-window grant (0..240).
	MaxMinutes int
}

// Wake holds the container wake settings of an HTTP server.
type Wake struct {
	// Containers are started in this order before connecting and stopped
	// in reverse order after idle.
	Containers []string
	// ReadyTimeout bounds the wait for a successful connection after the
	// containers were started.
	ReadyTimeout time.Duration
	// IdleMinutes overrides the server's idle time when set (0: unset).
	IdleMinutes int
}

// Server is one entry of mcpServers after validation and ${VAR}
// substitution.
type Server struct {
	Name        string
	Kind        Kind
	Command     string
	Args        []string
	Env         map[string]string
	URL         string
	Headers     map[string]string
	AllowTools  []string
	DenyTools   []string
	Unlock      *Unlock
	Wake        *Wake
	IdleMinutes int // 0 means: use the global default
	Description string

	// Error is set when the server cannot be served (status config_error).
	// It never contains resolved values.
	Error string

	startHash string
}

// StartHash identifies the start parameters (command, args, env, url,
// headers). It changes whenever the server has to be restarted.
func (s *Server) StartHash() string { return s.startHash }

// Filter returns the tool filter of the server.
func (s *Server) Filter() *toolfilter.Filter {
	return toolfilter.New(s.AllowTools, s.DenyTools)
}

// Locked reports whether tool is locked by the unlock settings.
func (s *Server) Locked(tool string) bool {
	if s.Unlock == nil {
		return false
	}
	return toolfilter.MatchAny(s.Unlock.Tools, tool)
}

// HasUnlock reports whether any served server has unlock settings.
func (c *Config) HasUnlock() bool {
	for _, s := range c.Servers {
		if s.Error == "" && s.Unlock != nil {
			return true
		}
	}
	return false
}

// Names returns the server names in sorted order.
func (c *Config) Names() []string {
	return slices.Sorted(maps.Keys(c.Servers))
}

var knownFields = map[string]bool{
	"command": true, "args": true, "env": true, "type": true, "url": true,
	"headers": true, "allowTools": true, "denyTools": true, "unlock": true,
	"idleMinutes": true, "description": true, "wake": true,
}

// Fields that are recognised but only implemented in later packages. They
// keep the server out of service so that nothing runs with a half-understood
// configuration.
var laterFields = map[string]string{
	"image": "the docker sandbox is not supported yet",
}

// Parse parses and validates data. Values are substituted from lookup. An
// unusable top level returns an error wrapping ErrInvalidConfig; problems of a
// single server are reported in Server.Error so that the others still run.
func Parse(data []byte, lookup LookupFunc) (*Config, error) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(data, &top); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidConfig, jsonErrorText(err))
	}
	cfg := &Config{Servers: map[string]*Server{}}
	for k := range top {
		if k != "mcpServers" {
			cfg.Warnings = append(cfg.Warnings, fmt.Sprintf("top-level field %q is ignored", k))
		}
	}
	raw, ok := top["mcpServers"]
	if !ok {
		return nil, fmt.Errorf("%w: missing mcpServers", ErrInvalidConfig)
	}
	var servers map[string]map[string]json.RawMessage
	if err := json.Unmarshal(raw, &servers); err != nil {
		return nil, fmt.Errorf("%w: mcpServers: %v", ErrInvalidConfig, jsonErrorText(err))
	}
	for _, name := range slices.Sorted(maps.Keys(servers)) {
		s, warnings := parseServer(name, servers[name], lookup)
		cfg.Servers[name] = s
		cfg.Warnings = append(cfg.Warnings, warnings...)
	}
	rejectSharedContainers(cfg)
	slices.Sort(cfg.Warnings)
	return cfg, nil
}

// rejectSharedContainers gives every container to one server only: the
// server that starts a container stops it again when it is idle, which
// would pull it away from a second server that uses it. Of two servers (in
// name order) the first keeps the container, the second is in error.
func rejectSharedContainers(cfg *Config) {
	owner := map[string]string{}
	for _, name := range slices.Sorted(maps.Keys(cfg.Servers)) {
		s := cfg.Servers[name]
		if s.Error != "" || s.Wake == nil {
			continue
		}
		for _, c := range s.Wake.Containers {
			if first, ok := owner[c]; ok {
				s.Error = fmt.Sprintf("wake: container %q is already used by server %q; a container can belong to one server only", c, first)
				break
			}
		}
		if s.Error != "" {
			continue
		}
		for _, c := range s.Wake.Containers {
			owner[c] = name
		}
	}
}

// jsonErrorText describes a JSON error without quoting input.
func jsonErrorText(err error) string {
	if syn, ok := errors.AsType[*json.SyntaxError](err); ok {
		return fmt.Sprintf("syntax error at offset %d", syn.Offset)
	}
	if typ, ok := errors.AsType[*json.UnmarshalTypeError](err); ok {
		return fmt.Sprintf("wrong type for %s (want %s)", typ.Field, typ.Type)
	}
	return "malformed JSON"
}

func validServerName(name string) bool {
	if name == "" || len(name) > 64 {
		return false
	}
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
		default:
			return false
		}
	}
	return true
}

func parseServer(name string, fields map[string]json.RawMessage, lookup LookupFunc) (*Server, []string) {
	s := &Server{Name: name}
	var warnings []string
	fail := func(format string, args ...any) (*Server, []string) {
		s.Error = fmt.Sprintf(format, args...)
		return s, warnings
	}
	if !validServerName(name) {
		return fail("invalid server name (allowed: letters, digits, '-', '_', '.')")
	}
	for _, k := range slices.Sorted(maps.Keys(fields)) {
		if knownFields[k] {
			continue
		}
		if msg, ok := laterFields[k]; ok {
			return fail("%s (field %q)", msg, k)
		}
		if k == "oauth" {
			return fail("upstream OAuth is not supported")
		}
		warnings = append(warnings, fmt.Sprintf("server %q: field %q is not supported and ignored", name, k))
	}
	var err error
	str := func(key string, dst *string) error {
		if v, ok := fields[key]; ok {
			if err := json.Unmarshal(v, dst); err != nil {
				return fmt.Errorf("field %q must be a string", key)
			}
		}
		return nil
	}
	strs := func(key string, dst *[]string) error {
		if v, ok := fields[key]; ok {
			if err := json.Unmarshal(v, dst); err != nil {
				return fmt.Errorf("field %q must be an array of strings", key)
			}
		}
		return nil
	}
	strMap := func(key string, dst *map[string]string) error {
		if v, ok := fields[key]; ok {
			if err := json.Unmarshal(v, dst); err != nil {
				return fmt.Errorf("field %q must be an object of strings", key)
			}
		}
		return nil
	}
	var typ string
	for _, step := range []error{
		str("command", &s.Command), strs("args", &s.Args), strMap("env", &s.Env),
		str("type", &typ), str("url", &s.URL), strMap("headers", &s.Headers),
		strs("allowTools", &s.AllowTools), strs("denyTools", &s.DenyTools),
		str("description", &s.Description),
	} {
		if step != nil {
			return fail("%v", step)
		}
	}
	if v, ok := fields["idleMinutes"]; ok {
		if err := json.Unmarshal(v, &s.IdleMinutes); err != nil || s.IdleMinutes < 1 || s.IdleMinutes > MaxIdleMinutes {
			return fail("field \"idleMinutes\" must be an integer from 1 to %d", MaxIdleMinutes)
		}
	}
	if v, ok := fields["unlock"]; ok {
		if s.Unlock, err = parseUnlock(v); err != nil {
			// Fail closed: a typo must never leave a server unlocked.
			return fail("unlock: %v", err)
		}
	}
	if v, ok := fields["wake"]; ok {
		if s.Wake, err = parseWake(v); err != nil {
			return fail("wake: %v", err)
		}
	}

	switch {
	case typ == "sse" || typ == "unix" || typ == "tcp":
		return fail("type %q is not supported", typ)
	case typ == "docker":
		return fail("the docker sandbox is not supported yet")
	case typ == "http" || typ == "streamable-http" || (typ == "" && s.URL != ""):
		s.Kind = KindHTTP
		if s.URL == "" {
			return fail("http server without url")
		}
		if s.Command != "" {
			return fail("both command and url are set")
		}
	case typ == "stdio" || (typ == "" && s.Command != ""):
		s.Kind = KindStdio
		if s.Command == "" {
			return fail("stdio server without command")
		}
	case typ == "":
		return fail("neither command nor url is set")
	default:
		return fail("type %q is not supported", typ)
	}

	if err := s.substitute(lookup); err != nil {
		return fail("%v", err)
	}
	if s.Kind == KindHTTP && !strings.HasPrefix(s.URL, "http://") && !strings.HasPrefix(s.URL, "https://") {
		return fail("url must start with http:// or https://")
	}
	if s.Wake != nil && s.Kind != KindHTTP {
		return fail("wake is only supported for http servers")
	}
	if s.Kind == KindStdio {
		warnings = append(warnings, unpinnedWarnings(name, s.Command, s.Args)...)
	}
	s.startHash = hashStart(s)
	return s, warnings
}

func parseUnlock(raw json.RawMessage) (*Unlock, error) {
	raw = bytes.TrimSpace(raw)
	switch string(raw) {
	case "true":
		return &Unlock{Tools: []string{"*"}, MaxMinutes: DefaultUnlockMaxMinutes}, nil
	case "false", "null":
		return nil, nil
	}
	var obj struct {
		Tools      *[]string `json:"tools"`
		MaxMinutes *int      `json:"maxMinutes"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&obj); err != nil {
		return nil, errors.New("must be true or an object with only \"tools\" and \"maxMinutes\"")
	}
	u := &Unlock{Tools: []string{"*"}, MaxMinutes: DefaultUnlockMaxMinutes}
	if obj.Tools != nil {
		if len(*obj.Tools) == 0 {
			return nil, errors.New("\"tools\" must not be empty")
		}
		u.Tools = *obj.Tools
	}
	if obj.MaxMinutes != nil {
		if *obj.MaxMinutes < 0 || *obj.MaxMinutes > MaxUnlockMinutes {
			return nil, fmt.Errorf("\"maxMinutes\" must be between 0 and %d", MaxUnlockMinutes)
		}
		u.MaxMinutes = *obj.MaxMinutes
	}
	return u, nil
}

func parseWake(raw json.RawMessage) (*Wake, error) {
	var obj struct {
		Containers          []string `json:"containers"`
		ReadyTimeoutSeconds *int     `json:"readyTimeoutSeconds"`
		IdleMinutes         *int     `json:"idleMinutes"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&obj); err != nil {
		return nil, errors.New("must be an object with only \"containers\", \"readyTimeoutSeconds\" and \"idleMinutes\"")
	}
	if len(obj.Containers) == 0 || len(obj.Containers) > MaxWakeContainers {
		return nil, fmt.Errorf("\"containers\" must list 1 to %d container names", MaxWakeContainers)
	}
	seen := map[string]bool{}
	for _, c := range obj.Containers {
		if !validContainerName(c) {
			return nil, errors.New("\"containers\" holds an invalid container name")
		}
		if seen[c] {
			return nil, errors.New("\"containers\" lists a container twice")
		}
		seen[c] = true
	}
	w := &Wake{Containers: obj.Containers, ReadyTimeout: DefaultWakeReadyTimeout}
	if obj.ReadyTimeoutSeconds != nil {
		if *obj.ReadyTimeoutSeconds < 1 || *obj.ReadyTimeoutSeconds > MaxWakeReadySeconds {
			return nil, fmt.Errorf("\"readyTimeoutSeconds\" must be an integer from 1 to %d", MaxWakeReadySeconds)
		}
		w.ReadyTimeout = time.Duration(*obj.ReadyTimeoutSeconds) * time.Second
	}
	if obj.IdleMinutes != nil {
		if *obj.IdleMinutes < 1 || *obj.IdleMinutes > MaxIdleMinutes {
			return nil, fmt.Errorf("\"idleMinutes\" must be an integer from 1 to %d", MaxIdleMinutes)
		}
		w.IdleMinutes = *obj.IdleMinutes
	}
	return w, nil
}

// validContainerName follows Docker's rule for container names:
// [a-zA-Z0-9][a-zA-Z0-9_.-]*, here at most 128 characters.
func validContainerName(name string) bool {
	if name == "" || len(name) > 128 {
		return false
	}
	for i, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case i > 0 && (r == '_' || r == '.' || r == '-'):
		default:
			return false
		}
	}
	return true
}

func (s *Server) substitute(lookup LookupFunc) error {
	var err error
	one := func(field string, v *string) {
		if err != nil {
			return
		}
		var out string
		if out, err = Expand(*v, lookup); err != nil {
			err = fmt.Errorf("%s: %w", field, err)
			return
		}
		*v = out
	}
	one("command", &s.Command)
	for i := range s.Args {
		one("args", &s.Args[i])
	}
	for _, k := range slices.Sorted(maps.Keys(s.Env)) {
		v := s.Env[k]
		one("env."+k, &v)
		s.Env[k] = v
	}
	one("url", &s.URL)
	for _, k := range slices.Sorted(maps.Keys(s.Headers)) {
		v := s.Headers[k]
		one("headers."+k, &v)
		s.Headers[k] = v
	}
	return err
}

func hashStart(s *Server) string {
	h := sha256.New()
	// json.Marshal sorts map keys, so the encoding is canonical.
	enc, _ := json.Marshal(struct { //nolint:errchkjson // only strings, slices and maps of strings
		Kind    Kind
		Command string
		Args    []string
		Env     map[string]string
		URL     string
		Headers map[string]string
		// Omitted without wake, so existing hashes stay the same.
		Wake []string `json:",omitempty"`
	}{s.Kind, s.Command, s.Args, s.Env, s.URL, s.Headers, wakeContainers(s)})
	h.Write(enc)
	return hex.EncodeToString(h.Sum(nil))
}

func wakeContainers(s *Server) []string {
	if s.Wake == nil {
		return nil
	}
	return s.Wake.Containers
}

// unpinnedWarnings warns about npx/uvx packages with @latest or no version.
func unpinnedWarnings(name, command string, args []string) []string {
	base := command
	if i := strings.LastIndexByte(base, '/'); i >= 0 {
		base = base[i+1:]
	}
	if base != "npx" && base != "uvx" {
		return nil
	}
	// Options whose value is the package itself, and options with an
	// unrelated value.
	pkgOpts := map[string]bool{"--package": true, "--from": true, "-p": base == "npx"}
	valueOpts := map[string]bool{"--python": true, "--with": true, "--index-url": true, "-p": base == "uvx"}
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case pkgOpts[a]:
			if i+1 < len(args) {
				return checkPinned(name, base, args[i+1])
			}
			return nil
		case valueOpts[a]:
			i++
		case strings.HasPrefix(a, "-"):
		default:
			return checkPinned(name, base, a)
		}
	}
	return nil
}

func checkPinned(name, base, pkg string) []string {
	if strings.HasPrefix(pkg, "git+") || (base == "uvx" && strings.Contains(pkg, "==")) {
		return nil
	}
	ver := ""
	if at := strings.LastIndexByte(pkg, '@'); at > 0 {
		ver = pkg[at+1:]
	}
	if ver == "" || ver == "latest" {
		return []string{fmt.Sprintf("server %q: package is not pinned to a version", name)}
	}
	return nil
}
