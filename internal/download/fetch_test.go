package download

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/WackEarl/mcportal/internal/testutil/tlshost"
)

const (
	hostA = "downloads.example.com"
	hostB = "cdn7.example.net"
	// password is in the query of the addresses; it must not come back.
	password = "hunter2secret"
)

var testHosts = []string{hostA, "cdn*.example.net"}

func shaOf(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// hosts is an HTTPS server that stands for every host name.
type hosts struct {
	srv *httptest.Server
	ca  []byte

	mu   sync.Mutex
	got  []*http.Request
	conn atomic.Int32 // connections that were made
}

func startHosts(tb testing.TB, h http.HandlerFunc, change func(*httptest.Server)) *hosts {
	tb.Helper()
	s := &hosts{}
	s.srv, s.ca = tlshost.Start(tb, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.got = append(s.got, r)
		s.mu.Unlock()
		h(w, r)
	}), func(srv *httptest.Server) {
		srv.Config.ConnState = func(_ net.Conn, st http.ConnState) {
			if st == http.StateNew {
				s.conn.Add(1)
			}
		}
		if change != nil {
			change(srv)
		}
	}, hostA, hostB, "other.example.org")
	return s
}

func (s *hosts) requests() []*http.Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.got
}

// downloader connects every host to s; the address is not checked.
func (s *hosts) downloader(tb testing.TB, change func(*Options)) *Downloader {
	tb.Helper()
	opts := Options{
		Hosts: testHosts, Directories: []string{tb.TempDir()}, MaxBytes: 1 << 20, Timeout: time.Minute, Version: "1",
		Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return new(net.Dialer).DialContext(ctx, network, s.srv.Listener.Addr().String())
		},
	}
	if change != nil {
		change(&opts)
	}
	d, err := New(opts)
	if err != nil {
		tb.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(s.ca)
	d.transport.TLSClientConfig.RootCAs = pool
	return d
}

func (d *Downloader) toBuffer(ctx context.Context, raw string) (*bytes.Buffer, fetched, error) {
	var buf bytes.Buffer
	f, err := d.fetch(ctx, raw, d.opts.MaxBytes, func() (io.Writer, error) { return &buf, nil })
	return &buf, f, err
}

// wantErr checks the text of an error and that it holds nothing of the address.
func wantErr(t *testing.T, err error, want string) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("error = %v, want %q", err, want)
	}
	if err != nil && (strings.Contains(err.Error(), password) || strings.Contains(err.Error(), "/private/")) {
		t.Errorf("the error holds a part of the address: %v", err)
	}
}

func TestParseURL(t *testing.T) {
	d, err := New(Options{Hosts: testHosts, Directories: []string{"/x"}, MaxBytes: 1, Timeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	long := "https://" + hostA + "/"
	long += strings.Repeat("a", maxURLBytes-len(long))
	for _, u := range []string{
		"https://" + hostA, "https://" + hostA + "/", "https://" + hostA + "/a/b.zip?x=1&y=%2F#"[:len("/a/b.zip?x=1&y=%2F")], "https://" + hostB + "/a%20b",
		"https://cdn-x.example.net/...", "https://" + hostA + "/a?p=../b", "https://" + hostA + "/?", long,
	} {
		if got, err := d.parseURL(u); err != nil || got.String() != u {
			t.Errorf("%.80q: %v, %v", u, got, err)
		}
	}
	for _, u := range []string{
		"", "/x", hostA, "http://" + hostA + "/", "HTTPS://" + hostA + "/", "ftp://" + hostA + "/", "file:///etc/passwd", "https:" + hostA,
		"https:///x", "https://", "https://" + hostA + ":443/", "https://" + hostA + ":/", "https://" + hostA + ":8443/",
		"https://user@" + hostA + "/", "https://user:" + password + "@" + hostA + "/", "https://@" + hostA + "/",
		"https://" + hostA + "/#x", "https://" + hostA + "/#", "https://" + hostA + "./", "https://Downloads.example.com/",
		"https://" + hostA + `\@evil.example/`, "https://" + hostA + `/a\b`, "https://" + hostA + "/a%5cb",
		"https://" + hostA + "/./a", "https://" + hostA + "/a/..", "https://" + hostA + "/a/../b", "https://" + hostA + "/%2e%2e/b", "https://" + hostA + "/%2E/b", "https://" + hostA + "/a%2f..%2fb",
		"https://" + hostA + "/a b", "https://" + hostA + "/a\n", " https://" + hostA + "/", "https://" + hostA + "/b\u00fccher", "https://" + hostA + "/private/%zz?p=" + password, "https://" + hostA + `/a"b`,
		"https://evil.example/", "https://" + hostA + ".evil.example/", "https://x" + hostA + "/", "https://evil.example/" + hostA, "https://evil.example?" + hostA,
		"https://cdn.example.net/", "https://cdn.x.example.net/", "https://cdn7.example.net.evil.example/", "https://cdn_7.example.net/", "https://downloads%2eexample.com/",
		"https://127.0.0.1/", "https://[::1]/", "https://2130706433/", long + "a",
	} {
		if got, err := d.parseURL(u); err == nil {
			t.Errorf("%.80q is accepted as %v", u, got)
		} else {
			wantErr(t, err, "")
		}
	}
}

func TestPublicAddress(t *testing.T) {
	for _, a := range []string{
		"1.1.1.1", "9.255.255.255", "11.0.0.0", "100.63.255.255", "100.128.0.0", "126.255.255.255", "128.0.0.0", "169.253.255.255", "172.15.255.255", "172.32.0.0",
		"192.0.1.0", "192.167.255.255", "192.169.0.0", "198.17.255.255", "198.20.0.0", "223.255.255.255", "::ffff:1.1.1.1",
		"2606:4700:4700::1111", "2001:200::1", "2a00::1", "3ffe::1",
	} {
		if !publicAddress(netip.MustParseAddr(a)) {
			t.Errorf("%s is closed", a)
		}
	}
	for _, a := range []string{
		"0.0.0.0", "0.1.2.3", "10.0.0.1", "100.64.0.1", "100.127.255.255", "127.0.0.1", "127.255.255.255", "169.254.169.254", "172.16.0.1", "172.31.255.255",
		"192.0.0.1", "192.0.2.1", "192.88.99.1", "192.168.1.1", "198.18.0.1", "198.19.255.255", "198.51.100.1", "203.0.113.1", "224.0.0.1", "239.1.1.1", "240.0.0.1", "255.255.255.255",
		"::", "::1", "::ffff:10.0.0.1", "::ffff:127.0.0.1", "::7f00:1", "64:ff9b::a00:1", "100::1", "fc00::1", "fd12::1", "fe80::1", "fe80::1%eth0", "2606:4700::1%eth0", "fec0::1", "ff02::1", "5f00::1", "4000::1",
		"2001::1", "2001:2::1", "2001:10::1", "2001:db8::1", "2002:a00:1::1", "3fff::1",
	} {
		if publicAddress(netip.MustParseAddr(a)) {
			t.Errorf("%s is open", a)
		}
	}
}

// fakeDNS answers the queries for A records with one address after the other,
// the last one for good, and has no other records.
func fakeDNS(t *testing.T, answers ...string) *net.Resolver {
	t.Helper()
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pc.Close() })
	go func() {
		buf := make([]byte, 1500)
		for n := 0; ; {
			size, from, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			q := buf[:size]
			end := 12
			for q[end] != 0 {
				end += int(q[end]) + 1
			}
			isA := binary.BigEndian.Uint16(q[end+1:]) == 1
			out := append([]byte{q[0], q[1], 0x81, 0x80, 0, 1, 0, 0, 0, 0, 0, 0}, q[12:end+5]...)
			if isA {
				out[7] = 1
				ip := netip.MustParseAddr(answers[min(n, len(answers)-1)]).As4()
				n++
				out = append(out, 0xc0, 12, 0, 1, 0, 1, 0, 0, 0, 0, 0, 4)
				out = append(out, ip[:]...)
			}
			_, _ = pc.WriteTo(out, from)
		}
	}()
	return &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return new(net.Dialer).DialContext(ctx, "udp", pc.LocalAddr().String())
	}}
}

// realDialer is the dialer of the server with the names of resolver. Only the
// address open, which is this machine, gets past the check, and port 443 is that
// of the test server.
func (s *hosts) realDialer(resolver *net.Resolver, open string) func(context.Context, string, string) (net.Conn, error) {
	dialer := newDialer()
	dialer.Resolver = resolver
	check := dialer.ControlContext
	dialer.ControlContext = func(ctx context.Context, network, address string, c syscall.RawConn) error {
		if host, _, _ := net.SplitHostPort(address); open != "" && host == open {
			return nil
		}
		return check(ctx, network, address, c)
	}
	_, port, _ := net.SplitHostPort(s.srv.Listener.Addr().String())
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		host, p, _ := net.SplitHostPort(address)
		if p != "443" {
			return nil, fmt.Errorf("port %s", p)
		}
		return dialer.DialContext(ctx, network, net.JoinHostPort(host, port))
	}
}

func TestAddressIsCheckedAtTheConnection(t *testing.T) {
	s := startHosts(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/again" {
			http.Redirect(w, r, "https://"+hostA+"/file", http.StatusFound)
			return
		}
		_, _ = io.WriteString(w, "data")
	}, nil)
	const closed = "not on the public internet"
	get := func(path string, open string, answers ...string) (string, error) {
		t.Helper()
		d := s.downloader(t, func(o *Options) { o.Dial = s.realDialer(fakeDNS(t, answers...), open) })
		buf, _, err := d.toBuffer(t.Context(), "https://"+hostA+path+"?p="+password)
		return buf.String(), err
	}
	// The host is allowed and resolves to this machine.
	_, err := get("/file", "", "127.0.0.1")
	wantErr(t, err, closed)
	if n := s.conn.Load(); n != 0 {
		t.Errorf("%d connections to a closed address", n)
	}
	if strings.Contains(err.Error(), "127.") {
		t.Errorf("the error names the address: %v", err)
	}
	// The same way works with an address that passes.
	if got, err := get("/again", "127.0.0.1", "127.0.0.1"); err != nil || got != "data" {
		t.Errorf("open address: %q, %v", got, err)
	}
	// The second answer for the same name is a private address.
	_, err = get("/again", "127.0.0.1", "127.0.0.1", "10.0.0.1")
	wantErr(t, err, closed)
}

func TestDefaultTransport(t *testing.T) {
	d, err := New(Options{Hosts: testHosts, Directories: []string{"/x"}, MaxBytes: 1, Timeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if d.transport.Proxy != nil {
		t.Error("the transport uses a proxy")
	}
	if c := d.transport.TLSClientConfig; c.MinVersion != tls.VersionTLS12 || c.InsecureSkipVerify || c.RootCAs != nil {
		t.Errorf("TLS config = %+v", c)
	}
	// Without the Dial of a test the check is there.
	if _, err := d.transport.DialContext(t.Context(), "tcp", "127.0.0.1:443"); err == nil || !strings.Contains(err.Error(), errClosedAddress.Error()) {
		t.Errorf("dialing loopback: %v", err)
	}
	for _, o := range []Options{{}, {Hosts: testHosts, Directories: []string{"/x"}, MaxBytes: 1}, {Hosts: testHosts, Directories: []string{"/x"}, Timeout: 1}, {Hosts: testHosts, MaxBytes: 1, Timeout: 1}} {
		if _, err := New(o); err == nil {
			t.Errorf("New(%+v) works", o)
		}
	}
}

func TestFetch(t *testing.T) {
	data := bytes.Repeat([]byte("0123456789abcdef"), 40_000)
	for _, h2 := range []bool{false, true} {
		s := startHosts(t, func(w http.ResponseWriter, _ *http.Request) {
			http.SetCookie(w, &http.Cookie{Name: "a", Value: "b"})
			_, _ = w.Write(data)
		}, func(srv *httptest.Server) { srv.EnableHTTP2 = h2 })
		d := s.downloader(t, nil)
		for range 2 {
			buf, f, err := d.toBuffer(t.Context(), "https://"+hostA+"/private/a.zip?p="+password)
			if err != nil || !bytes.Equal(buf.Bytes(), data) || f.size != int64(len(data)) || f.sha256 != shaOf(data) {
				t.Fatalf("h2 %v: %d bytes, %+v, %v", h2, buf.Len(), f, err)
			}
		}
		for _, r := range s.requests() {
			if r.Method != http.MethodGet || r.Host != hostA || r.URL.RequestURI() != "/private/a.zip?p="+password || (r.ProtoMajor == 2) != h2 {
				t.Errorf("request %s %s %s %s", r.Proto, r.Method, r.Host, r.URL)
			}
			if r.Header.Get("Accept-Encoding") != "identity" || r.Header.Get("Cookie") != "" || r.Header.Get("Authorization") != "" {
				t.Errorf("headers %v", r.Header)
			}
		}
	}
}

func TestRedirects(t *testing.T) {
	var mu sync.Mutex
	var location string
	code := http.StatusFound
	s := startHosts(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		var left int
		if n, _ := fmt.Sscanf(r.URL.Path, "/left/%d", &left); n == 1 && left > 0 {
			w.Header().Set("Location", fmt.Sprintf("/left/%d", left-1))
			w.WriteHeader(http.StatusTemporaryRedirect)
			return
		}
		if r.URL.Path == "/private/start" {
			http.SetCookie(w, &http.Cookie{Name: "a", Value: "b"})
			w.Header().Set("Location", location)
			w.WriteHeader(code)
			return
		}
		_, _ = io.WriteString(w, r.Host+r.URL.RequestURI())
	}, nil)
	d := s.downloader(t, nil)
	get := func(l string) (string, error) {
		mu.Lock()
		location = l
		mu.Unlock()
		buf, _, err := d.toBuffer(t.Context(), "https://"+hostA+"/private/start?p="+password)
		return buf.String(), err
	}
	for l, want := range map[string]string{
		"https://" + hostB + "/f?sig=1":     hostB + "/f?sig=1",
		"https://" + hostB + ":443/f?sig=1": hostB + "/f?sig=1",
		"//" + hostB + "/f":                 hostB + "/f",
		"/f?x=y":                            hostA + "/f?x=y",
		"f":                                 hostA + "/private/f",
	} {
		if got, err := get(l); err != nil || got != want {
			t.Errorf("redirect to %s: %q, %v", l, got, err)
		}
	}
	for _, c := range []int{301, 303, 307, 308} {
		code = c
		if got, err := get("/f"); err != nil || got != hostA+"/f" {
			t.Errorf("status %d: %q, %v", c, got, err)
		}
	}
	for _, r := range s.requests() {
		if r.Header.Get("Referer") != "" || r.Header.Get("Cookie") != "" {
			t.Errorf("%s: headers %v", r.URL, r.Header)
		}
	}
	for l, want := range map[string]string{
		"https://other.example.org/private/x?p=" + password: "other.example.org is not on the list",
		"http://" + hostA + "/private/x?p=" + password:      "https://",
		"https://" + hostA + ":8443/private/x":              "port",
		"https://127.0.0.1/private/x":                       "not on the list",
		"https://[::1]/private/x":                           "port or an IP",
		"https://u:" + password + "@" + hostA + "/":         "user name",
		"https://" + hostA + "/private/../x":                "parts",
		"../x":                                              "parts",
		"/%2e%2e/x":                                         "parts",
		"https://" + hostA + "/x#fragment":                  "fragment",
		"https://CDN7.example.net/":                         "lower case",
		"file:///etc/passwd":                                "https://",
		"":                                                  "cannot be read",
		"https://" + hostA + "/%zz" + password:              "cannot be read",
	} {
		before := len(s.requests())
		_, err := get(l)
		wantErr(t, err, want)
		if n := len(s.requests()) - before; n != 1 {
			t.Errorf("redirect to %s: %d requests, want only the first", l, n)
		}
	}
	if buf, _, err := d.toBuffer(t.Context(), "https://"+hostA+"/left/5"); err != nil || buf.String() != hostA+"/left/0" {
		t.Errorf("5 redirects: %q, %v", buf, err)
	}
	_, _, err := d.toBuffer(t.Context(), "https://"+hostA+"/left/6")
	wantErr(t, err, "more than 5 redirects")
}

// failures are the answers that end in an error, by the path that asks for
// them. TestFailuresLeaveNothing goes through them with a file.
var failures = map[string]struct {
	handler http.HandlerFunc
	want    string
}{
	"status": {func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "the body "+password, http.StatusForbidden)
	}, "status 403"},
	"partial": {func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusPartialContent) }, "status 206"},
	"announced": {func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "1048577")
		_, _ = w.Write(make([]byte, 1<<20+1))
	}, "larger than 1048576 bytes"},
	"unannounced": {func(w http.ResponseWriter, _ *http.Request) {
		w.(http.Flusher).Flush()
		_, _ = w.Write(make([]byte, 1<<20+1))
	}, "larger than 1048576 bytes"},
	"short": {func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "1000")
		_, _ = w.Write(make([]byte, 999))
		w.(http.Flusher).Flush()
		panic(http.ErrAbortHandler)
	}, "before the file was complete"},
	"cut": {func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(make([]byte, 5000))
		w.(http.Flusher).Flush()
		panic(http.ErrAbortHandler)
	}, "before the file was complete"},
	"gzip": {func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Encoding", "gzip")
		_, _ = io.WriteString(w, "x")
	}, "compressed"},
	"gone": {func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }, "connection to the host failed"},
	"foreign": {func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://other.example.org/private/?p="+password, http.StatusFound)
	}, "not on the list"},
	"stall": {func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(make([]byte, 5000))
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}, "no data for"},
	"silent": {func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }, "no data for"},
}

func failing(w http.ResponseWriter, r *http.Request) {
	failures[strings.TrimPrefix(r.URL.Path, "/private/")].handler(w, r)
}

func TestFetchFailures(t *testing.T) {
	s := startHosts(t, failing, nil)
	for name, f := range failures {
		t.Run(name, func(t *testing.T) {
			d := s.downloader(t, nil)
			d.stall = 500 * time.Millisecond
			_, got, err := d.toBuffer(t.Context(), "https://"+hostA+"/private/"+name+"?p="+password)
			wantErr(t, err, f.want)
			if got != (fetched{}) {
				t.Errorf("result %+v with an error", got)
			}
		})
	}
}

// Exactly the limit is not too much, with and without Content-Length.
func TestFetchLimit(t *testing.T) {
	s := startHosts(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/chunked" {
			w.(http.Flusher).Flush()
		}
		_, _ = w.Write(make([]byte, 1<<20))
	}, nil)
	d := s.downloader(t, nil)
	for _, p := range []string{"/plain", "/chunked"} {
		if _, f, err := d.toBuffer(t.Context(), "https://"+hostA+p); err != nil || f.size != 1<<20 {
			t.Errorf("%s: %+v, %v", p, f, err)
		}
	}
}

// What is announced as too large is refused before there is a file for it.
func TestAnnouncedSize(t *testing.T) {
	s := startHosts(t, func(w http.ResponseWriter, _ *http.Request) { w.Header().Set("Content-Length", "1048577") }, nil)
	d := s.downloader(t, nil)
	_, err := d.fetch(t.Context(), "https://"+hostA+"/f", 1<<20, func() (io.Writer, error) {
		t.Error("a file was opened")
		return io.Discard, nil
	})
	wantErr(t, err, "larger than 1048576")
}

// net/http reports most of this itself, but not for every way a body can end.
func TestReceiveShort(t *testing.T) {
	for length, want := range map[int64]error{-1: nil, 4: nil, 5: io.ErrUnexpectedEOF, 3: io.ErrUnexpectedEOF} {
		if _, err := receive(io.Discard, strings.NewReader("data"), length, 10, func() {}); !errors.Is(err, want) {
			t.Errorf("length %d: %v, want %v", length, err, want)
		}
	}
}

// Data that keeps coming resets the limit of the silence, not that of the whole.
func TestFetchTime(t *testing.T) {
	s := startHosts(t, func(w http.ResponseWriter, r *http.Request) {
		for i := 0; i < 15 || r.URL.Path == "/endless"; i++ {
			if _, err := io.WriteString(w, "x"); err != nil || r.Context().Err() != nil {
				return
			}
			w.(http.Flusher).Flush()
			time.Sleep(100 * time.Millisecond)
		}
	}, nil)
	d := s.downloader(t, nil)
	d.stall = time.Second
	if _, f, err := d.toBuffer(t.Context(), "https://"+hostA+"/slow"); err != nil || f.size != 15 {
		t.Errorf("slow: %+v, %v", f, err)
	}
	d = s.downloader(t, func(o *Options) { o.Timeout = 700 * time.Millisecond })
	_, _, err := d.toBuffer(t.Context(), "https://"+hostA+"/endless")
	wantErr(t, err, "took longer than")

	d = s.downloader(t, nil)
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	_, _, err = d.toBuffer(ctx, "https://"+hostA+"/endless")
	wantErr(t, err, "cancelled")
}

func TestFetchTLS(t *testing.T) {
	ok := func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "x") }
	s := startHosts(t, ok, nil)
	d := s.downloader(t, nil)
	d.transport.TLSClientConfig.RootCAs = x509.NewCertPool()
	_, _, err := d.toBuffer(t.Context(), "https://"+hostA+"/private/?p="+password)
	wantErr(t, err, "certificate")
	// The certificate does not have this name.
	d = s.downloader(t, nil)
	_, _, err = d.toBuffer(t.Context(), "https://cdn8.example.net/")
	wantErr(t, err, "certificate")

	old := startHosts(t, ok, func(srv *httptest.Server) {
		srv.TLS.MinVersion, srv.TLS.MaxVersion = tls.VersionTLS11, tls.VersionTLS11
	})
	_, _, err = old.downloader(t, nil).toBuffer(t.Context(), "https://"+hostA+"/")
	wantErr(t, err, "connection to the host failed")
}

func FuzzParseURL(f *testing.F) {
	d, err := New(Options{Hosts: testHosts, Directories: []string{"/x"}, MaxBytes: 1, Timeout: time.Second})
	if err != nil {
		f.Fatal(err)
	}
	for _, s := range []string{"https://" + hostA + "/a", "https://" + hostB + ":443/", "//x", "../a", `https://` + hostA + `\@evil.example`, "https://a@" + hostA, "https://" + hostA + "%2eevil.example/"} {
		f.Add(s)
	}
	base, err := d.parseURL("https://" + hostA + "/dir/file")
	if err != nil {
		f.Fatal(err)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		if u, err := d.parseURL(raw); err == nil && u.String() != raw {
			t.Errorf("%q is used as %q", raw, u)
		}
		for _, parse := range []func() (*http.Request, error){
			func() (*http.Request, error) {
				u, err := d.parseURL(raw)
				if err != nil {
					return nil, err
				}
				return http.NewRequest(http.MethodGet, u.String(), nil)
			},
			func() (*http.Request, error) {
				u, err := d.redirectURL(base, raw)
				if err != nil {
					return nil, err
				}
				return http.NewRequest(http.MethodGet, u.String(), nil)
			},
		} {
			r, err := parse()
			if err != nil {
				continue
			}
			h := r.URL.Host
			cdn := strings.HasPrefix(h, "cdn") && strings.HasSuffix(h, ".example.net") && strings.Count(h, ".") == 2
			if r.URL.Scheme != "https" || r.URL.User != nil || r.Host != h || h != hostA && !cdn {
				t.Errorf("%q leads to %q", raw, r.URL)
			}
		}
	})
}
