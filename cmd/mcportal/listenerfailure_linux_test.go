package main

import (
	"log/slog"
	"net"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/WackEarl/mcportal/internal/config"
)

// breakListener makes the listener of this process on port fail for good: the
// next accept returns an error.
func breakListener(t *testing.T, port int) {
	t.Helper()
	for fd := range 1024 {
		if on, err := syscall.GetsockoptInt(fd, syscall.SOL_SOCKET, syscall.SO_ACCEPTCONN); err != nil || on != 1 {
			continue
		}
		sa, err := syscall.Getsockname(fd)
		if err != nil {
			continue
		}
		if a, ok := sa.(*syscall.SockaddrInet4); ok && a.Port == port {
			if err := syscall.Shutdown(fd, syscall.SHUT_RDWR); err != nil {
				t.Fatal(err)
			}
			return
		}
	}
	t.Fatalf("no listener on port %d", port)
}

// TestListenerFailureExits: when the HTTP listener fails, the process must not
// stay without a port. runServer says why and returns the error, which serve
// turns into exit code 1.
func TestListenerFailureExits(t *testing.T) {
	env := map[string]string{
		"MCPORTAL_CONFIG": writeConfig(t, `{"mcpServers": {"a": {"command": "x"}}}`),
		"MCPORTAL_DATA":   filepath.Join(t.TempDir(), "data"),
		"MCPORTAL_LISTEN": "127.0.0.1:0",
	}
	settings, err := config.LoadSettings(func(k string) string { return env[k] })
	if err != nil {
		t.Fatal(err)
	}
	logs := &lockedBuffer{}
	done := make(chan error, 1)
	go func() { done <- runServer(t.Context(), slog.New(slog.NewTextHandler(logs, nil)), settings) }()

	listening := regexp.MustCompile(`msg=listening addr=(\S+)`)
	var addr []string
	for deadline := time.Now().Add(10 * time.Second); addr == nil; time.Sleep(10 * time.Millisecond) {
		if addr = listening.FindStringSubmatch(logs.String()); addr == nil && time.Now().After(deadline) {
			t.Fatalf("serve is not listening:\n%s", logs.String())
		}
	}
	_, p, err := net.SplitHostPort(addr[1])
	if err != nil {
		t.Fatal(err)
	}
	port, _ := strconv.Atoi(p)
	breakListener(t, port)

	select {
	case err := <-done:
		if err == nil || !strings.HasPrefix(err.Error(), "serve: ") {
			t.Errorf("runServer() = %v, want the error of the listener", err)
		}
	case <-time.After(5 * time.Second): // well before the deadline of the shutdown would end it
		t.Error("runServer hangs 5 s after its listener failed")
	}
	if got := logs.String(); !regexp.MustCompile(`level=ERROR msg="the HTTP server failed, shutting down" error="accept `).MatchString(got) {
		t.Errorf("the log lacks the cause:\n%s", got)
	}
}
