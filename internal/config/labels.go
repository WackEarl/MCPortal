package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
)

// maxLabels is the most labels of a role or of a bot entry, and of the labels
// that remain after the roles and the entry are merged.
const maxLabels = 16

// labelKeyRE and labelValueRE are what a label may be. The value is inserted
// into URLs, headers and the path of a secret file, so it holds no ".", "/",
// "%", "&", "=", space, control character, "$" or "{": nothing that could
// leave the place it stands in, make a second variable or a "..".
var (
	labelKeyRE   = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)
	labelValueRE = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)
)

// validLabelValue reports whether v is a value of a label (or the default of
// a label reference).
func validLabelValue(v string) bool { return labelValueRE.MatchString(v) }

// parseLabels reads "labels" of a role or of a bot entry: an object of label
// keys to strings. The errors name the problem, never a key or a value.
func parseLabels(raw json.RawMessage) (map[string]string, error) {
	fields, err := decodeHeaderObject(raw)
	switch {
	case errors.Is(err, errDuplicateKey):
		return nil, errors.New("\"labels\" lists a key twice")
	case err != nil || fields == nil:
		return nil, errors.New("\"labels\" must be an object of keys to strings")
	}
	if len(fields) > maxLabels {
		return nil, fmt.Errorf("\"labels\" has more than %d labels", maxLabels)
	}
	out := make(map[string]string, len(fields))
	for _, k := range slices.Sorted(maps.Keys(fields)) {
		if !labelKeyRE.MatchString(k) || k == "name" || k == "role" {
			return nil, errors.New("\"labels\" has a key that is not allowed (a-z, 0-9 and _, starting with a letter, at most 32 characters; not name or role)")
		}
		v, ok := decodeString(fields[k])
		if !ok || !validLabelValue(v) {
			return nil, errors.New("\"labels\" has a value that is not allowed (a-z, 0-9, _ and -, starting with a letter or digit, at most 64 characters)")
		}
		out[k] = v
	}
	return out, nil
}

// Vars returns what the variables ${bot.role} and ${bot.label.<k>} are for
// bot: its role (the defaultRole for a bot without an entry) and its labels
// (the labels of the role chain, parents first, then the labels of the
// entry). It comes from the config only, never from a request. A bot without
// an entry and without a defaultRole, and a bot with an entry in the legacy
// format, has no role and no labels. The error says that the bot has no
// usable access (it gets no servers either). The map is the caller's own.
func (a *Access) Vars(bot string) (role string, labels map[string]string, err error) {
	if a == nil {
		return "", nil, nil
	}
	v := a.View(bot)
	switch {
	case v.Error != "":
		return "", nil, errors.New(v.Error)
	case v.Unrestricted || v.Legacy:
		return "", nil, nil
	}
	labels = maps.Clone(a.roles[v.Role].chainLabels)
	if e := a.bots[bot]; e != nil {
		maps.Copy(labels, e.labels)
	}
	return v.Role, labels, nil
}
