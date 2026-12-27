package main

import (
	"slices"
	"testing"

	"github.com/WackEarl/mcportal/internal/config"
	"github.com/WackEarl/mcportal/internal/supervisor"
)

// statusCounter is a supervisor stand-in that counts the status requests
// (Info and List read /proc and take a CPU sample of every running server)
// apart from the plain lookups of the configuration (Lookup and Names).
type statusCounter struct {
	infos    map[string]supervisor.Info
	statuses int
}

func (s *statusCounter) Info(name string) (supervisor.Info, error) {
	s.statuses++
	return s.Lookup(name)
}

func (s *statusCounter) List() []supervisor.Info {
	s.statuses++
	var out []supervisor.Info
	for _, n := range s.Names() {
		out = append(out, s.infos[n])
	}
	return out
}

func (s *statusCounter) Lookup(name string) (supervisor.Info, error) {
	info, ok := s.infos[name]
	if !ok {
		return supervisor.Info{}, supervisor.ErrUnknownServer
	}
	return info, nil
}

func (s *statusCounter) OwnConfig(name string) (*config.Server, error) {
	info, err := s.Lookup(name)
	return info.Config, err
}

func (s *statusCounter) OwnInfo(name string) (supervisor.Info, error) { return s.Lookup(name) }

func (s *statusCounter) Names() []string {
	names := make([]string, 0, len(s.infos))
	for n := range s.infos {
		names = append(names, n)
	}
	slices.Sort(names)
	return names
}

func newStatusCounter() *statusCounter {
	locked := &config.Unlock{Tools: []string{"send_*"}, MaxMinutes: 30}
	return &statusCounter{infos: map[string]supervisor.Info{
		"mail":   {Name: "mail", Config: &config.Server{Unlock: locked}},
		"open":   {Name: "open", Config: &config.Server{}},
		"broken": {Name: "broken", Config: &config.Server{Error: "x", Unlock: locked}},
	}}
}

// Questions about the configuration (the unlock limits, whether a tool can be
// locked, which servers are locked) are no status requests: they must not
// scan /proc or shorten the interval of the next CPU measurement (M7).
func TestConfigQueriesAreNoStatusRequests(t *testing.T) {
	src := newStatusCounter()

	if got := lockedServers(src)(); !slices.Equal(got, []string{"mail"}) {
		t.Errorf("lockedServers = %v, want [mail]", got)
	}
	limit, ok := limitsOf(src)("mail")
	if limit != 30 || !ok {
		t.Errorf("limitsOf(mail) = %d, %v, want 30, true", limit, ok)
	}
	if _, ok := limitsOf(src)("open"); ok {
		t.Error("limitsOf(open): an unlocked server has limits")
	}
	if _, ok := limitsOf(src)("nope"); ok {
		t.Error("limitsOf(nope): an unknown server has limits")
	}
	if !toolLockedOf(src)("mail", "send_mail") || toolLockedOf(src)("mail", "list") {
		t.Error("toolLockedOf(mail) gives the wrong answer")
	}
	if src.statuses != 0 {
		t.Errorf("the questions made %d status requests (Info or List), want 0", src.statuses)
	}
}
