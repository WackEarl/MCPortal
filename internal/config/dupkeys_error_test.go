package config

import "testing"

// A server that already has an error keeps it: the message about a key that is
// listed twice does not replace the first mistake (N-C). Without an earlier
// error the duplicate is the message.
func TestDuplicateKeyDoesNotReplaceAnEarlierError(t *testing.T) {
	cfg, err := Parse([]byte(`{"mcpServers":{"s":{"command":"x","deny_tools":["rm"],"command":"y"},"t":{"command":"x","command":"y"}}}`), env(nil))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := cfg.Servers["s"].Error, `field "deny_tools" is not supported; the tool filter is "denyTools"`; got != want {
		t.Errorf("s.Error = %q, want the first error %q", got, want)
	}
	if got, want := cfg.Servers["t"].Error, `field "command" is listed twice`; got != want {
		t.Errorf("t.Error = %q, want %q", got, want)
	}
}
