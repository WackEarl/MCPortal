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
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/WackEarl/mcportal/internal/argrules"
	"github.com/WackEarl/mcportal/internal/events"
	"github.com/WackEarl/mcportal/internal/packages"
	"github.com/WackEarl/mcportal/internal/toolfilter"
)

// Kind is the transport type of a server.
type Kind string

// Server kinds.
const (
	KindStdio Kind = "stdio"
	KindHTTP  Kind = "http"
	// KindDocker is a stdio server in a locked-down container (sandbox).
	KindDocker Kind = "docker"
	// KindDownload is a server that MCPortal runs itself: it loads files from
	// the allowed hosts into the allowed directories.
	KindDownload Kind = "download"
)

// Limits of the unlock settings.
const (
	DefaultUnlockMaxMinutes = 240
	MaxUnlockMinutes        = 240
	// MaxUnlockTools is the most tools one unlock request can name, and the
	// default of maxTools.
	MaxUnlockTools = 8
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

// Limits and defaults of the docker sandbox settings.
const (
	// DefaultSandboxMemory is the memory limit of a sandbox container.
	DefaultSandboxMemory = 512 << 20
	// MinSandboxMemory and MaxSandboxMemory bound the "memory" setting.
	MinSandboxMemory = 16 << 20
	MaxSandboxMemory = 16 << 30
	// DefaultSandboxUser is the user:group of the container's process: nobody.
	DefaultSandboxUser = "65534:65534"
	// DefaultSandboxCPUs is the CPU limit; MinSandboxCPUs and MaxSandboxCPUs
	// bound the "cpus" setting.
	DefaultSandboxCPUs = 1.0
	MinSandboxCPUs     = 0.1
	MaxSandboxCPUs     = 64.0
	// SandboxNetworkNone is the default network mode: no network at all.
	SandboxNetworkNone = "none"
	// SandboxNetworkBridge is the only other mode: Docker's default bridge.
	SandboxNetworkBridge = "bridge"
)

// ErrInvalidConfig is returned when the file as a whole cannot be used.
var ErrInvalidConfig = errors.New("invalid config")

// Config is a parsed mcp.json.
type Config struct {
	// Servers by name.
	Servers map[string]*Server
	// Access is the per-bot server access list ("bots"); never nil.
	Access *Access
	// Events are the valid receivers of signed events ("events"), by name.
	Events []events.Receiver
	// Provision are the bots whose tokens are created at start from files
	// ("provision.bots"), sorted by name.
	Provision []ProvisionBot
	// SecretFiles are the files that ${file:...} references of the config
	// named, with the state they were read in (a hash, never content), sorted
	// by path. The watcher reloads when one of them changes.
	SecretFiles []SecretFile
	// Warnings are non-fatal findings. They never contain resolved values.
	Warnings []string
}

// Unlock holds the lock settings of a server.
type Unlock struct {
	// Tools are the locked tools (exact names or "prefix*"). Empty only
	// with LockUnlessReadOnly.
	Tools []string
	// LockUnlessReadOnly also locks every tool that the server does not
	// report with readOnlyHint: true (a tool without annotations, or one
	// that is not in the tool list, counts as not read-only). It adds to
	// Tools and never takes a tool out of it.
	LockUnlessReadOnly bool
	// Rules lock a tool only for the calls whose arguments they match (see
	// internal/argrules). They add to Tools and LockUnlessReadOnly and never open
	// a tool that these lock.
	Rules []argrules.Rule
	// MaxMinutes is the longest time-window grant (0..240).
	MaxMinutes int
	// MaxTools is how many tools one unlock request can name (1..8); 0 means
	// that it is not set. Read it with ToolLimit.
	MaxTools int
}

// ToolLimit returns how many tools one unlock request can name: maxTools, or
// the default if it is not set.
func (u *Unlock) ToolLimit() int {
	if u.MaxTools == 0 {
		return MaxUnlockTools
	}
	return u.MaxTools
}

// Wake holds the container wake settings of an HTTP server.
type Wake struct {
	// Containers are started in this order before connecting and stopped
	// in reverse order after idle.
	Containers []string
	// ConflictsWith names containers that must not run while this server
	// is woken. MCPortal only looks at them, it never stops them.
	ConflictsWith []string
	// ReadyTimeout bounds the wait for a successful connection after the
	// containers were started.
	ReadyTimeout time.Duration
	// IdleMinutes overrides the server's idle time when set (0: unset).
	IdleMinutes int
}

// Sandbox holds the settings of a docker sandbox server. Everything else of
// the container (read-only root, no capabilities, limits, no mounts) is
// fixed by MCPortal and not configurable.
type Sandbox struct {
	// Image is the image reference, always pinned by digest.
	Image string
	// Network is SandboxNetworkNone (default) or SandboxNetworkBridge.
	Network string
	// MemoryBytes is the memory limit (swap is off).
	MemoryBytes int64
	// User is "uid" or "uid:gid" of the container's process, numeric and not
	// root (default DefaultSandboxUser).
	User string
	// NanoCPUs is the CPU limit in 1e-9 CPUs (default one CPU).
	NanoCPUs int64
}

// Server is one entry of mcpServers after validation and ${VAR}
// substitution.
type Server struct {
	Name    string
	Kind    Kind
	Command string
	// Package is the fixed package of a stdio server that is started from
	// an installed package instead of Command. Command stays empty. It can
	// also be set when Error is not empty and then does not mean that the
	// server can be started.
	Package     *packages.Ref
	Args        []string
	Env         map[string]string
	URL         string
	Headers     map[string]string
	AllowTools  []string
	DenyTools   []string
	Unlock      *Unlock
	Wake        *Wake
	Sandbox     *Sandbox  // set for KindDocker only
	Download    *Download // set for KindDownload only
	IdleMinutes int       // 0 means: use the global default
	Description string
	// RateLimits are the call limits by exact tool name ("rateLimit"); nil
	// without.
	RateLimits map[string]Rate
	// PinTools turns tool pinning on ("pinTools"): only tool definitions that
	// the operator approved reach a bot, see internal/toolpin.
	PinTools bool
	// SecretScan is the detection of secrets in the arguments of calls and in
	// results ("secretScan"); nil without.
	SecretScan *SecretScan
	// RedactResults are the fields whose values are taken out of results
	// ("redactResults"); nil without.
	RedactResults []FieldRule
	// OmitResultFields are the fields that are left out of results
	// ("omitResultFields"); nil without. It saves tokens and protects nothing.
	OmitResultFields []FieldRule

	// PerBot is set for a template: a server whose url or header values hold
	// ${bot.…} references. URL and Headers then hold them as written, and
	// ForBot resolves the server for one bot.
	PerBot bool
	// BrokenTemplate is set for a server with an Error whose url or header
	// values hold ${bot.…} references: it was meant to be a template. PerBot can
	// be false for it, because the check of the template was not reached or failed.
	BrokenTemplate bool

	// Error is set when the server cannot be served (status config_error).
	// It never contains resolved values.
	Error string

	startHash string
	// snapHash, set on the instance of a template, is the start hash of the
	// template: tool snapshots belong to the logical server.
	snapHash string
	// tmpl is how a template is resolved (PerBot only).
	tmpl *botTemplate
}

// SnapshotHash is the hash that the saved tool list of the server is keyed
// with: the start hash, and for the instance of a template that of the
// template, so that all instances share one list.
func (s *Server) SnapshotHash() string {
	if s.snapHash != "" {
		return s.snapHash
	}
	return s.startHash
}

// StartHash identifies the start parameters (command, args, env, url,
// headers). It changes whenever the server has to be restarted.
func (s *Server) StartHash() string { return s.startHash }

// Filter returns the tool filter of the server.
func (s *Server) Filter() *toolfilter.Filter {
	return toolfilter.New(s.AllowTools, s.DenyTools)
}

// Locked reports whether tool is locked by the unlock settings. readOnly says
// whether the server reported readOnlyHint: true for the tool; pass false if
// that is not known (it locks more, never less). The hint is the server's own
// claim and is not trusted: it only matters for a server with
// LockUnlessReadOnly, it can only keep a tool open that no pattern of Tools
// matches, and it never opens a tool that Tools names.
func (s *Server) Locked(tool string, readOnly bool) bool {
	if s.Unlock == nil {
		return false
	}
	if toolfilter.MatchAny(s.Unlock.Tools, tool) {
		return true
	}
	return s.Unlock.LockUnlessReadOnly && !readOnly
}

// RuleLocks returns the number (1-based) of the first rule of the unlock
// settings that locks a call of tool with args, the canonical arguments of the
// call, or 0. It does not look at Tools or LockUnlessReadOnly: Locked is the
// decision for them.
func (s *Server) RuleLocks(tool string, args []byte) int {
	if s.Unlock == nil {
		return 0
	}
	return argrules.Match(s.Unlock.Rules, tool, args)
}

// HasRules reports whether a rule of the unlock settings is about tool, so that
// some calls of it are locked even if Locked is false.
func (s *Server) HasRules(tool string) bool {
	return s.Unlock != nil && argrules.Applicable(s.Unlock.Rules, tool)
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

// plainFields are the fields of a server that are read without serverFields
// (readPlainFields and idleMinutes).
var plainFields = []string{
	"command", "args", "env", "type", "url", "headers", "idleMinutes", "description",
	"image", "network", "memory", "user", "cpus", "package", "bin", "python",
	"hosts", "directories", "maxMB", "timeoutMinutes",
}

// knownFields is every field of a server: the plain fields and the keys of
// serverFields. Nothing else is listed, so a field cannot be known without
// being read.
var knownFields = func() map[string]bool {
	m := map[string]bool{}
	for _, k := range plainFields {
		m[k] = true
	}
	for _, f := range serverFields {
		m[f.key] = true
	}
	return m
}()

// sandboxFields are the fields that only make sense for type "docker". On
// any other server they put it out of service (a typo must never leave a
// server running without the isolation the operator asked for).
var sandboxFields = []string{"image", "network", "memory", "user", "cpus"}

// Parse parses and validates data. Values are substituted from lookup, and
// from the files of ${file:...} references (see WithSecretsDir). An
// unusable top level returns an error wrapping ErrInvalidConfig; problems of a
// single server (a missing variable, a file that cannot be used) are reported
// in Server.Error so that the others still run.
func Parse(data []byte, lookup LookupFunc, opts ...Option) (*Config, error) {
	files := newSecretReader(newSecretOptions(opts))
	rs := &resolver{lookup: lookup, files: files}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(data, &top); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidConfig, jsonErrorText(err))
	}
	// A key that is listed twice has its last value used without a word: a second
	// "bots" or "denyTools" that is empty would take the restriction away. Outside
	// the servers this makes the whole config invalid, inside a server only that
	// server.
	dups := findDuplicateKeys(data)
	if dups.outside != "" {
		return nil, fmt.Errorf("%w: %s", ErrInvalidConfig, dups.outside)
	}
	cfg := &Config{Servers: map[string]*Server{}, Access: &Access{}}
	for _, k := range slices.Sorted(maps.Keys(top)) {
		// Without "bots" every bot may use every server: a misspelt "bots" must
		// not do that (fail closed), so the whole config is refused.
		if misspeltBots(k) {
			return nil, fmt.Errorf("%w: top-level field %q is not supported; the access lists of the bots are in \"bots\"", ErrInvalidConfig, k)
		}
		// Likewise a misspelt "roles" or "defaultRole": the roles would be
		// gone and the bots with them unrestricted or without servers.
		if misspeltRoles(k) {
			return nil, fmt.Errorf("%w: top-level field %q is not supported; the roles are in \"roles\"", ErrInvalidConfig, k)
		}
		if misspeltDefaultRole(k) {
			return nil, fmt.Errorf("%w: top-level field %q is not supported; the role of the bots without an entry is \"defaultRole\"", ErrInvalidConfig, k)
		}
		if !topLevelFields[k] {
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
		s, warnings := parseServer(name, servers[name], rs)
		// The first mistake stays: a duplicate does not replace the message
		// of an error that the server already has.
		if msg := dups.inServer[name]; msg != "" && s.Error == "" {
			s.Error = msg
		}
		cfg.Servers[name] = s
		cfg.Warnings = append(cfg.Warnings, warnings...)
	}
	rejectSharedContainers(cfg)
	if hasAccessFields(top) {
		access, warnings, err := parseAccess(top, cfg.Servers, dups)
		if err != nil {
			return nil, err
		}
		cfg.Access = access
		cfg.Warnings = append(cfg.Warnings, warnings...)
	}
	if rawEvents, ok := top["events"]; ok {
		receivers, warnings, err := parseEvents(rawEvents, rs, cfg.Servers)
		if err != nil {
			return nil, err
		}
		cfg.Events = receivers
		cfg.Warnings = append(cfg.Warnings, warnings...)
	}
	if rawProvision, ok := top["provision"]; ok {
		bots, warnings, err := parseProvision(rawProvision)
		if err != nil {
			return nil, err
		}
		cfg.Provision = bots
		cfg.Warnings = append(cfg.Warnings, warnings...)
	}
	dups.applyTo(cfg)
	cfg.SecretFiles = files.files()
	cfg.Warnings = append(cfg.Warnings, files.warnings()...)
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

// serverField is a field of a server whose value is read by a function of its
// own. The table below is the one place that knows them, in the order they are
// read.
//
// A field that protects the server has typos: the spellings (lower case, without
// "_" and "-") that are a misspelling of key. A server that is meant to be
// locked, filtered, limited, pinned or scanned must not run without it because
// of a typo, so such a field puts the server out of service instead of only
// being warned about (fail closed); hint names the right field in the error.
//
// A field whose parse is nil is read elsewhere (the tool filter is read with
// the plain fields); it is in the table only for the check of its misspellings.
type serverField struct {
	key   string
	typos []string
	hint  string
	// inside are the settings (as fieldKey spells them) that belong inside this
	// field and not on the server: given there they are an error that says so.
	inside []string
	parse  func(s *Server, raw json.RawMessage) error
}

// serverFields are read after the plain ones. The wake settings have no check
// for a misspelt name: a server whose "wake" is misspelt does not wake its
// containers and fails (it does not run with less protection), so a warning is
// enough.
var serverFields = []serverField{
	{
		key: "allowTools",
		typos: []string{"allowtools", "allowtool", "allowedtools", "allowlist", "toolallowlist", "whitelist", "toolwhitelist", "includetools", "onlytools", "tools",
			"includedtools", "allowedtool", "allow", "allowed", "exposetools", "visibletools", "enabletools", "enabledtools", "toolfilter", "toolsfilter", "allowtolls"},
		hint: `the tool filter is "allowTools"`,
	},
	{
		key: "denyTools",
		typos: []string{"denytools", "denytool", "deniedtools", "denylist", "tooldenylist", "blocklist", "blacklist", "toolblocklist", "toolblacklist",
			"blocktools", "blockedtools", "disabletools", "disabledtools", "excludetools", "hidetools", "hiddentools",
			"excludedtools", "deny", "denied", "blocked", "disallowtools", "disallowedtools", "denytolls"},
		hint: `the tool filter is "denyTools"`,
	},
	{
		key: "unlock",
		typos: []string{"unlock", "unlocks", "unlocked", "unlocking", "unlocktools", "unlockrule", "unlockrules", "unlocktool", "unlocksetting", "unlocksettings", "requireunlock", "requiresunlock",
			"lock", "locks", "locked", "locking", "locktool", "locktools", "lockedtool", "lockedtools", "lockrule", "lockrules", "toollock", "toollocks",
			"approval", "approvals", "approve", "requireapproval", "requiresapproval", "needsapproval", "approvalrequired"},
		hint: `the unlock settings are in "unlock"`,
		// The settings of unlock, put on the server by mistake: the server would
		// run without the lock that the operator meant.
		inside: []string{"maxminutes", "maxtools", "lockunlessreadonly", "readonly", "rules"},
		parse: func(s *Server, raw json.RawMessage) (err error) {
			s.Unlock, err = parseUnlock(raw)
			return err
		},
	},
	{
		key: "rateLimit", typos: []string{"ratelimit", "ratelimits"},
		hint: `the call limits are in "rateLimit"`,
		parse: func(s *Server, raw json.RawMessage) (err error) {
			s.RateLimits, err = parseRateLimit(raw)
			return err
		},
	},
	{
		key:   "pinTools",
		typos: []string{"pintools", "pintool", "toolpin", "toolpins", "toolpinning", "pinning", "pin", "pins", "pinnedtools", "pintolls"},
		hint:  `tool pinning is "pinTools"`,
		parse: func(s *Server, raw json.RawMessage) (err error) {
			s.PinTools, err = parsePinTools(raw)
			return err
		},
	},
	{
		key: "secretScan",
		typos: []string{"secretscan", "secretscans", "secretscanning", "secretsscan", "secretsscanning", "scansecrets",
			"secretdetection", "secretsdetection", "detectsecrets", "secretscanner", "secretfilter"},
		hint: `the secret detection is "secretScan"`,
		parse: func(s *Server, raw json.RawMessage) (err error) {
			s.SecretScan, err = parseSecretScan(raw)
			return err
		},
	},
	{
		key: "redactResults",
		typos: []string{"redactresults", "redactresult", "redact", "redacts", "redacted", "redacting", "redaction", "redactions",
			"redactfield", "redactfields", "redactedfields", "redactkeys", "redactvalues", "redacttools", "redactrule", "redactrules",
			"redactoutput", "redactoutputs", "redactresponse", "redactresponses", "redactanswers", "redactsecrets",
			"resultredaction", "resultredactions", "resultsredaction", "redactionrules", "redactionfields",
			"maskresult", "maskresults", "maskfields", "hidefields", "hideresults"},
		hint: `the redaction of results is in "redactResults"`,
		parse: func(s *Server, raw json.RawMessage) (err error) {
			s.RedactResults, err = parseFieldRules(raw)
			return err
		},
	},
	// No check for a misspelt name: the field protects nothing.
	{key: "omitResultFields", parse: func(s *Server, raw json.RawMessage) (err error) {
		s.OmitResultFields, err = parseFieldRules(raw)
		return err
	}},
	{key: "wake", parse: func(s *Server, raw json.RawMessage) (err error) {
		s.Wake, err = parseWake(raw)
		return err
	}},
}

// topLevelFields are the fields of the top level that MCPortal reads; any other
// is ignored with a warning.
var topLevelFields = map[string]bool{"mcpServers": true, "bots": true, "roles": true, "defaultRole": true, "events": true, "provision": true}

// hasAccessFields reports whether the config says anything about who may use
// which server.
func hasAccessFields(top map[string]json.RawMessage) bool {
	_, bots := top["bots"]
	_, roles := top["roles"]
	_, def := top["defaultRole"]
	return bots || roles || def
}

// rolesTypos are the misspellings of the top-level field "roles" (spelt like
// the typos of botsTypos).
var rolesTypos = []string{"roles", "role", "rolle", "rollen", "rols", "rolls", "botroles", "botrole", "rolelist", "rolelists", "roledefs",
	"roledefinitions", "roleaccess", "accessroles", "permissionroles", "userroles"}

// defaultRoleTypos are the misspellings of the top-level field "defaultRole".
var defaultRoleTypos = []string{"defaultrole", "defaultroles", "defaultrolle", "defaultrol", "defaultrolename", "defrole", "rolesdefault", "roledefault",
	"rolledefault", "standardrole", "standardrolle", "defaultbotrole", "botdefaultrole", "fallbackrole"}

// misspeltRoles reports whether name is a misspelling of "roles" (and not
// "roles").
func misspeltRoles(name string) bool {
	return name != "roles" && isMisspelling(fieldKey(name), rolesTypos, "roles")
}

// misspeltDefaultRole reports whether name is a misspelling of "defaultRole"
// (and not "defaultRole").
func misspeltDefaultRole(name string) bool {
	return name != "defaultRole" && isMisspelling(fieldKey(name), defaultRoleTypos, "defaultRole")
}

// botsTypos are the misspellings of the top-level field "bots" (spelt like the
// typos of serverField). Words that other tools use for something else
// ("clients", "permissions") are not on it: they could one day be a field.
var botsTypos = []string{"bots", "bot", "botaccess", "botsaccess", "botlist", "botlists", "botservers", "botpermissions", "perbot",
	"access", "accesslist", "accesslists", "acl",
	"botacl", "botacls", "botsacl", "botaccesslist", "botaccesslists", "botsaccesslist", "accesscontrol", "accesscontrollist",
	"botperms", "botpermission", "botfilter", "botfilters", "bottools", "perbotaccess",
	"accesss"} //nolint:misspell // listed on purpose: a slip of "access"

// misspeltBots reports whether name is a misspelling of "bots" (and not "bots").
func misspeltBots(name string) bool {
	return name != "bots" && isMisspelling(fieldKey(name), botsTypos, "bots")
}

// misspelt returns the field of serverFields that name is a misspelling of.
// name is not a known field (the caller has excluded those): "unlock" is on the
// list of the field "unlock" so that "Unlock" and "unlock " are found.
func misspelt(name string) (serverField, bool) {
	n := fieldKey(name)
	for _, f := range serverFields {
		if len(f.typos) > 0 && isMisspelling(n, f.typos, f.key) {
			return f, true
		}
	}
	return serverField{}, false
}

// misplaced returns the field of serverFields that name is a setting of: a
// setting of unlock given on the server itself.
func misplaced(name string) (serverField, bool) {
	n := fieldKey(name)
	for _, f := range serverFields {
		if slices.Contains(f.inside, n) {
			return f, true
		}
	}
	return serverField{}, false
}

// serverParser holds what the steps of parseServer share.
type serverParser struct {
	s        *Server
	name     string
	fields   map[string]json.RawMessage
	warnings []string

	// Read with the plain fields, used when the kind is known.
	typ                                  string
	sbImage, sbNetwork, sbMemory, sbUser string
	pkgSpec, pkgBin, pkgPython           string
}

// parseServer reads one server in three steps: its fields (what each says),
// its kind (stdio, http, docker or download, and what that kind needs) and what holds
// only once the whole server is known. A mistake in any step puts the server
// out of service (Error is set, and the warnings so far stay): nothing is
// skipped or defaulted.
func parseServer(name string, fields map[string]json.RawMessage, rs *resolver) (*Server, []string) {
	p := &serverParser{s: &Server{Name: name}, name: name, fields: fields}
	err := p.readFields()
	if err == nil {
		err = p.checkKind(rs)
	}
	if err != nil {
		p.s.Error = err.Error()
		if p.s.Package == nil {
			p.s.Package = namedPackage(fields)
		}
		p.s.BrokenTemplate = namesBot(fields)
		return p.s, p.warnings
	}
	p.finish()
	return p.s, p.warnings
}

// namedPackage reads only "package", "bin" and "python" of a server that has
// an error, so that "packages prune" knows that the package is still named in
// the config. It returns nil when one of the three cannot be read.
func namedPackage(fields map[string]json.RawMessage) *packages.Ref {
	var spec, bin, python string
	// A value of another type stays empty, which parsePackage refuses.
	_ = json.Unmarshal(fields["package"], &spec)
	_ = json.Unmarshal(fields["bin"], &bin)
	_ = json.Unmarshal(fields["python"], &python)
	ref, err := parsePackage(fields, "", spec, bin, python)
	if err != nil {
		return nil // the server already has an error of its own
	}
	return ref
}

// namesBot reports whether the url or a header value of a server that has an
// error holds a ${bot.…} reference, well formed or not.
func namesBot(fields map[string]json.RawMessage) bool {
	var url string
	var headers map[string]string
	// A value of another type stays empty; the other headers are still read.
	_ = json.Unmarshal(fields["url"], &url)
	_ = json.Unmarshal(fields["headers"], &headers)
	if hasBotRef(url) {
		return true
	}
	for _, v := range headers {
		if hasBotRef(v) {
			return true
		}
	}
	return false
}

// readFields is step 1: the name, the fields that are not known, the plain
// fields and the fields of serverFields.
func (p *serverParser) readFields() error {
	if !validServerName(p.name) {
		return errors.New("invalid server name (allowed: letters, digits, '-', '_', '.')")
	}
	if err := p.checkUnknownFields(); err != nil {
		return err
	}
	if err := p.readPlainFields(); err != nil {
		return err
	}
	if v, ok := p.fields["idleMinutes"]; ok {
		if err := json.Unmarshal(v, &p.s.IdleMinutes); err != nil || p.s.IdleMinutes < 1 || p.s.IdleMinutes > MaxIdleMinutes {
			return fmt.Errorf("field \"idleMinutes\" must be an integer from 1 to %d", MaxIdleMinutes)
		}
	}
	for _, f := range serverFields {
		if v, ok := p.fields[f.key]; ok && f.parse != nil {
			if err := f.parse(p.s, v); err != nil {
				// Fail closed: a mistake must never leave a server without
				// the limit, lock, pinning or scan the operator asked for.
				return fmt.Errorf("%s: %w", f.key, err)
			}
		}
	}
	return nil
}

// checkUnknownFields refuses what cannot be read and warns about the rest. The
// fields are looked at in sorted order, so the first mistake is always the same.
func (p *serverParser) checkUnknownFields() error {
	for _, k := range slices.Sorted(maps.Keys(p.fields)) {
		if knownFields[k] {
			continue
		}
		if k == "oauth" {
			return errors.New("upstream OAuth is not supported")
		}
		if f, ok := misspelt(k); ok {
			return fmt.Errorf("field %q is not supported; %s", k, f.hint)
		}
		if f, ok := misplaced(k); ok {
			return fmt.Errorf("field %q is not supported on the server; it belongs inside %q", k, f.key)
		}
		p.warnings = append(p.warnings, fmt.Sprintf("server %q: field %q is not supported and ignored", p.name, k))
	}
	return nil
}

// readPlainFields reads the fields that are a string, a list or a map of
// strings. All of them are read, and the first mistake in the order below is
// the one that is reported.
func (p *serverParser) readPlainFields() error {
	s := p.s
	str := func(key string, dst *string) error {
		if v, ok := p.fields[key]; ok {
			if err := json.Unmarshal(v, dst); err != nil {
				return fmt.Errorf("field %q must be a string", key)
			}
		}
		return nil
	}
	strs := func(key string, dst *[]string) error {
		if v, ok := p.fields[key]; ok {
			if err := json.Unmarshal(v, dst); err != nil {
				return fmt.Errorf("field %q must be an array of strings", key)
			}
		}
		return nil
	}
	// A pattern that can never match would leave the server with more tools than
	// the operator meant, and so would an empty allowTools, which allows all.
	patterns := func(key string, dst *[]string) error {
		if err := strs(key, dst); err != nil {
			return err
		}
		if !validToolPatterns(*dst) {
			return fmt.Errorf("field %q %s", key, invalidToolPattern)
		}
		return nil
	}
	allowTools := func() error {
		if err := patterns("allowTools", &s.AllowTools); err != nil {
			return err
		}
		if _, ok := p.fields["allowTools"]; ok && len(s.AllowTools) == 0 {
			return errors.New("field \"allowTools\" must not be empty (leave it out to allow every tool)")
		}
		return nil
	}
	strMap := func(key string, dst *map[string]string) error {
		if v, ok := p.fields[key]; ok {
			if err := json.Unmarshal(v, dst); err != nil {
				return fmt.Errorf("field %q must be an object of strings", key)
			}
		}
		return nil
	}
	for _, step := range []error{
		str("command", &s.Command), strs("args", &s.Args), strMap("env", &s.Env),
		str("type", &p.typ), str("url", &s.URL), strMap("headers", &s.Headers),
		allowTools(), patterns("denyTools", &s.DenyTools),
		str("description", &s.Description),
		str("image", &p.sbImage), str("network", &p.sbNetwork), str("memory", &p.sbMemory), str("user", &p.sbUser),
		str("package", &p.pkgSpec), str("bin", &p.pkgBin), str("python", &p.pkgPython),
	} {
		if step != nil {
			return step
		}
	}
	return nil
}

// invalidToolPattern says what is wrong with a list of tool patterns.
const invalidToolPattern = `holds an invalid tool name (use an exact name or a prefix ending in "*", without spaces)`

// validToolPatterns reports whether every element of list is a tool pattern. A
// ${bot.…} reference passes here: rejectBotRefs refuses it with a message of its
// own, for every list that is checked with this function.
func validToolPatterns(list []string) bool {
	return !slices.ContainsFunc(list, func(p string) bool { return !toolfilter.ValidPattern(p) && !hasBotRef(p) })
}

// checkHeaderNames refuses a header that cannot be sent and one that is given
// twice in different case: which of the two values is sent would be chance. An
// invalid name is not repeated, it may be a value in the wrong place.
func checkHeaderNames(headers map[string]string) error {
	seen := make(map[string]bool, len(headers))
	for _, k := range slices.Sorted(maps.Keys(headers)) {
		if !validHeaderName(k) {
			return errors.New("headers: a name is not a valid HTTP header name")
		}
		id := strings.ToLower(k)
		if seen[id] {
			return fmt.Errorf("headers: %q is listed twice (upper and lower case are the same)", k)
		}
		seen[id] = true
	}
	return nil
}

// checkKind is step 2: it settles the kind of the server and checks what that
// kind needs and what it must not have.
func (p *serverParser) checkKind(rs *resolver) error {
	s := p.s
	if err := p.rejectBotRefs(); err != nil {
		return err
	}
	if err := p.setKind(rs.files.o); err != nil {
		return err
	}
	if s.Kind == KindHTTP {
		if err := checkHeaderNames(s.Headers); err != nil {
			return err
		}
	}
	if s.Kind != KindStdio {
		for _, k := range packageFields {
			if _, ok := p.fields[k]; ok {
				return fmt.Errorf("field %q is only for stdio servers started from a package", k)
			}
		}
	} else {
		var err error
		if s.Package, err = parsePackage(p.fields, s.Command, p.pkgSpec, p.pkgBin, p.pkgPython); err != nil {
			return err
		}
	}
	if err := s.substitute(rs); err != nil {
		return err
	}
	if s.Kind == KindHTTP && !strings.HasPrefix(s.URL, "http://") && !strings.HasPrefix(s.URL, "https://") {
		return errors.New("url must start with http:// or https://")
	}
	if s.Wake != nil && s.Kind != KindHTTP {
		return errors.New("wake is only supported for http servers")
	}
	if s.Kind != KindDocker {
		for _, k := range sandboxFields {
			if _, ok := p.fields[k]; ok {
				return fmt.Errorf("field %q needs type \"docker\"", k)
			}
		}
	}
	if s.Kind != KindDownload {
		for _, k := range downloadFields {
			if _, ok := p.fields[k]; ok {
				return fmt.Errorf("field %q needs type \"download\"", k)
			}
		}
	}
	return nil
}

// rejectBotRefs refuses a ${bot.…} reference in every field but url and the
// values of headers: what is started, which image or package, the names of
// the headers and the containers must not depend on a bot. The first one in
// the order below is reported.
func (p *serverParser) rejectBotRefs() error {
	s := p.s
	checks := []struct{ field, v string }{
		{"command", s.Command}, {"image", p.sbImage}, {"network", p.sbNetwork}, {"memory", p.sbMemory},
		{"user", p.sbUser}, {"package", p.pkgSpec}, {"bin", p.pkgBin}, {"python", p.pkgPython},
		{"description", s.Description},
	}
	for _, a := range s.Args {
		checks = append(checks, struct{ field, v string }{"args", a})
	}
	for _, k := range slices.Sorted(maps.Keys(s.Env)) {
		checks = append(checks, struct{ field, v string }{"env", k}, struct{ field, v string }{"env." + k, s.Env[k]})
	}
	for _, k := range slices.Sorted(maps.Keys(s.Headers)) {
		checks = append(checks, struct{ field, v string }{"headers (the name)", k})
	}
	if s.Wake != nil {
		for _, c := range s.Wake.Containers {
			checks = append(checks, struct{ field, v string }{"wake.containers", c})
		}
	}
	// The tool lists and the names of the call limits are no template either:
	// a reference would stay a literal that matches no tool.
	for _, t := range s.AllowTools {
		checks = append(checks, struct{ field, v string }{"allowTools", t})
	}
	for _, t := range s.DenyTools {
		checks = append(checks, struct{ field, v string }{"denyTools", t})
	}
	if s.Unlock != nil {
		for _, t := range s.Unlock.Tools {
			checks = append(checks, struct{ field, v string }{"unlock.tools", t})
		}
		for _, r := range s.Unlock.Rules {
			for _, t := range r.Tools {
				checks = append(checks, struct{ field, v string }{"unlock.rules", t})
			}
		}
	}
	for _, r := range s.RedactResults {
		for _, t := range r.Tools {
			checks = append(checks, struct{ field, v string }{"redactResults", t})
		}
	}
	for _, r := range s.OmitResultFields {
		for _, t := range r.Tools {
			checks = append(checks, struct{ field, v string }{"omitResultFields", t})
		}
	}
	for _, k := range slices.Sorted(maps.Keys(s.RateLimits)) {
		checks = append(checks, struct{ field, v string }{"rateLimit (the tool name)", k})
	}
	for _, c := range checks {
		if err := rejectBotRef(c.field, c.v); err != nil {
			return err
		}
	}
	return nil
}

// setKind reads "type" (or infers it from command, package and url) and checks
// the fields of that kind.
func (p *serverParser) setKind(o *secretOptions) error {
	s, typ := p.s, p.typ
	switch {
	case typ == "sse" || typ == "unix" || typ == "tcp":
		return fmt.Errorf("type %q is not supported", typ)
	case typ == "docker":
		s.Kind = KindDocker
		if s.Command != "" || s.URL != "" || len(s.Headers) > 0 || s.Wake != nil {
			return errors.New("a docker server takes no command, url, headers or wake: the image's entrypoint starts the server, args are passed to it")
		}
		var err error
		s.Sandbox, err = parseSandbox(p.fields, p.sbImage, p.sbNetwork, p.sbMemory, p.sbUser)
		return err
	case typ == "download":
		s.Kind = KindDownload
		var err error
		s.Download, err = parseDownload(p.fields, o)
		return err
	case typ == "http" || typ == "streamable-http" || (typ == "" && s.URL != ""):
		s.Kind = KindHTTP
		if s.URL == "" {
			return errors.New("http server without url")
		}
		if s.Command != "" {
			return errors.New("both command and url are set")
		}
	case typ == "stdio" || (typ == "" && (s.Command != "" || p.pkgSpec != "")):
		s.Kind = KindStdio
		if s.Command == "" && p.pkgSpec == "" {
			return errors.New("stdio server without command")
		}
	case typ == "":
		return errors.New("neither command nor url is set")
	default:
		return fmt.Errorf("type %q is not supported", typ)
	}
	return nil
}

// finish is step 3: what holds once the whole server is read. It only adds
// warnings and the hash of the start parameters.
func (p *serverParser) finish() {
	s := p.s
	if s.Kind == KindStdio && s.Package == nil {
		p.warnings = append(p.warnings, unpinnedWarnings(p.name, s.Command, s.Args)...)
	}
	if s.Unlock != nil {
		for i, r := range s.Unlock.Rules {
			if r.CoveredBy(s.Unlock.Tools) {
				p.warnings = append(p.warnings, fmt.Sprintf("server %q: unlock rule %d has no effect: its tools are locked for every call by \"tools\"", p.name, i+1))
			}
		}
	}
	s.startHash = hashStart(s)
}

// imageRef matches repository@sha256:<digest>: a repository path with an
// optional registry host (and port), pinned by digest. Tags are refused
// because they can be moved.
var imageRef = regexp.MustCompile(`^[a-z0-9]+(?:[._-][a-z0-9]+)*(?::[0-9]{1,5})?(?:/[a-z0-9]+(?:[._-][a-z0-9]+)*)*@sha256:[0-9a-f]{64}$`)

var memoryRe = regexp.MustCompile(`^([1-9][0-9]{0,5})([mMgG])$`)

// packageFields are the fields of a server that is started from a package.
var packageFields = []string{"package", "bin", "python"}

var pythonRe = regexp.MustCompile(`^3\.[0-9]{1,2}(?:\.[0-9]{1,2})?$`)

// parsePackage reads "package", "bin" and "python" of a stdio server. It
// returns nil for a server that has a command.
func parsePackage(fields map[string]json.RawMessage, command, spec, bin, python string) (*packages.Ref, error) {
	if _, ok := fields["package"]; !ok {
		for _, k := range []string{"bin", "python"} {
			if _, ok := fields[k]; ok {
				return nil, fmt.Errorf("field %q needs \"package\"", k)
			}
		}
		return nil, nil
	}
	if command != "" {
		return nil, errors.New("both command and package are set: the package's executable is the command")
	}
	sp, err := packages.ParseSpec(spec)
	if err != nil {
		return nil, fmt.Errorf("package: %w", err)
	}
	ref := &packages.Ref{Spec: sp}
	if _, ok := fields["bin"]; ok {
		if !packages.ValidBin(bin) {
			return nil, errors.New("\"bin\" must be a file name of the package's executables, without a path")
		}
		ref.Bin = bin
	}
	if _, ok := fields["python"]; ok {
		if sp.Ecosystem != packages.PyPI {
			return nil, errors.New("\"python\" is only for pypi: packages")
		}
		if !pythonRe.MatchString(python) {
			return nil, errors.New("\"python\" must be a version like \"3.12\" or \"3.13\"")
		}
		ref.Python = python
	}
	return ref, nil
}

func parseSandbox(fields map[string]json.RawMessage, image, network, memory, user string) (*Sandbox, error) {
	if _, ok := fields["image"]; !ok || image == "" {
		return nil, errors.New("a docker server needs \"image\", pinned by digest (repository@sha256:...)")
	}
	if !imageRef.MatchString(image) || len(image) > 255 {
		return nil, errors.New("\"image\" must be repository@sha256:<64 hex digits>: only digests are accepted, no tags")
	}
	sb := &Sandbox{Image: image, Network: SandboxNetworkNone, MemoryBytes: DefaultSandboxMemory, User: DefaultSandboxUser, NanoCPUs: nanoCPUs(DefaultSandboxCPUs)}
	if _, ok := fields["network"]; ok {
		if network != SandboxNetworkNone && network != SandboxNetworkBridge {
			return nil, fmt.Errorf("\"network\" must be %q (default) or %q", SandboxNetworkNone, SandboxNetworkBridge)
		}
		sb.Network = network
	}
	if _, ok := fields["memory"]; ok {
		m := memoryRe.FindStringSubmatch(memory)
		if m == nil {
			return nil, errors.New("\"memory\" must be a size like \"256m\" or \"1g\"")
		}
		n, _ := strconv.ParseInt(m[1], 10, 64) // at most 6 digits, checked by the pattern
		if m[2] == "g" || m[2] == "G" {
			n <<= 30
		} else {
			n <<= 20
		}
		if n < MinSandboxMemory || n > MaxSandboxMemory {
			return nil, fmt.Errorf("\"memory\" must be between %dm and %dg", MinSandboxMemory>>20, MaxSandboxMemory>>30)
		}
		sb.MemoryBytes = n
	}
	if _, ok := fields["user"]; ok {
		m := userRe.FindStringSubmatch(user)
		if m == nil {
			return nil, errors.New("\"user\" must be numeric, \"uid\" or \"uid:gid\" (like \"65534:65534\")")
		}
		// Both parts fit in 32 bits (pattern: at most 10 digits).
		uid, _ := strconv.ParseUint(m[1], 10, 64)
		gid := uid
		if m[2] != "" {
			gid, _ = strconv.ParseUint(m[2], 10, 64)
		}
		if uid == 0 || gid == 0 || uid > math.MaxUint32 || gid > math.MaxUint32 {
			return nil, errors.New("\"user\" must not be root (0) and must be a valid id")
		}
		sb.User = user
	}
	if raw, ok := fields["cpus"]; ok {
		var cpus float64
		if err := json.Unmarshal(raw, &cpus); err != nil || math.IsNaN(cpus) || cpus < MinSandboxCPUs || cpus > MaxSandboxCPUs {
			return nil, fmt.Errorf("\"cpus\" must be a number between %g and %g", MinSandboxCPUs, MaxSandboxCPUs)
		}
		sb.NanoCPUs = nanoCPUs(cpus)
	}
	return sb, nil
}

var userRe = regexp.MustCompile(`^([0-9]{1,10})(?::([0-9]{1,10}))?$`)

func nanoCPUs(cpus float64) int64 { return int64(math.Round(cpus * 1e9)) }

func parseUnlock(raw json.RawMessage) (*Unlock, error) {
	raw = bytes.TrimSpace(raw)
	switch string(raw) {
	case "true":
		return &Unlock{Tools: []string{"*"}, MaxMinutes: DefaultUnlockMaxMinutes}, nil
	case "false", "null":
		return nil, nil
	}
	var obj struct {
		Tools              *[]string       `json:"tools"`
		MaxMinutes         *int            `json:"maxMinutes"`
		MaxTools           json.RawMessage `json:"maxTools"`
		LockUnlessReadOnly *bool           `json:"lockUnlessReadOnly"`
		Rules              json.RawMessage `json:"rules"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&obj); err != nil {
		return nil, errors.New("must be true or an object with only \"tools\", \"maxMinutes\", \"maxTools\", \"lockUnlessReadOnly\" (true or false) and \"rules\"")
	}
	u := &Unlock{Tools: []string{"*"}, MaxMinutes: DefaultUnlockMaxMinutes}
	if obj.LockUnlessReadOnly != nil && *obj.LockUnlessReadOnly {
		// Without "tools" the option is the whole rule: only the tools that
		// are not read-only are locked.
		u.LockUnlessReadOnly = true
		u.Tools = nil
	}
	if hasRaw(obj.Rules) {
		rules, err := argrules.Parse(obj.Rules)
		if err != nil {
			return nil, err
		}
		// Without "tools" the rules are the whole rule: only the calls they match
		// are locked.
		u.Rules, u.Tools = rules, nil
	}
	if obj.Tools != nil {
		if len(*obj.Tools) == 0 {
			return nil, errors.New("\"tools\" must not be empty")
		}
		if !validToolPatterns(*obj.Tools) {
			return nil, errors.New(`"tools" ` + invalidToolPattern)
		}
		u.Tools = *obj.Tools
	}
	if obj.MaxMinutes != nil {
		if *obj.MaxMinutes < 0 || *obj.MaxMinutes > MaxUnlockMinutes {
			return nil, fmt.Errorf("\"maxMinutes\" must be between 0 and %d", MaxUnlockMinutes)
		}
		u.MaxMinutes = *obj.MaxMinutes
	}
	if len(obj.MaxTools) > 0 {
		// null is refused too: it would read as "no limit".
		var n *int
		if err := json.Unmarshal(obj.MaxTools, &n); err != nil || n == nil || *n < 1 || *n > MaxUnlockTools {
			return nil, fmt.Errorf("\"maxTools\" must be a number between 1 and %d", MaxUnlockTools)
		}
		u.MaxTools = *n
	}
	return u, nil
}

// hasRaw reports whether a raw JSON field was given (and is not null).
func hasRaw(raw json.RawMessage) bool {
	return len(raw) > 0 && string(bytes.TrimSpace(raw)) != "null"
}

func parseWake(raw json.RawMessage) (*Wake, error) {
	var obj struct {
		Containers          []string        `json:"containers"`
		ConflictsWith       json.RawMessage `json:"conflictsWith"`
		ReadyTimeoutSeconds *int            `json:"readyTimeoutSeconds"`
		IdleMinutes         *int            `json:"idleMinutes"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&obj); err != nil {
		return nil, errors.New("must be an object with only \"containers\", \"conflictsWith\", \"readyTimeoutSeconds\" and \"idleMinutes\"")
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
	if obj.ConflictsWith != nil {
		// null is refused too: it would silently switch the check off.
		var names []string
		if err := json.Unmarshal(obj.ConflictsWith, &names); err != nil || len(names) == 0 || len(names) > MaxWakeContainers {
			return nil, fmt.Errorf("\"conflictsWith\" must list 1 to %d container names", MaxWakeContainers)
		}
		for i, c := range names {
			switch {
			case !validContainerName(c):
				return nil, errors.New("\"conflictsWith\" holds an invalid container name")
			case slices.Contains(names[:i], c):
				return nil, errors.New("\"conflictsWith\" lists a container twice")
			case seen[c]:
				return nil, errors.New("a container cannot be in both \"containers\" and \"conflictsWith\"")
			}
		}
		w.ConflictsWith = names
	}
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

// fieldExpander expands fields one after the other and keeps the first error,
// which names the field, never a value.
type fieldExpander struct {
	rs  *resolver
	err error
}

func (x *fieldExpander) expand(field string, v *string, allowFile bool) {
	if x.err != nil {
		return
	}
	out, err := x.rs.expand(*v, allowFile)
	if err != nil {
		x.err = fmt.Errorf("%s: %w", field, err)
		return
	}
	*v = out
}

// substitute expands ${VAR} everywhere and ${file:...} in env and headers,
// the two fields for secrets: command, args and url show in the process
// list and in logs. The first error wins and names the field, never a
// value. A server whose url or header values hold ${bot.…} references is a
// template: it keeps them as written (see ForBot), and is only checked here
// with a stand-in value for each reference.
func (s *Server) substitute(rs *resolver) error {
	x := &fieldExpander{rs: rs}
	x.expand("command", &s.Command, false)
	for i := range s.Args {
		x.expand("args", &s.Args[i], false)
	}
	for _, k := range slices.Sorted(maps.Keys(s.Env)) {
		v := s.Env[k]
		x.expand("env."+k, &v, true)
		s.Env[k] = v
	}
	if x.err != nil {
		return x.err
	}
	if !s.hasBotRefs() {
		return s.substituteTarget(rs)
	}
	return s.checkTemplate(rs)
}

// hasBotRefs reports whether url or a header value has a ${bot.…} reference.
func (s *Server) hasBotRefs() bool {
	if hasBotRef(s.URL) {
		return true
	}
	for _, v := range s.Headers {
		if hasBotRef(v) {
			return true
		}
	}
	return false
}

// checkTemplate makes the server a template, if it may be one: an http server
// without wake, whose url has no reference before the path. Everything but the
// bot values and the files is checked with stand-ins for them: the syntax of
// the references, ${VAR}, the form of the file paths, the headers.
func (s *Server) checkTemplate(rs *resolver) error {
	switch {
	case s.Kind != KindHTTP:
		return errors.New("${bot.…} references are only allowed in the url and header values of an http server")
	case s.Wake != nil:
		return errors.New("a server with ${bot.…} references cannot have wake: the containers are shared by all bots")
	}
	if err := checkTemplateURL(s.URL); err != nil {
		return err
	}
	dry := &resolver{lookup: rs.lookup, bot: dummyBot, dryDir: rs.files.o.dir}
	check := *s
	check.Headers = maps.Clone(s.Headers)
	if err := check.substituteTarget(dry); err != nil {
		return err
	}
	s.PerBot = true
	s.tmpl = &botTemplate{lookup: rs.lookup, opts: rs.files.o}
	return nil
}

// substituteTarget expands ${VAR} in the url and ${VAR} and ${file:...} in the
// header values, after the ${bot.…} references (see resolver).
func (s *Server) substituteTarget(rs *resolver) error {
	x := &fieldExpander{rs: rs}
	x.expand("url", &s.URL, false)
	for _, k := range slices.Sorted(maps.Keys(s.Headers)) {
		v := s.Headers[k]
		fromFile := strings.Contains(v, "${file:")
		x.expand("headers."+k, &v, true)
		// A header with a line break (a secret file that holds more than
		// one line) cannot be sent; saying so now beats an error at the
		// first call.
		if x.err == nil && strings.ContainsFunc(v, func(r rune) bool { return r < ' ' && r != '\t' || r == 0x7f }) {
			x.err = fmt.Errorf("headers.%s: the value contains a control character (a line break inside a secret file, for example)", k)
		}
		// A value from a secret file that starts or ends with a space or a tab,
		// or has a byte order mark (a file saved by a Windows editor), would be
		// sent and refused by the server without a hint. The headers of an
		// event receiver check only the space and the tab at the edges; here
		// the byte order mark, anywhere in the value, is refused as well.
		// Only for headers whose raw template contains "${file:": a header
		// that is written out in mcp.json worked with edge spaces before and
		// keeps working. The template is searched as written, so the escape
		// "$${file:x}" counts as well, and a space in the template that ends up
		// at the edge of the value is refused.
		if x.err == nil && fromFile && (v != strings.Trim(v, " \t") || strings.ContainsRune(v, '\ufeff')) {
			x.err = fmt.Errorf("headers.%s: the value starts or ends with a space or contains a byte order mark (a secret file saved by an editor, for example)", k)
		}
		s.Headers[k] = v
	}
	return x.err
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
		// Omitted without wake or sandbox, so existing hashes stay the same.
		Wake    []string `json:",omitempty"`
		Sandbox *Sandbox `json:",omitempty"`
		// Omitted for servers with a command, for the same reason.
		Package *packages.Ref `json:",omitempty"`
		// Omitted for all other servers.
		Download *Download `json:",omitempty"`
	}{s.Kind, s.Command, s.Args, s.Env, s.URL, s.Headers, wakeContainers(s), s.Sandbox, s.Package, s.Download})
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
