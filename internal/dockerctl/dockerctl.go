// Package dockerctl is a minimal client for a Docker socket proxy. The wake
// client only inspects, starts and stops containers by name. The sandbox
// calls (sandbox.go) additionally create, attach to and remove the sandbox
// containers; they are only used with the proxy of the sandbox. Nothing else
// of the Docker API is used, so a proxy can deny everything else.
package dockerctl

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// ErrNoSuchContainer is returned when the container does not exist.
var ErrNoSuchContainer = errors.New("no such container")

// maxBody limits what is read from a proxy response.
const maxBody = 1 << 20

// Client talks to the Docker API behind a socket proxy.
type Client struct {
	base string
	http *http.Client
	// dial opens a raw connection to the proxy, for the attach stream.
	dial func(ctx context.Context) (net.Conn, error)
}

// New returns a client for the proxy at base: an http or https URL without a
// trailing slash, or unix:///absolute/path of a socket. hc may be nil.
// Redirects are never followed: a proxy has no reason to send one, and
// following it could leak requests elsewhere.
func New(base string, hc *http.Client) *Client {
	c := &http.Client{}
	if hc != nil {
		*c = *hc
	}
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	cl := &Client{base: base, http: c}
	if path, ok := strings.CutPrefix(base, "unix://"); ok {
		cl.base = "http://docker"
		cl.dial = func(ctx context.Context) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", path)
		}
		if c.Transport == nil {
			c.Transport = &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) { return cl.dial(ctx) }}
		}
		return cl
	}
	cl.dial = func(ctx context.Context) (net.Conn, error) { return dialURL(ctx, base) }
	return cl
}

// Ping asks the proxy for /_ping. It returns the Docker API version the
// proxy reports (may be empty). A non-200 answer is an error that contains
// the status.
func (c *Client) Ping(ctx context.Context) (apiVersion string, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+"/_ping", nil)
	if err != nil {
		return "", err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return "", fmt.Errorf("docker: %w", err)
	}
	_ = resp.Body.Close() // only the status and the header matter
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("docker: /_ping answers %s", resp.Status)
	}
	return resp.Header.Get("Api-Version"), nil
}

// reply is a read and closed response.
type reply struct {
	code   int
	status string
	body   []byte
}

func (c *Client) do(ctx context.Context, method, path string) (reply, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, nil)
	if err != nil {
		return reply{}, err
	}
	return c.roundTrip(req)
}

func (c *Client) roundTrip(req *http.Request) (reply, error) {
	resp, err := c.http.Do(req)
	if err != nil {
		return reply{}, fmt.Errorf("docker: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil {
		return reply{}, fmt.Errorf("docker: %w", err)
	}
	return reply{code: resp.StatusCode, status: resp.Status, body: body}, nil
}

func containerPath(name string) string {
	return "/containers/" + url.PathEscape(name)
}

func apiError(op, name string, r reply) error {
	if r.code == http.StatusNotFound {
		return fmt.Errorf("docker %s %q: %w", op, name, ErrNoSuchContainer)
	}
	var e struct {
		Message string `json:"message"`
	}
	msg := r.status
	if json.Unmarshal(r.body, &e) == nil && e.Message != "" {
		msg = e.Message
	}
	return fmt.Errorf("docker %s %q: %s", op, name, msg)
}

// Running reports whether the container is running.
func (c *Client) Running(ctx context.Context, name string) (bool, error) {
	r, err := c.do(ctx, http.MethodGet, containerPath(name)+"/json")
	if err != nil {
		return false, err
	}
	if r.code != http.StatusOK {
		return false, apiError("inspect", name, r)
	}
	var info struct {
		State struct {
			Running bool `json:"Running"`
		} `json:"State"`
	}
	if err := json.Unmarshal(r.body, &info); err != nil {
		return false, fmt.Errorf("docker inspect %q: malformed answer", name)
	}
	return info.State.Running, nil
}

// Start starts the container. It reports started=false when the container
// was already running; such a container belongs to someone else and must
// not be stopped by the caller. When the request was sent but its answer
// is lost (timeout, cancelled context), the container may be running
// because of this call: started is then true together with the error, so
// that the caller stops it again (stopping a stopped container is harmless).
func (c *Client) Start(ctx context.Context, name string) (started bool, err error) {
	running, err := c.Running(ctx, name)
	if err != nil {
		return false, err
	}
	if running {
		return false, nil
	}
	r, err := c.do(ctx, http.MethodPost, containerPath(name)+"/start")
	if err != nil {
		return true, err
	}
	switch r.code {
	case http.StatusNoContent:
		return true, nil
	case http.StatusNotModified:
		// Started by someone else between inspect and start.
		return false, nil
	default:
		return false, apiError("start", name, r)
	}
}

// Stop stops the container; Docker kills it after timeout. A container
// that is already stopped is not an error.
func (c *Client) Stop(ctx context.Context, name string, timeout time.Duration) error {
	secs := max(int(timeout/time.Second), 0)
	r, err := c.do(ctx, http.MethodPost, containerPath(name)+"/stop?t="+strconv.Itoa(secs))
	if err != nil {
		return err
	}
	switch r.code {
	case http.StatusNoContent, http.StatusNotModified:
		return nil
	default:
		return apiError("stop", name, r)
	}
}
