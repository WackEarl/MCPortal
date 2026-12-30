package dockerctl

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/tls"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Errors of the sandbox calls.
var (
	// ErrNoSuchImage: the image is not on the Docker host.
	ErrNoSuchImage = errors.New("no such image")
	// ErrNameInUse: a container of that name exists.
	ErrNameInUse = errors.New("container name already in use")
)

// Limits of every sandbox container. They are not configurable.
const (
	// PidsLimit bounds the number of processes and threads.
	PidsLimit = 256
	// TmpSize is the size of the only writable place, a tmpfs at /tmp.
	TmpSize = "64m"
	// DefaultUser is the user:group of the process in the container unless
	// the server says otherwise: nobody. It is never root.
	DefaultUser = "65534:65534"
	// DefaultNanoCPUs is the CPU limit unless the server says otherwise: one
	// CPU, in units of 1e-9 CPUs.
	DefaultNanoCPUs = 1_000_000_000
	// LabelSandbox marks a container as a sandbox of MCPortal; its value is
	// the server name. MCPortal only ever removes containers that have it.
	LabelSandbox = "io.github.wackearl.mcportal.sandbox"
)

// SandboxSpec describes one sandbox container. Everything that protects the
// host is fixed in createBody; the fields here only select values.
type SandboxSpec struct {
	// Name is the container name, "mcportal-sandbox-<server>".
	Name string
	// Server is the server name, stored in the label.
	Server string
	// Image is repository@sha256:<digest>.
	Image string
	// Args are passed to the image's entrypoint.
	Args []string
	// Env is KEY=VALUE.
	Env []string
	// Network is "none" or "bridge".
	Network string
	// MemoryBytes is the memory limit; swap is off.
	MemoryBytes int64
	// User is "uid[:gid]" (numbers, not root) of the container's process;
	// empty means DefaultUser. The image's own user is never used: it is
	// often root.
	User string
	// NanoCPUs is the CPU limit in 1e-9 CPUs; 0 means DefaultNanoCPUs.
	NanoCPUs int64
}

// createBody is the body of POST /containers/create. The container has a
// read-only root (and a small tmpfs at /tmp), no capabilities, no new
// privileges, a non-root user, a process, a memory and a CPU limit, no mounts, no published ports,
// no log driver (the MCP traffic would fill the disk) and speaks MCP over
// its standard streams.
func (s SandboxSpec) createBody() map[string]any {
	body := map[string]any{
		"Image":        s.Image,
		"User":         cmp.Or(s.User, DefaultUser),
		"Env":          s.Env,
		"Tty":          false,
		"OpenStdin":    true,
		"StdinOnce":    true,
		"AttachStdin":  true,
		"AttachStdout": true,
		"AttachStderr": true,
		"Labels":       map[string]string{LabelSandbox: s.Server},
		"HostConfig": map[string]any{
			"Privileged":      false,
			"ReadonlyRootfs":  true,
			"CapDrop":         []string{"ALL"},
			"SecurityOpt":     []string{"no-new-privileges"},
			"NetworkMode":     s.Network,
			"Memory":          s.MemoryBytes,
			"MemorySwap":      s.MemoryBytes,
			"NanoCpus":        cmp.Or(s.NanoCPUs, DefaultNanoCPUs),
			"PidsLimit":       PidsLimit,
			"Tmpfs":           map[string]string{"/tmp": "rw,noexec,nosuid,nodev,size=" + TmpSize},
			"IpcMode":         "private",
			"PublishAllPorts": false,
			"AutoRemove":      false,
			"RestartPolicy":   map[string]any{"Name": "no"},
			"LogConfig":       map[string]any{"Type": "none"},
		},
	}
	if len(s.Args) > 0 {
		body["Cmd"] = s.Args
	}
	return body
}

// CreateSandbox creates (does not start) the container and returns its ID.
// The other calls take the ID as well as a name; only the ID is sure to mean
// this container and not a later one of the same name.
func (c *Client) CreateSandbox(ctx context.Context, spec SandboxSpec) (id string, err error) {
	payload, err := json.Marshal(spec.createBody())
	if err != nil {
		return "", fmt.Errorf("docker create %q: %w", spec.Name, err)
	}
	r, err := c.send(ctx, http.MethodPost, "/containers/create?name="+url.QueryEscape(spec.Name), "application/json", bytes.NewReader(payload))
	if err != nil {
		return "", err
	}
	switch r.code {
	case http.StatusCreated:
		var created struct {
			ID string `json:"Id"`
		}
		if err := json.Unmarshal(r.body, &created); err != nil || created.ID == "" {
			return "", fmt.Errorf("docker create %q: malformed answer", spec.Name)
		}
		return created.ID, nil
	case http.StatusNotFound:
		return "", fmt.Errorf("docker create %q: %w", spec.Name, ErrNoSuchImage)
	case http.StatusConflict:
		return "", fmt.Errorf("docker create %q: %w", spec.Name, ErrNameInUse)
	default:
		return "", apiError("create", spec.Name, r)
	}
}

// send is do with a body.
func (c *Client) send(ctx context.Context, method, path, contentType string, body io.Reader) (reply, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, body)
	if err != nil {
		return reply{}, err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	return c.roundTrip(req)
}

// Labels returns the ID and the labels of the container, or
// ErrNoSuchContainer.
func (c *Client) Labels(ctx context.Context, name string) (id string, labels map[string]string, err error) {
	r, err := c.do(ctx, http.MethodGet, containerPath(name)+"/json")
	if err != nil {
		return "", nil, err
	}
	if r.code != http.StatusOK {
		return "", nil, apiError("inspect", name, r)
	}
	var info struct {
		ID     string `json:"Id"`
		Config struct {
			Labels map[string]string `json:"Labels"`
		} `json:"Config"`
	}
	if err := json.Unmarshal(r.body, &info); err != nil || info.ID == "" {
		return "", nil, fmt.Errorf("docker inspect %q: malformed answer", name)
	}
	return info.ID, info.Config.Labels, nil
}

// Remove force-removes the container with its anonymous volumes. A missing
// container is not an error.
func (c *Client) Remove(ctx context.Context, name string) error {
	r, err := c.do(ctx, http.MethodDelete, containerPath(name)+"?force=1&v=1")
	if err != nil {
		return err
	}
	switch r.code {
	case http.StatusNoContent, http.StatusNotFound:
		return nil
	default:
		return apiError("remove", name, r)
	}
}

// pullLineLimit bounds one line of the progress stream of a pull. The stream
// itself has no limit: a large image has a lot of progress, and Docker aborts
// a pull whose answer is no longer read.
const pullLineLimit = 1 << 20

// PullImage pulls image (repository@sha256:...) and waits until Docker is
// done; only ctx limits how long. The proxy must allow it (IMAGES and POST for
// tecnativa's proxy).
func (c *Client) PullImage(ctx context.Context, image string) error {
	repo, digest, ok := strings.Cut(image, "@")
	if !ok {
		return fmt.Errorf("docker pull %q: not a digest reference", image)
	}
	q := url.Values{"fromImage": {repo}, "tag": {digest}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+"/images/create?"+q.Encode(), nil)
	if err != nil {
		return err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("docker pull %q: %w", image, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, maxBody))
		return apiError("pull", image, reply{code: resp.StatusCode, status: resp.Status, body: body})
	}
	// The answer is a stream of JSON progress lines; an error comes as a
	// line {"error": "..."} and the status is still 200.
	lines := bufio.NewScanner(resp.Body)
	lines.Buffer(nil, pullLineLimit)
	for lines.Scan() {
		if len(bytes.TrimSpace(lines.Bytes())) == 0 {
			continue
		}
		var line struct {
			Error string `json:"error"`
		}
		if err := json.Unmarshal(lines.Bytes(), &line); err != nil {
			// A line that was cut off by a broken connection: say that.
			return fmt.Errorf("docker pull %q: %w", image, cmp.Or(lines.Err(), err))
		}
		if line.Error != "" {
			return fmt.Errorf("docker pull %q: %s", image, line.Error)
		}
	}
	if err := lines.Err(); err != nil {
		return fmt.Errorf("docker pull %q: %w", image, err)
	}
	return nil
}

// Stream is the attached standard streams of a container: Read returns its
// stdout, Write goes to its stdin. Standard error is demultiplexed into the
// writer given to Attach.
type Stream struct {
	conn  net.Conn
	stdin io.Writer
	out   *io.PipeReader
	done  chan struct{}
}

// maxFrame bounds one frame of the multiplexed stream, so that a hostile
// container cannot make MCPortal allocate or buffer without limit.
const maxFrame = 16 << 20

// Frame types of the multiplexed stream.
const (
	frameStdout = 1
	frameStderr = 2
)

// Attach opens the standard streams of a created (or running) container.
// The request runs within ctx; after Attach returned, ctx no longer
// matters: the stream ends with Close or when the container's streams end.
// stderr receives the container's standard error; it may be nil.
func (c *Client) Attach(ctx context.Context, name string, stderr io.Writer) (*Stream, error) {
	conn, err := c.dial(ctx)
	if err != nil {
		return nil, fmt.Errorf("docker attach %q: %w", name, err)
	}
	// ctx bounds the handshake.
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	br := bufio.NewReader(conn)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+containerPath(name)+"/attach?stream=1&stdin=1&stdout=1&stderr=1", nil)
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "tcp")
	if err := req.Write(conn); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("docker attach %q: %w", name, err)
	}
	resp, err := http.ReadResponse(br, req) //nolint:bodyclose // the body is the stream; it ends with the connection
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("docker attach %q: %w", name, err)
	}
	var src io.Reader
	switch resp.StatusCode {
	case http.StatusSwitchingProtocols:
		src = br // the rest of the connection is the stream
	case http.StatusOK:
		src = resp.Body
	default:
		body, _ := io.ReadAll(io.LimitReader(resp.Body, maxBody))
		_ = conn.Close()
		return nil, apiError("attach", name, reply{code: resp.StatusCode, status: resp.Status, body: body})
	}
	if !stop() { // ctx ended while the answer arrived: the conn is closed
		_ = conn.Close()
		return nil, fmt.Errorf("docker attach %q: %w", name, context.Cause(ctx))
	}
	pr, pw := io.Pipe()
	st := &Stream{conn: conn, stdin: conn, out: pr, done: make(chan struct{})}
	go func() {
		defer close(st.done)
		demux(src, pw, stderr)
	}()
	return st, nil
}

// demux splits the multiplexed stream: frames of stdout go to out, frames
// of stderr to stderr. The pipe ends with the stream, with the error if it
// was malformed.
func demux(src io.Reader, out *io.PipeWriter, stderr io.Writer) {
	var hdr [8]byte
	for {
		if _, err := io.ReadFull(src, hdr[:]); err != nil {
			if errors.Is(err, io.EOF) {
				err = nil
			}
			out.CloseWithError(err) // nil closes with EOF
			return
		}
		size := int64(binary.BigEndian.Uint32(hdr[4:]))
		if size > maxFrame {
			out.CloseWithError(fmt.Errorf("docker stream: frame of %d bytes", size))
			return
		}
		var dst io.Writer
		switch hdr[0] {
		case frameStdout:
			dst = out
		case frameStderr:
			dst = stderr
		}
		if dst == nil {
			dst = io.Discard // stdin echo (0) and unknown types
		}
		if _, err := io.CopyN(dst, src, size); err != nil {
			if errors.Is(err, io.EOF) {
				err = io.ErrUnexpectedEOF
			}
			out.CloseWithError(err)
			return
		}
	}
}

// Done is closed when the output of the container has ended: the container
// exited, the connection broke or the stream was closed.
func (s *Stream) Done() <-chan struct{} { return s.done }

// CloseRead stops reading the container's output. The connection stays open
// until Close.
func (s *Stream) CloseRead() error { return s.out.Close() }

// Read reads the container's standard output.
func (s *Stream) Read(p []byte) (int, error) { return s.out.Read(p) }

// Write writes to the container's standard input.
func (s *Stream) Write(p []byte) (int, error) { return s.stdin.Write(p) }

// CloseWrite closes the container's standard input (half-close).
func (s *Stream) CloseWrite() error {
	if cw, ok := s.conn.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return nil // a TLS connection cannot half-close; Close ends everything
}

// Close ends the stream and both directions of the connection.
func (s *Stream) Close() error {
	err := s.conn.Close()
	_ = s.out.Close()
	return err
}

// dialURL opens a raw connection to an http or https URL.
func dialURL(ctx context.Context, base string) (net.Conn, error) {
	u, err := url.Parse(base)
	if err != nil || u.Host == "" {
		return nil, errors.New("bad docker URL")
	}
	port := u.Port()
	if port == "" {
		port = map[string]string{"http": "80", "https": "443"}[u.Scheme]
	}
	addr := net.JoinHostPort(u.Hostname(), port)
	d := &net.Dialer{Timeout: 10 * time.Second}
	if u.Scheme != "https" {
		return d.DialContext(ctx, "tcp", addr)
	}
	td := &tls.Dialer{NetDialer: d, Config: &tls.Config{ServerName: u.Hostname(), MinVersion: tls.VersionTLS12}}
	return td.DialContext(ctx, "tcp", addr)
}
