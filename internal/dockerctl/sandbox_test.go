package dockerctl

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/WackEarl/mcportal/internal/testutil/fakedocker"
)

const testImage = "example/server@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func testSpec() SandboxSpec {
	return SandboxSpec{
		Name: "mcportal-sandbox-demo", Server: "demo", Image: testImage,
		Args: []string{"--flag"}, Env: []string{"A=b"}, Network: "none", MemoryBytes: 256 << 20,
	}
}

// The create request is the security boundary of the sandbox: every
// protection must be in it, and nothing that gives the container access to
// the host.
func TestCreateBodyIsLockedDown(t *testing.T) {
	body := testSpec().createBody()
	hc, ok := body["HostConfig"].(map[string]any)
	if !ok {
		t.Fatal("no HostConfig")
	}
	want := map[string]any{
		"Privileged":     false,
		"ReadonlyRootfs": true,
		"NetworkMode":    "none",
		"Memory":         int64(256 << 20),
		"MemorySwap":     int64(256 << 20), // no swap
		"PidsLimit":      PidsLimit,
		"IpcMode":        "private",
		"NanoCpus":       int64(DefaultNanoCPUs),
	}
	for k, v := range want {
		if diff := cmp.Diff(v, hc[k]); diff != "" {
			t.Errorf("HostConfig.%s (-want +got):\n%s", k, diff)
		}
	}
	if diff := cmp.Diff([]string{"ALL"}, hc["CapDrop"]); diff != "" {
		t.Errorf("CapDrop (-want +got):\n%s", diff)
	}
	if diff := cmp.Diff([]string{"no-new-privileges"}, hc["SecurityOpt"]); diff != "" {
		t.Errorf("SecurityOpt (-want +got):\n%s", diff)
	}
	if diff := cmp.Diff(map[string]string{"/tmp": "rw,noexec,nosuid,nodev,size=64m"}, hc["Tmpfs"]); diff != "" {
		t.Errorf("Tmpfs (-want +got):\n%s", diff)
	}
	// No way to reach the host or to widen the container.
	for _, forbidden := range []string{"Binds", "Mounts", "Devices", "CapAdd", "Links", "VolumesFrom", "PidMode", "UsernsMode", "UTSMode", "CgroupnsMode", "Sysctls", "PortBindings", "ExtraHosts", "Dns", "GroupAdd"} {
		if _, ok := hc[forbidden]; ok {
			t.Errorf("HostConfig has %s", forbidden)
		}
	}
	for _, forbidden := range []string{"Volumes", "ExposedPorts", "Entrypoint", "WorkingDir", "Healthcheck"} {
		if _, ok := body[forbidden]; ok {
			t.Errorf("the body has %s", forbidden)
		}
	}
	if body["User"] != DefaultUser {
		t.Errorf("User = %v, want %s: the image's own user is often root", body["User"], DefaultUser)
	}
	if body["Image"] != testImage || body["Tty"] != false || body["OpenStdin"] != true {
		t.Errorf("Image/Tty/OpenStdin = %v/%v/%v", body["Image"], body["Tty"], body["OpenStdin"])
	}
	if diff := cmp.Diff([]string{"--flag"}, body["Cmd"]); diff != "" {
		t.Errorf("Cmd (-want +got):\n%s", diff)
	}
	if diff := cmp.Diff(map[string]string{LabelSandbox: "demo"}, body["Labels"]); diff != "" {
		t.Errorf("Labels (-want +got):\n%s", diff)
	}
	// Without args the image's own command runs.
	spec := testSpec()
	spec.Args = nil
	if _, ok := spec.createBody()["Cmd"]; ok {
		t.Error("Cmd is set without args")
	}
}

func TestSandboxLifecycleAgainstTheFake(t *testing.T) {
	d := fakedocker.New(t)
	d.AddImage(testImage)
	c := New(d.URL, nil)
	ctx := t.Context()

	id, err := c.CreateSandbox(ctx, testSpec())
	if err != nil {
		t.Fatalf("CreateSandbox() error = %v", err)
	}
	if got, ok := d.Container("mcportal-sandbox-demo"); !ok || id == "" || id != got.ID {
		t.Errorf("CreateSandbox() = %q, want the ID of the container (%q)", id, got.ID)
	}
	if _, err := c.CreateSandbox(ctx, testSpec()); !errors.Is(err, ErrNameInUse) {
		t.Errorf("second CreateSandbox() error = %v, want ErrNameInUse", err)
	}
	gotID, labels, err := c.Labels(ctx, "mcportal-sandbox-demo")
	if err != nil || gotID != id || labels[LabelSandbox] != "demo" {
		t.Errorf("Labels() = %q, %v, %v; want the ID %q", gotID, labels, err, id)
	}
	if _, _, err := c.Labels(ctx, "nope"); !errors.Is(err, ErrNoSuchContainer) {
		t.Errorf("Labels(nope) error = %v, want ErrNoSuchContainer", err)
	}
	spec := testSpec()
	spec.Name, spec.Image = "other", "example/missing@sha256:"+strings.Repeat("a", 64)
	if _, err := c.CreateSandbox(ctx, spec); !errors.Is(err, ErrNoSuchImage) {
		t.Errorf("CreateSandbox(missing image) error = %v, want ErrNoSuchImage", err)
	}

	var stderr bytes.Buffer
	st, err := c.Attach(ctx, id, &stderr)
	if err != nil {
		t.Fatalf("Attach() error = %v", err)
	}
	defer st.Close()
	if started, err := c.Start(ctx, id); err != nil || !started {
		t.Fatalf("Start() = %v, %v", started, err)
	}
	// The fake server speaks MCP: an initialize request gets an answer on
	// stdout, the line on stderr is demultiplexed.
	if _, err := io.WriteString(st, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`+"\n"); err != nil {
		t.Fatalf("write: %v", err)
	}
	buf := make([]byte, 4096)
	n, err := st.Read(buf)
	if err != nil || !strings.Contains(string(buf[:n]), `"serverInfo"`) {
		t.Fatalf("read = %q, %v; want the initialize answer", buf[:n], err)
	}
	if strings.Contains(string(buf[:n]), "fake sandbox starting") {
		t.Error("stderr leaked into stdout")
	}
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(stderr.String(), "fake sandbox starting") {
		if time.Now().After(deadline) {
			t.Fatalf("stderr = %q", stderr.String())
		}
		time.Sleep(5 * time.Millisecond)
	}

	// Closing stdin ends the fake server; the stream ends with it.
	if err := st.CloseWrite(); err != nil {
		t.Fatalf("CloseWrite() error = %v", err)
	}
	select {
	case <-st.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("the stream did not end after stdin was closed")
	}
	if err := c.Remove(ctx, id); err != nil {
		t.Fatalf("Remove() error = %v", err)
	}
	if err := c.Remove(ctx, id); err != nil {
		t.Errorf("Remove() of a missing container error = %v, want nil", err)
	}
	removed := d.Removed()
	if len(removed) != 1 || !strings.Contains(removed[0].Query, "force=1") || !strings.Contains(removed[0].Query, "v=1") {
		t.Errorf("removed = %+v, want one forced removal with volumes", removed)
	}
}

func TestPullImage(t *testing.T) {
	d := fakedocker.New(t)
	c := New(d.URL, nil)
	if err := c.PullImage(t.Context(), testImage); err != nil {
		t.Fatalf("PullImage() error = %v", err)
	}
	if _, err := c.CreateSandbox(t.Context(), testSpec()); err != nil {
		t.Errorf("CreateSandbox() after the pull error = %v", err)
	}

	d.PullError = "manifest unknown"
	if err := c.PullImage(t.Context(), testImage); err == nil || !strings.Contains(err.Error(), "manifest unknown") {
		t.Errorf("PullImage() with a stream error = %v, want the message", err)
	}
	d.PullError, d.DenyPull = "", true
	if err := c.PullImage(t.Context(), testImage); err == nil || !strings.Contains(err.Error(), "403") {
		t.Errorf("PullImage() through a denying proxy = %v, want 403", err)
	}
	if err := c.PullImage(t.Context(), "example/server:latest"); err == nil {
		t.Error("PullImage() of a tag succeeded; only digests are pulled")
	}
}

// The progress of a large image is read to its end, however long it is; only a
// single line has a limit.
func TestPullImageLongProgress(t *testing.T) {
	// Longer than the lines of Docker, so that the test is fast with -race.
	progress := `{"status":"Downloading","progress":"` + strings.Repeat("=", 16<<10) + `"}` + "\r\n"
	for name, tc := range map[string]struct {
		lines   int // of progress before end
		end     string
		wantErr string // empty: the pull succeeds
	}{
		"success after 20 MiB":     {20<<20/len(progress) + 1, `{"status":"Status: Downloaded newer image"}` + "\n", ""},
		"error line after 20 MiB":  {20<<20/len(progress) + 1, `{"error":"no space left on device"}` + "\n", "no space left on device"},
		"line over 1 MiB":          {1, `{"status":"` + strings.Repeat("x", 1<<20) + `"}` + "\n", "too long"},
		"line just under 1 MiB":    {1, `{"status":"` + strings.Repeat("x", 1<<20-64) + `"}` + "\n", ""},
		"last line cut off":        {1, `{"status":"Downl`, "unexpected end of JSON"},
		"last line without a \\n":  {1, `{"error":"manifest unknown"}`, "manifest unknown"},
		"empty lines are no error": {1, "\n\r\n" + `{"status":"done"}` + "\n\n", ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, strings.Repeat(progress, tc.lines)+tc.end)
			}))
			defer srv.Close()
			err := New(srv.URL, nil).PullImage(t.Context(), testImage)
			if tc.wantErr == "" && err != nil || tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Errorf("PullImage() error = %v, want %q", err, tc.wantErr)
			}
		})
	}
}

func frame(typ byte, payload string) []byte {
	hdr := [8]byte{typ}
	binary.BigEndian.PutUint32(hdr[4:], uint32(len(payload)))
	return append(hdr[:], payload...)
}

func TestDemux(t *testing.T) {
	tests := []struct {
		name       string
		in         []byte
		wantOut    string
		wantStderr string
		wantErr    string // empty: the stream ends cleanly
	}{
		{"stdout and stderr", slices.Concat(frame(1, "a"), frame(2, "err"), frame(1, "bc")), "abc", "err", ""},
		{"empty frame", slices.Concat(frame(1, ""), frame(1, "x")), "x", "", ""},
		{"stdin echo and unknown types are dropped", slices.Concat(frame(0, "in"), frame(9, "??"), frame(1, "ok")), "ok", "", ""},
		{"truncated payload", frame(1, "hello")[:10], "he", "", "unexpected EOF"},
		{"truncated header", []byte{1, 0, 0}, "", "", "unexpected EOF"},
		{"oversize frame", []byte{1, 0, 0, 0, 0xff, 0xff, 0xff, 0xff}, "", "", "frame of"},
		{"empty stream", nil, "", "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pr, pw := io.Pipe()
			var stderr bytes.Buffer
			go demux(bytes.NewReader(tt.in), pw, &stderr)
			out, err := io.ReadAll(pr)
			if string(out) != tt.wantOut {
				t.Errorf("stdout = %q, want %q", out, tt.wantOut)
			}
			if tt.wantErr == "" && err != nil || tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)) {
				t.Errorf("error = %v, want %q", err, tt.wantErr)
			}
			if stderr.String() != tt.wantStderr {
				t.Errorf("stderr = %q, want %q", stderr.String(), tt.wantStderr)
			}
		})
	}
}

// A hostile or broken proxy must not make Attach hang or crash.
func TestAttachErrors(t *testing.T) {
	t.Run("refused by the proxy", func(t *testing.T) {
		d := fakedocker.New(t)
		_, err := New(d.URL, nil).Attach(t.Context(), "missing", nil)
		if !errors.Is(err, ErrNoSuchContainer) {
			t.Errorf("Attach() error = %v, want ErrNoSuchContainer", err)
		}
	})
	t.Run("403 from a proxy without POST", func(t *testing.T) {
		srv := newStatusServer(t, http.StatusForbidden)
		_, err := New(srv, nil).Attach(t.Context(), "c", nil)
		if err == nil || !strings.Contains(err.Error(), "403") {
			t.Errorf("Attach() error = %v, want 403", err)
		}
	})
	t.Run("cancelled context", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = ln.Close() })
		go func() { // accepts and never answers
			for {
				conn, err := ln.Accept()
				if err != nil {
					return
				}
				t.Cleanup(func() { _ = conn.Close() })
			}
		}()
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()
		start := time.Now()
		if _, err := New("http://"+ln.Addr().String(), nil).Attach(ctx, "c", nil); err == nil {
			t.Error("Attach() to a silent server succeeded")
		}
		if time.Since(start) > 5*time.Second {
			t.Error("Attach() did not honour its context")
		}
	})
}

func newStatusServer(t *testing.T, code int) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "forbidden", code)
	}), ReadHeaderTimeout: time.Second}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return "http://" + ln.Addr().String()
}

func TestUnixSocket(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "docker.sock")
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Skipf("no unix sockets here: %v", err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/containers/c/json" {
			_, _ = io.WriteString(w, `{"State":{"Running":true}}`)
			return
		}
		http.NotFound(w, r)
	}), ReadHeaderTimeout: time.Second}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })

	c := New("unix://"+path, nil)
	if running, err := c.Running(t.Context(), "c"); err != nil || !running {
		t.Errorf("Running() over a unix socket = %v, %v", running, err)
	}
}

func TestCreateBodyUserAndCPUs(t *testing.T) {
	spec := testSpec()
	spec.User, spec.NanoCPUs = "1000:2000", 500_000_000
	body := spec.createBody()
	if body["User"] != "1000:2000" {
		t.Errorf("User = %v, want 1000:2000", body["User"])
	}
	hc, _ := body["HostConfig"].(map[string]any)
	if hc["NanoCpus"] != int64(500_000_000) {
		t.Errorf("NanoCpus = %v, want 500000000", hc["NanoCpus"])
	}
	// Unset means the safe default, never "the image decides".
	empty := SandboxSpec{Image: testImage, Network: "none"}.createBody()
	if empty["User"] != DefaultUser {
		t.Errorf("User of an empty spec = %v, want %s", empty["User"], DefaultUser)
	}
}
