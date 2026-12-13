package main

import (
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

// connectCounter is a proxy that records CONNECT requests to api.github.com
// and refuses them, so that a test sees whether the update check tried to
// reach GitHub without anything leaving the machine.
type connectCounter struct {
	mu sync.Mutex
	n  int
}

func (c *connectCounter) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodConnect && strings.HasPrefix(r.Host, "api.github.com:") {
		c.mu.Lock()
		c.n++
		c.mu.Unlock()
	}
	http.Error(w, "refused by the test proxy", http.StatusForbidden)
}

func (c *connectCounter) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.n
}

var loginCSRF = regexp.MustCompile(`name="csrf" value="([^"]+)"`)

// A server started by serve has the update check on when
// MCPORTAL_UPDATE_CHECK is not set (the default is on), and off when it is
// false, off or no. The lookup is caught by a local proxy, never sent to
// GitHub.
func TestServeUpdateCheckDefaultOn(t *testing.T) {
	for _, tc := range []struct {
		name, value string
		want        bool
	}{
		{"unset", "", true},
		{"false", "false", false},
		{"off", "off", false},
		{"no", "no", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			counter := &connectCounter{}
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			proxy := &http.Server{Handler: counter, ReadHeaderTimeout: 5 * time.Second}
			go func() { _ = proxy.Serve(ln) }()
			t.Cleanup(func() { _ = proxy.Close() })

			dir := t.TempDir()
			pw := filepath.Join(dir, "operator")
			if err := os.WriteFile(pw, []byte("correct horse battery\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg := writeConfig(t, `{"mcpServers": {}}`)
			env := []string{
				"MCPORTAL_OPERATOR_PASSWORD_FILE=" + pw,
				"HTTPS_PROXY=http://" + ln.Addr().String(),
				"https_proxy=http://" + ln.Addr().String(),
				"NO_PROXY=", "no_proxy=",
			}
			if tc.value != "" {
				env = append(env, "MCPORTAL_UPDATE_CHECK="+tc.value)
			}
			_, base, _ := startServe(t, cfg, env...)

			jar, _ := cookiejar.New(nil)
			c := &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
			resp, err := c.Get(base + "/login")
			if err != nil {
				t.Fatal(err)
			}
			b, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			m := loginCSRF.FindStringSubmatch(string(b))
			if m == nil {
				t.Fatalf("no csrf field in the login page: %d", resp.StatusCode)
			}
			resp, err = c.PostForm(base+"/login", url.Values{"csrf": {m[1]}, "password": {"correct horse battery"}, "next": {"/unlock"}})
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusSeeOther {
				t.Fatalf("login: %d", resp.StatusCode)
			}
			var body string
			for range 100 {
				r, err := c.Get(base + "/status")
				if err != nil {
					t.Fatal(err)
				}
				b, _ := io.ReadAll(r.Body)
				r.Body.Close()
				if r.StatusCode != http.StatusOK {
					t.Fatalf("/status: %d", r.StatusCode)
				}
				body = string(b)
				if !tc.want || counter.count() > 0 {
					break
				}
				time.Sleep(20 * time.Millisecond)
			}
			got := strings.Contains(body, `id="status-updates"`)
			if got != tc.want {
				t.Errorf("MCPORTAL_UPDATE_CHECK=%q: status page shows the update section = %v, want %v", tc.value, got, tc.want)
			}
			if !tc.want {
				time.Sleep(200 * time.Millisecond)
				if counter.count() != 0 {
					t.Errorf("MCPORTAL_UPDATE_CHECK=%q: the check is off, but GitHub was asked %d time(s)", tc.value, counter.count())
				}
			} else if counter.count() == 0 {
				t.Errorf("MCPORTAL_UPDATE_CHECK=%q: the check is on, but GitHub was not asked", tc.value)
			}
		})
	}
}
