package config

import (
	"errors"
	"fmt"
	"maps"
	"strings"
)

// BotVars are the values of the bot variables ${bot.name}, ${bot.role} and
// ${bot.label.<k>} for one bot. They come from the token and the config
// (Access.Vars), never from a request.
type BotVars struct {
	Name   string
	Role   string
	Labels map[string]string
}

// botRef is one ${bot.…} reference.
type botRef struct {
	// kind is "name", "role" or "label".
	kind string
	// key is the label key of a "label" reference.
	key    string
	def    string
	hasDef bool
}

const botPrefix = "${bot."

var errBotRefSyntax = errors.New("a ${bot.…} reference must be ${bot.name}, ${bot.role}, ${bot.label.<key>} or ${bot.label.<key>:-<default>}")

// parseBotRef reads the text between "${bot." and "}".
func parseBotRef(expr string) (botRef, error) {
	switch expr {
	case "name", "role":
		return botRef{kind: expr}, nil
	}
	rest, ok := strings.CutPrefix(expr, "label.")
	if !ok {
		return botRef{}, errBotRefSyntax
	}
	key, def, hasDef := strings.Cut(rest, ":-")
	if !labelKeyRE.MatchString(key) || key == "name" || key == "role" || hasDef && !validLabelValue(def) {
		return botRef{}, errBotRefSyntax
	}
	return botRef{kind: "label", key: key, def: def, hasDef: hasDef}, nil
}

// walkBot is the first stage of the expansion of a field: it replaces every
// ${bot.…} reference of s with what repl returns and leaves everything else
// untouched, so that the stage after it (Expand) sees ${VAR} and ${file:…}
// as before. "$${" is skipped as a whole: it is the escape that Expand turns
// into a literal "${", and no reference may start inside it. The result is
// not scanned again. A reference that is not well formed is an error; the
// errors name no value.
func walkBot(s string, repl func(botRef) (string, error)) (string, error) {
	if !strings.Contains(s, botPrefix) {
		return s, nil
	}
	var b strings.Builder
	for i := 0; i < len(s); {
		switch {
		case strings.HasPrefix(s[i:], "$${"):
			b.WriteString("$${")
			i += 3
		case strings.HasPrefix(s[i:], botPrefix):
			end := strings.IndexByte(s[i+2:], '}')
			if end < 0 {
				return "", errors.New("unterminated ${bot.…} reference")
			}
			ref, err := parseBotRef(s[i+len(botPrefix) : i+2+end])
			if err != nil {
				return "", err
			}
			v, err := repl(ref)
			if err != nil {
				return "", err
			}
			b.WriteString(v)
			i += 2 + end + 1
		default:
			b.WriteByte(s[i])
			i++
		}
	}
	return b.String(), nil
}

// hasBotRef reports whether s has a ${bot.…} reference (well formed or not;
// an escaped "$${bot." is none).
func hasBotRef(s string) bool {
	found := false
	_, err := walkBot(s, func(botRef) (string, error) { found = true; return "", nil })
	return found || err != nil
}

// rejectBotRef is the error of a field that takes no bot variable, or nil.
func rejectBotRef(field, s string) error {
	if hasBotRef(s) {
		return fmt.Errorf("%s: a ${bot.…} reference is not allowed in this field (only in url and in the values of headers)", field)
	}
	return nil
}

// dummyValue stands in for every reference when a template is checked at load
// time, when no bot is known: a valid value of every kind.
const dummyValue = "x"

func dummyBot(botRef) (string, error) { return dummyValue, nil }

// bot returns the replacement function of v. The values are checked again
// here, whatever the config check did: they end up in a URL, a header and the
// path of a file.
func (v BotVars) bot() (func(botRef) (string, error), error) {
	if !botNamePattern.MatchString(v.Name) {
		return nil, errors.New("the bot name is not valid")
	}
	if v.Role != "" && !botNamePattern.MatchString(v.Role) {
		return nil, errors.New("the role of the bot is not valid")
	}
	for k, val := range v.Labels {
		if !labelKeyRE.MatchString(k) || !validLabelValue(val) {
			return nil, errors.New("a label of the bot is not valid")
		}
	}
	return func(r botRef) (string, error) {
		switch r.kind {
		case "name":
			return v.Name, nil
		case "role":
			return v.Role, nil
		}
		if val, ok := v.Labels[r.key]; ok {
			return val, nil
		}
		if r.hasDef {
			return r.def, nil
		}
		return "", fmt.Errorf("the bot has no label %q and the reference has no default", r.key)
	}, nil
}

// botTemplate is what a template server keeps to be resolved for a bot: the
// url and the headers as written (url and the values of headers hold the
// ${bot.…} references), and how to expand ${VAR} and ${file:…}.
type botTemplate struct {
	lookup LookupFunc
	opts   *secretOptions
}

// authorityEnd is the offset in rest (the url after "://") where the
// authority (user information, host and port) ends. A "${…}" block is skipped
// as a whole, as the expansion reads it: a "/", "?" or "#" inside it (the
// default of ${VAR:-/}, supplied by the environment) is no end of the
// authority, because it is not part of the text that is left of the url after
// the expansion. "$${" is the escape and is no block.
func authorityEnd(rest string) int {
	for i := 0; i < len(rest); {
		switch {
		case strings.HasPrefix(rest[i:], "$${"):
			i += 3
		case strings.HasPrefix(rest[i:], "${"):
			end := strings.IndexByte(rest[i+2:], '}')
			if end < 0 {
				return len(rest)
			}
			i += 2 + end + 1
		case strings.IndexByte("/?#", rest[i]) >= 0:
			return i
		default:
			i++
		}
	}
	return len(rest)
}

// checkTemplateURL refuses a url of a template whose target a bot could
// change: the scheme must be written out, and the authority holds no
// reference.
func checkTemplateURL(url string) error {
	rest, ok := strings.CutPrefix(url, "http://")
	if !ok {
		if rest, ok = strings.CutPrefix(url, "https://"); !ok {
			return errors.New("url must start with http:// or https:// (a bot variable cannot be part of it)")
		}
	}
	if hasBotRef(rest[:authorityEnd(rest)]) {
		return errors.New("url: a ${bot.…} reference is only allowed after the host (in the path, the query or the fragment): the target of the connection is fixed")
	}
	return nil
}

// ForBot resolves a template server for one bot: it returns a copy of the
// server whose url and headers are the ones of that bot, with the files of
// ${file:…} references read now, and the files that were read (also those
// that failed). The copy has its own start hash, so bots with the same
// resolved parameters can share a session. A server that is no template is an
// error. The errors name no value.
func (s *Server) ForBot(v BotVars) (*Server, []SecretFile, error) {
	if !s.PerBot || s.tmpl == nil {
		return nil, nil, errors.New("the server has no bot variables")
	}
	repl, err := v.bot()
	if err != nil {
		return nil, nil, err
	}
	rs := &resolver{lookup: s.tmpl.lookup, files: newSecretReader(s.tmpl.opts), bot: repl}
	out := *s
	out.PerBot, out.tmpl = false, nil
	out.Headers = maps.Clone(s.Headers)
	err = out.substituteTarget(rs)
	files := rs.files.files()
	if err != nil {
		return nil, files, err
	}
	out.snapHash = s.startHash
	out.startHash = hashStart(&out)
	return &out, files, nil
}
