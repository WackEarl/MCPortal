// Package download is the server that MCPortal runs for servers of type
// "download": one tool that loads a file from an allowed host into an allowed
// directory.
package download

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	maxRedirects = 5
	// maxRunning is how many downloads run at the same time.
	maxRunning = 2
	// stallTimeout is the longest time without data.
	stallTimeout = 60 * time.Second
)

// Options are the settings of the server. MCPortal hands them to its child as
// JSON.
type Options struct {
	Hosts       []string      `json:"hosts"`
	Directories []string      `json:"directories"`
	MaxBytes    int64         `json:"maxBytes"`
	Timeout     time.Duration `json:"timeout"`

	Version string `json:"-"`
	// Dial replaces the connections and with them the check of the address. It is
	// only for tests, which have no public address; no setting reaches it.
	Dial func(ctx context.Context, network, address string) (net.Conn, error) `json:"-"`
}

// Downloader loads files.
type Downloader struct {
	opts      Options
	hosts     []*regexp.Regexp
	transport *http.Transport
	stall     time.Duration
	slots     chan struct{}
	// wrap is around the file that is written; tests make it fail.
	wrap func(io.Writer) io.Writer

	mu   sync.Mutex
	busy map[string]bool // the files that are being loaded
}

// New returns a Downloader. The options come from a config that was checked.
func New(opts Options) (*Downloader, error) {
	if len(opts.Hosts) == 0 || len(opts.Directories) == 0 || opts.MaxBytes <= 0 || opts.Timeout <= 0 {
		return nil, errors.New("hosts, directories, a size and a time are needed")
	}
	d := &Downloader{
		opts: opts, stall: stallTimeout, slots: make(chan struct{}, maxRunning), busy: map[string]bool{},
		wrap: func(w io.Writer) io.Writer { return w },
	}
	for _, h := range opts.Hosts {
		d.hosts = append(d.hosts, hostPattern(h))
	}
	dial := opts.Dial
	if dial == nil {
		dial = newDialer().DialContext
	}
	d.transport = &http.Transport{
		Proxy:              nil, // the check of the address would see the proxy's
		DialContext:        dial,
		TLSClientConfig:    &tls.Config{MinVersion: tls.VersionTLS12},
		ForceAttemptHTTP2:  true,
		DisableCompression: true,
		// Every request looks its host up and has the address checked.
		DisableKeepAlives:      true,
		MaxResponseHeaderBytes: 256 << 10,
	}
	return d, nil
}

func newDialer() *net.Dialer {
	return &net.Dialer{Timeout: 30 * time.Second, ControlContext: checkAddress}
}

// refusal is an error whose text is made for the bot: it never holds the path
// or the query of an address, nor anything that a server said.
type refusal struct{ err error }

func (r *refusal) Error() string { return r.err.Error() }
func (r *refusal) Unwrap() error { return r.err }

func refuse(format string, args ...any) error { return &refusal{fmt.Errorf(format, args...)} }

var (
	errClosedAddress = errors.New("address not allowed")
	errStalled       = errors.New("stalled")
	errTimeout       = errors.New("timeout")
)

// fetched is what came of a request.
type fetched struct {
	size   int64
	sha256 string
}

// fetch gets the file at raw and writes it to what sink returns, which is only
// asked once the server has answered with a file of an acceptable size.
func (d *Downloader) fetch(ctx context.Context, raw string, limit int64, sink func() (io.Writer, error)) (fetched, error) {
	u, err := d.parseURL(raw)
	if err != nil {
		return fetched{}, err
	}
	ctx, cancelTimeout := context.WithTimeoutCause(ctx, d.opts.Timeout, errTimeout)
	defer cancelTimeout()
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	stall := time.AfterFunc(d.stall, func() { cancel(errStalled) })
	defer stall.Stop()
	alive := func() { stall.Reset(d.stall) }

	res, err := d.follow(ctx, u, alive)
	if err != nil {
		return fetched{}, d.explain(ctx, err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fetched{}, refuse("the server answered with status %d", res.StatusCode)
	}
	for _, v := range res.Header.Values("Content-Encoding") {
		if v = strings.TrimSpace(v); v != "" && !strings.EqualFold(v, "identity") {
			return fetched{}, refuse("the server sent the file in a compressed form that was not asked for")
		}
	}
	if res.ContentLength > limit {
		return fetched{}, tooLarge(limit)
	}
	w, err := sink()
	if err != nil {
		return fetched{}, err
	}
	f, err := receive(w, res.Body, res.ContentLength, limit, alive)
	if err == nil && ctx.Err() != nil {
		// Given up, but the server ended its answer properly when it saw that: what
		// is there is not the whole file.
		f, err = fetched{}, ctx.Err()
	}
	return f, d.explain(ctx, err)
}

// follow requests u and follows redirects. Without a client of net/http there
// are no cookies and no Referer, and no error quotes the address.
func (d *Downloader) follow(ctx context.Context, u *url.URL, alive func()) (*http.Response, error) {
	for n := 0; ; n++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
		if err != nil {
			return nil, refuse("the address cannot be read")
		}
		req.Header.Set("Accept-Encoding", "identity")
		req.Header.Set("User-Agent", "mcportal/"+d.opts.Version)
		res, err := d.transport.RoundTrip(req)
		if err != nil {
			return nil, err
		}
		alive()
		switch res.StatusCode {
		case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
		default:
			return res, nil
		}
		_ = res.Body.Close() // not read: it is of no use
		if n == maxRedirects {
			return nil, refuse("more than %d redirects", maxRedirects)
		}
		if u, err = d.redirectURL(u, res.Header.Get("Location")); err != nil {
			return nil, err
		}
	}
}

func tooLarge(limit int64) error { return refuse("the file is larger than %d bytes", limit) }

// writeError is an error of the file, not of the connection.
type writeError struct{ err error }

func (e *writeError) Error() string { return e.err.Error() }
func (e *writeError) Unwrap() error { return e.err }

// receive copies body to w. length is what the server announced, or -1.
func receive(w io.Writer, body io.Reader, length, limit int64, alive func()) (fetched, error) {
	sum := sha256.New()
	buf := make([]byte, 128<<10)
	var size int64
	for {
		n, err := body.Read(buf)
		if n > 0 {
			alive()
			if size += int64(n); size > limit {
				return fetched{}, tooLarge(limit)
			}
			sum.Write(buf[:n])
			if _, werr := w.Write(buf[:n]); werr != nil {
				return fetched{}, &writeError{werr}
			}
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fetched{}, err
		}
	}
	if length >= 0 && size != length {
		return fetched{}, io.ErrUnexpectedEOF
	}
	return fetched{size, hex.EncodeToString(sum.Sum(nil))}, nil
}

// explain turns the errors of a request into texts for the bot. Those of
// net/http can hold an address, a header or an IP, so none is passed on.
func (d *Downloader) explain(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	var ref *refusal
	var wr *writeError
	var dns *net.DNSError
	var cert *tls.CertificateVerificationError
	cause := context.Cause(ctx)
	switch {
	case errors.As(err, &ref):
		return ref
	case errors.As(err, &wr):
		return fileError(wr.err)
	case errors.Is(cause, errStalled):
		return refuse("no data for %s, so the download was given up", d.stall)
	case errors.Is(cause, errTimeout):
		return refuse("the download took longer than %s", d.opts.Timeout)
	case cause != nil:
		return refuse("the download was cancelled")
	case errors.Is(err, errClosedAddress):
		return refuse("the host has an address that is not on the public internet, which is not allowed")
	case errors.As(err, &dns):
		return refuse("the name of the host could not be resolved")
	case errors.As(err, &cert):
		return refuse("the certificate of the host was not accepted")
	case errors.Is(err, io.ErrUnexpectedEOF):
		return refuse("the connection ended before the file was complete")
	}
	return refuse("the connection to the host failed")
}

// fileError is the text for the bot about an error of the file system.
func fileError(err error) error {
	var errno syscall.Errno
	switch {
	case errors.Is(err, syscall.ENOSPC), errors.Is(err, syscall.EDQUOT):
		return refuse("the disk is full")
	case errors.Is(err, fs.ErrPermission):
		return refuse("no permission to write to the directory of dest_path")
	case errors.As(err, &errno):
		return refuse("the file could not be written: %s", errno.Error())
	}
	return refuse("the file could not be written")
}
