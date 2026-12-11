package hub

import (
	"runtime"
	"testing"
)

func TestStatusShowsTheMemoryOfARunningStdioServer(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("memory is read from /proc")
	}
	e := newEnv(t, nil)
	var list listServersOut
	e.ok(ToolListServers, nil, &list)
	for _, s := range list.Servers {
		if s.MemoryBytes != nil {
			t.Errorf("list_servers shows memory %d for %s before it runs", *s.MemoryBytes, s.Name)
		}
	}
	var wake map[string]any
	e.ok(ToolWakeServer, map[string]any{"server": "local"}, &wake)
	if m, ok := wake["memoryBytes"].(float64); !ok || m <= 0 {
		t.Errorf("wake_server = %v, want a positive memoryBytes", wake)
	}
	e.ok(ToolListServers, nil, &list)
	for _, s := range list.Servers {
		switch s.Name {
		case "local":
			if s.MemoryBytes == nil || *s.MemoryBytes <= 0 {
				t.Errorf("list_servers local = %+v, want a positive memoryBytes", s)
			}
		default:
			if s.MemoryBytes != nil {
				t.Errorf("list_servers shows memory %d for %s, which is not a running stdio server", *s.MemoryBytes, s.Name)
			}
		}
	}
	var sleep map[string]any
	e.ok(ToolSleepServer, map[string]any{"server": "local"}, &sleep)
	if _, ok := sleep["memoryBytes"]; ok {
		t.Errorf("sleep_server = %v, want no memoryBytes", sleep)
	}
}
