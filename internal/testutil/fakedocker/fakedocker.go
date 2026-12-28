// Package fakedocker is a fake Docker Engine API for tests: it implements
// the calls of the docker sandbox (create, attach over a hijacked
// connection with the multiplexed stream, start, stop, remove, inspect,
// pull). A started container runs a Go function (by default the fake MCP
// server) instead of a real image.
package fakedocker

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/WackEarl/mcportal/internal/testutil/fakemcp"
)

// Program is what a started container runs. It ends when ctx is done (the
// container was stopped or removed) or when stdin ends.
type Program func(ctx context.Context, stdin io.Reader, stdout, stderr io.Writer)

// MCPProgram runs the fake MCP server on the container's standard streams
// and writes a line to standard error first.
func MCPProgram(ctx context.Context, stdin io.Reader, stdout, stderr io.Writer) {
	_, _ = io.WriteString(stderr, "fake sandbox starting\n")
	_ = fakemcp.NewServer().Run(ctx, &mcp.IOTransport{Reader: io.NopCloser(stdin), Writer: nopCloser{stdout}})
}

type nopCloser struct{ io.Writer }

func (nopCloser) Close() error { return nil }

// Container is the state of a fake container.
type Container struct {
	ID      string
	Name    string
	Labels  map[string]string
	Body    map[string]any // the create request
	Running bool
	Removed bool
	Query   string // query of the last remove request
}

type container struct {
	Container
	conn   net.Conn
	stdin  io.Reader // what the client wrote (the buffered reader of the hijacked connection)
	cancel context.CancelFunc
}

// put adds a container with a new ID. The caller holds s.mu.
func (s *Server) put(name string, labels map[string]string, body map[string]any) *container {
	s.lastID++
	c := &container{cancel: func() {}}
	c.ID, c.Name, c.Labels, c.Body = fmt.Sprintf("%064x", s.lastID), name, labels, body
	s.containers[name] = c
	return c
}

// find returns the container with this ID or name, nil if there is none. The
// caller holds s.mu.
func (s *Server) find(ref string) *container {
	for _, c := range s.containers {
		if c.ID == ref {
			return c
		}
	}
	return s.containers[ref]
}

// Server is the fake daemon. The exported fields may be set before the
// first request.
type Server struct {
	*httptest.Server
	// Program runs in started containers (default MCPProgram).
	Program Program
	// DenyPull makes pulls answer 403, like a proxy without IMAGES.
	DenyPull bool
	// PullError makes a pull fail with this message in the stream.
	PullError string
	// AttachStatus, StartStatus and RemoveStatus make that call fail with the
	// status (and a Docker style message) instead of doing its work.
	AttachStatus, StartStatus, RemoveStatus int
	// RemoveDelay is how long a remove takes before it has any effect.
	RemoveDelay time.Duration

	t          testing.TB
	mu         sync.Mutex
	images     map[string]bool
	containers map[string]*container
	lastID     int
	calls      []string
	removed    []Container
	wg         sync.WaitGroup

	hangAt   string
	hangDo   func()
	pullGate chan struct{}
	closed   chan struct{} // closed when the test ends
}

// The requests that HangAt can leave without an answer.
const (
	Inspect = "inspect"
	Create  = "create"
	Attach  = "attach"
	Start   = "start"
)

// HangAt makes every request of kind op stay without an answer until the
// client gives up; "" ends that. A hung create still creates the container, as
// the daemon may, unless instead is given: then only instead runs.
func (s *Server) HangAt(op string, instead func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.hangAt, s.hangDo = op, instead
}

// GatePulls makes pulls wait until the returned function is called. A pull
// whose client gives up before that is aborted, as Docker does.
func (s *Server) GatePulls() (release func()) {
	gate := make(chan struct{})
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pullGate = gate
	return sync.OnceFunc(func() { close(gate) })
}

// HasImage reports whether the image is on the host.
func (s *Server) HasImage(ref string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.images[ref]
}

func (s *Server) hanging(op string) (bool, func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.hangAt == op, s.hangDo
}

// hang waits until the client of r is gone or the test ends.
func (s *Server) hang(r *http.Request) {
	select {
	case <-r.Context().Done():
	case <-s.closed:
	}
}

// New starts a fake daemon that is closed when the test ends.
func New(tb testing.TB) *Server {
	tb.Helper()
	s := &Server{Program: MCPProgram, t: tb, images: map[string]bool{}, containers: map[string]*container{}, closed: make(chan struct{})}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /_ping", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Api-Version", "1.54")
		_, _ = io.WriteString(w, "OK")
	})
	mux.HandleFunc("POST /containers/create", s.create)
	mux.HandleFunc("GET /containers/{name}/json", s.inspect)
	mux.HandleFunc("POST /containers/{name}/attach", s.attach)
	mux.HandleFunc("POST /containers/{name}/start", s.start)
	mux.HandleFunc("POST /containers/{name}/stop", s.stop)
	mux.HandleFunc("DELETE /containers/{name}", s.remove)
	mux.HandleFunc("POST /images/create", s.pull)
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.calls = append(s.calls, r.Method+" "+r.URL.Path)
		s.mu.Unlock()
		mux.ServeHTTP(w, r)
	}))
	tb.Cleanup(func() {
		close(s.closed)
		s.mu.Lock()
		for _, c := range s.containers {
			c.cancel()
			if c.conn != nil {
				_ = c.conn.Close()
			}
		}
		s.mu.Unlock()
		s.Close()
		s.wg.Wait()
	})
	return s
}

// AddImage makes an image (repository@sha256:...) available on the host.
func (s *Server) AddImage(ref string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.images[ref] = true
}

// AddContainer adds a stopped container, for example a left-over of an
// earlier run.
func (s *Server) AddContainer(name string, labels map[string]string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.put(name, labels, nil)
}

// Calls returns "METHOD /path" of every request, in order.
func (s *Server) Calls() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.calls...)
}

// Container returns the container with name (also a removed one is gone).
func (s *Server) Container(name string) (Container, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.containers[name]
	if !ok {
		return Container{}, false
	}
	return c.Container, true
}

// Names returns the names of all existing containers, sorted.
func (s *Server) Names() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for n := range s.containers {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

func reply(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func msg(w http.ResponseWriter, code int, format string, args ...any) {
	reply(w, code, map[string]string{"message": fmt.Sprintf(format, args...)})
}

func (s *Server) create(w http.ResponseWriter, r *http.Request) {
	name := r.URL.Query().Get("name")
	var body map[string]any
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		msg(w, http.StatusBadRequest, "bad body")
		return
	}
	_, _ = io.Copy(io.Discard, r.Body) // lets the server notice that the client is gone
	hang, instead := s.hanging(Create)
	if hang && instead != nil {
		instead()
		s.hang(r)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	image, _ := body["Image"].(string)
	if !s.images[image] {
		msg(w, http.StatusNotFound, "No such image: %s", image)
		return
	}
	if _, ok := s.containers[name]; ok {
		msg(w, http.StatusConflict, "Conflict. The container name %q is already in use", name)
		return
	}
	labels := map[string]string{}
	if l, ok := body["Labels"].(map[string]any); ok {
		for k, v := range l {
			labels[k], _ = v.(string)
		}
	}
	id := s.put(name, labels, body).ID
	if hang {
		s.mu.Unlock()
		s.hang(r)
		s.mu.Lock()
		return
	}
	reply(w, http.StatusCreated, map[string]string{"Id": id})
}

func (s *Server) lookup(w http.ResponseWriter, name string) *container {
	c := s.find(name)
	if c == nil {
		msg(w, http.StatusNotFound, "No such container: %s", name)
		return nil
	}
	return c
}

func (s *Server) inspect(w http.ResponseWriter, r *http.Request) {
	if hang, _ := s.hanging(Inspect); hang {
		s.hang(r)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.lookup(w, r.PathValue("name"))
	if c == nil {
		return
	}
	reply(w, http.StatusOK, map[string]any{
		"Id":     c.ID,
		"State":  map[string]any{"Running": c.Running},
		"Config": map[string]any{"Labels": c.Labels},
	})
}

// attach hijacks the connection and answers 101; what the container writes
// follows as frames of the multiplexed stream.
func (s *Server) attach(w http.ResponseWriter, r *http.Request) {
	if hang, _ := s.hanging(Attach); hang {
		s.hang(r)
		return
	}
	if s.AttachStatus != 0 {
		msg(w, s.AttachStatus, "attach failed on purpose")
		return
	}
	s.mu.Lock()
	c := s.lookup(w, r.PathValue("name"))
	s.mu.Unlock()
	if c == nil {
		return
	}
	if !strings.EqualFold(r.Header.Get("Upgrade"), "tcp") {
		msg(w, http.StatusBadRequest, "expected an upgrade to tcp")
		return
	}
	conn, brw, err := http.NewResponseController(w).Hijack()
	if err != nil {
		s.t.Errorf("fakedocker: hijack: %v", err)
		return
	}
	// Register the stream before the client can see the 101, so that a
	// start right after the attach always finds it.
	s.mu.Lock()
	c.conn = conn
	c.stdin = brw
	s.mu.Unlock()
	_, _ = io.WriteString(brw, "HTTP/1.1 101 UPGRADED\r\nContent-Type: application/vnd.docker.multiplexed-stream\r\nConnection: Upgrade\r\nUpgrade: tcp\r\n\r\n")
	_ = brw.Flush()
}

func (s *Server) start(w http.ResponseWriter, r *http.Request) {
	if hang, _ := s.hanging(Start); hang {
		s.hang(r)
		return
	}
	if s.StartStatus != 0 {
		msg(w, s.StartStatus, "start failed on purpose")
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.lookup(w, r.PathValue("name"))
	if c == nil {
		return
	}
	if c.Running {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	if c.conn == nil {
		msg(w, http.StatusConflict, "the fake needs an attach before start")
		return
	}
	ctx, cancel := context.WithCancel(context.WithoutCancel(r.Context()))
	c.cancel = cancel
	c.Running = true
	conn, stdin := c.conn, c.stdin
	prog := s.Program
	s.wg.Go(func() {
		var mu sync.Mutex
		prog(ctx, stdin, &frameWriter{w: conn, typ: 1, mu: &mu}, &frameWriter{w: conn, typ: 2, mu: &mu})
		s.mu.Lock()
		c.Running = false
		s.mu.Unlock()
		_ = conn.Close() // the end of the container ends the stream
	})
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) stop(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	c := s.lookup(w, r.PathValue("name"))
	if c == nil {
		s.mu.Unlock()
		return
	}
	running := c.Running
	c.cancel()
	s.mu.Unlock()
	if !running {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) remove(w http.ResponseWriter, r *http.Request) {
	if s.RemoveStatus != 0 {
		msg(w, s.RemoveStatus, "remove failed on purpose")
		return
	}
	time.Sleep(s.RemoveDelay)
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.lookup(w, r.PathValue("name"))
	if c == nil {
		return
	}
	c.cancel()
	if c.conn != nil {
		_ = c.conn.Close()
	}
	c.Removed = true
	c.Query = r.URL.RawQuery
	delete(s.containers, c.Name)
	s.removed = append(s.removed, c.Container)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) pull(w http.ResponseWriter, r *http.Request) {
	if s.DenyPull {
		http.Error(w, "403 Forbidden", http.StatusForbidden)
		return
	}
	ref := r.URL.Query().Get("fromImage") + "@" + r.URL.Query().Get("tag")
	s.mu.Lock()
	gate := s.pullGate
	s.mu.Unlock()
	if gate != nil {
		select {
		case <-gate:
		case <-r.Context().Done():
			return
		case <-s.closed:
			return
		}
	}
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, `{"status":"Pulling from library"}`+"\n")
	if s.PullError != "" {
		_ = json.NewEncoder(w).Encode(map[string]string{"error": s.PullError})
		return
	}
	s.AddImage(ref)
	_, _ = io.WriteString(w, `{"status":"Status: Downloaded newer image"}`+"\n")
}

// Removed returns the containers that were removed, in order.
func (s *Server) Removed() []Container {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Container(nil), s.removed...)
}

// maxChunk is the size of the pieces Docker copies a container's output in:
// it never sends a larger frame.
const maxChunk = 32 << 10

// frameWriter writes the data as frames of the multiplexed stream.
type frameWriter struct {
	w   io.Writer
	typ byte
	mu  *sync.Mutex
}

func (f *frameWriter) Write(p []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for n := 0; n < len(p); {
		chunk := p[n:min(n+maxChunk, len(p))]
		hdr := [8]byte{f.typ}
		binary.BigEndian.PutUint32(hdr[4:], uint32(len(chunk)))
		if _, err := f.w.Write(append(hdr[:], chunk...)); err != nil {
			return n, err
		}
		n += len(chunk)
	}
	return len(p), nil
}
