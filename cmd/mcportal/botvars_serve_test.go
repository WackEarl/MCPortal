package main

import (
	"os"
	"strings"
	"testing"
)

// A rotated token of an instance of a server with bot variables reloads the
// config only if runServer lets the watcher ask the supervisor for the files of
// the instances (followInstanceFiles). A test of the whole start needs a
// database, a listener and a bot token, so this one guards the call itself;
// the watcher (config) and the files of the instances (supervisor) have their
// own tests.
func TestBotVarsServeFollowsTheInstanceFiles(t *testing.T) {
	src, err := os.ReadFile("serve.go")
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, line := range strings.Split(string(src), "\n") {
		if strings.TrimSpace(line) == "followInstanceFiles(watcher, sv)" {
			found = true
		}
	}
	if !found {
		t.Error("runServer does not call followInstanceFiles(watcher, sv): a rotated token of an instance would not reload the config")
	}
}
