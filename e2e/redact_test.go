package e2e

import (
	"archive/zip"
	"bytes"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

// A Playwright trace records everything the browser sent and saw, so it holds
// the passwords that the test typed, a one-time code and the session cookies.
// The values are random per run and the stack is gone when the job ends, but the
// repository is public and so is the artifact. A trace is therefore only kept
// for a failed test (newPage), and the secrets of the run are blanked in it.

const redacted = "[redacted]"

var (
	codesMu     sync.Mutex
	issuedCodes []string
)

// rememberCode notes a one-time code that a test computed, so that it can be
// blanked in a trace.
func rememberCode(code string) {
	codesMu.Lock()
	defer codesMu.Unlock()
	issuedCodes = append(issuedCodes, code)
}

// secretValues lists what must not stay in a trace: the content of every file
// in the secrets directory (passwords, tokens, keys, the second-factor secret)
// and the one-time codes the tests computed.
func secretValues() []string {
	var out []string
	if entries, err := os.ReadDir(stack.secrets); err == nil {
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			if b, err := os.ReadFile(filepath.Join(stack.secrets, e.Name())); err == nil {
				out = append(out, strings.TrimSpace(string(b)))
			}
		}
	}
	codesMu.Lock()
	defer codesMu.Unlock()
	return append(out, issuedCodes...)
}

// binaryResource is a part of a trace that is an image: no text to blank.
func binaryResource(name string) bool {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".jpeg", ".jpg", ".png", ".webp", ".gif":
		return true
	}
	return false
}

// redactTrace rewrites the trace zip at path with every value replaced by
// "[redacted]" in all its text parts (the action log, the network log, the
// DOM snapshots and the recorded bodies). Values shorter than six characters
// are ignored, and a value is also blanked in its URL-escaped form.
func redactTrace(path string, values []string) error {
	var pairs []string
	seen := map[string]bool{}
	for _, v := range values {
		for _, form := range []string{v, url.QueryEscape(v), url.PathEscape(v)} {
			if len(form) >= 6 && !seen[form] {
				seen[form] = true
				pairs = append(pairs, form)
			}
		}
	}
	// Longest first: a value that contains another is blanked as a whole.
	slices.SortFunc(pairs, func(a, b string) int { return len(b) - len(a) })

	in, err := zip.OpenReader(path)
	if err != nil {
		return err
	}
	defer in.Close()
	var out bytes.Buffer
	w := zip.NewWriter(&out)
	for _, f := range in.File {
		body, err := readZipFile(f)
		if err != nil {
			return err
		}
		if !binaryResource(f.Name) {
			for _, p := range pairs {
				body = bytes.ReplaceAll(body, []byte(p), []byte(redacted))
			}
		}
		hdr := &zip.FileHeader{Name: f.Name, Method: zip.Deflate, Modified: f.Modified}
		fw, err := w.CreateHeader(hdr)
		if err != nil {
			return err
		}
		if _, err := fw.Write(body); err != nil {
			return err
		}
	}
	if err := w.Close(); err != nil {
		return err
	}
	if err := in.Close(); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, out.Bytes(), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func readZipFile(f *zip.File) ([]byte, error) {
	rc, err := f.Open()
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	return io.ReadAll(rc)
}

func TestRedactTrace(t *testing.T) {
	password, cookie, code := "e2e-0123456789abcdef0123456789abcdef", "s%3Aabc.def/ghi", "482913"
	parts := map[string]string{
		"trace.trace":     `{"type":"before","method":"fill","params":{"selector":"input[name=password]","value":"` + password + `"}}` + "\n" + `{"type":"before","params":{"value":"` + code + `"}}`,
		"trace.network":   `{"request":{"headers":[{"name":"Cookie","value":"sid=` + cookie + `"}],"url":"http://x/?c=` + url.QueryEscape(cookie) + `"}}`,
		"resources/a.txt": "nothing to hide here: 4829 13",
		"resources/b.png": "\x89PNG" + password,
	}
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, body := range parts {
		fw, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = fw.Write([]byte(body))
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "trace.zip")
	if err := os.WriteFile(file, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := redactTrace(file, []string{password, cookie, code, "short", ""}); err != nil {
		t.Fatal(err)
	}

	r, err := zip.OpenReader(file)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if len(r.File) != len(parts) {
		t.Fatalf("%d parts after the redaction, want %d", len(r.File), len(parts))
	}
	for _, f := range r.File {
		body, err := readZipFile(f)
		if err != nil {
			t.Fatal(err)
		}
		text := string(body)
		if f.Name == "resources/b.png" {
			continue // an image is left alone
		}
		for _, secret := range []string{password, cookie, url.QueryEscape(cookie), code} {
			if strings.Contains(text, secret) {
				t.Errorf("%s still holds %q: %s", f.Name, secret, text)
			}
		}
		switch f.Name {
		case "trace.trace":
			if strings.Count(text, redacted) != 2 || !strings.Contains(text, `"method":"fill"`) {
				t.Errorf("trace.trace after the redaction: %s", text)
			}
		case "resources/a.txt":
			if text != parts[f.Name] {
				t.Errorf("a part without secrets changed: %q", text)
			}
		}
	}
}
