package hub

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/WackEarl/mcportal/internal/auth"
	"github.com/WackEarl/mcportal/internal/fileref"
	"github.com/WackEarl/mcportal/internal/files"
	"github.com/WackEarl/mcportal/internal/secretscan"
)

// A call with files holds them in memory as base64, several times over, so few
// of them run at a time.
const (
	maxFileCalls       = 2
	maxFileCallsPerBot = 1
	fileCallRetry      = 5 // seconds
)

// fileSlots counts the running calls with files.
type fileSlots struct {
	mu    sync.Mutex
	total int
	bots  map[string]int
}

// take takes a slot for bot; release must be called if ok.
func (s *fileSlots) take(bot string) (release func(), ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.total >= maxFileCalls || s.bots[bot] >= maxFileCallsPerBot {
		return nil, false
	}
	if s.bots == nil {
		s.bots = map[string]int{}
	}
	s.total++
	s.bots[bot]++
	return sync.OnceFunc(func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.total--
		if s.bots[bot]--; s.bots[bot] == 0 {
			delete(s.bots, bot)
		}
	}), true
}

// createUpload hands out a token for one upload.
func (h *Hub) createUpload(ctx context.Context, _ *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	bot, ok := auth.Bot(ctx)
	if !ok {
		return errorResult(errorf(CodeFileError, "uploads are not available without a bot token")), nil
	}
	tk, err := h.opts.Files.NewUpload(bot)
	if err != nil {
		//nolint:nilerr // the refusal is the answer; the store has only this one
		return errorResult(errorf(CodeFileError, "%d uploads of yours are open already; use one of them, or wait until it expires (%d minutes)",
			files.MaxOpenUploads, int(files.TokenTTL/time.Minute))), nil
	}
	return result(struct {
		files.Ticket
		MaxBytes int64 `json:"maxBytes"`
	}{tk, h.opts.Files.MaxFile()})
}

// fileSpan is a reference in the canonical arguments: the bytes from start to
// end, without the quotes.
type fileSpan struct {
	start, end int
	ref        fileref.Ref
}

// findFiles finds the string values of canon (canonical JSON) that are
// references. Keys are not values. ok is false if a string only looks like one.
func findFiles(canon []byte) (spans []fileSpan, ok bool) {
	if !bytes.Contains(canon, []byte(`"`+fileref.Prefix)) {
		return nil, true
	}
	for i := 0; i < len(canon); i++ {
		if canon[i] != '"' {
			continue
		}
		start := i + 1
		for i = start; canon[i] != '"'; i++ {
			if canon[i] == '\\' {
				i++
			}
		}
		// Canonical JSON has no spaces: a key is followed by its colon.
		if i+1 < len(canon) && canon[i+1] == ':' || !bytes.HasPrefix(canon[start:i], []byte(fileref.Prefix)) {
			continue
		}
		ref, valid := fileref.Parse(string(canon[start:i]))
		if !valid {
			return nil, false
		}
		spans = append(spans, fileSpan{start, i, ref})
	}
	return spans, true
}

// stageFiles looks up the files that the arguments name and holds them open
// until the call ends, so that one that expires or makes room meanwhile is
// still there when the call is sent. The arguments keep the references: that is
// what the schema check, the unlock rules, the operator and the approval see;
// stageCall puts the content in. A call with files, in either direction, needs
// one of few slots; it is refused here, before it costs anything.
func (h *Hub) stageFiles(ctx context.Context, c *callCtx) *mcp.CallToolResult {
	if h.opts.Files == nil {
		return nil
	}
	if raw := c.a.FilesAsLinks; len(raw) > 0 {
		if err := json.Unmarshal(raw, &c.links); err != nil {
			return errorResult(errorf(CodeInvalidArguments, "\"filesAsLinks\" must be true or false"))
		}
	}
	spans, ok := findFiles(c.a.Arguments)
	if !ok {
		return errorResult(errorf(CodeInvalidArguments, "the arguments hold a string that starts with %q but is no file reference; use the \"file\" value of an upload unchanged", fileref.Prefix))
	}
	if len(spans) == 0 && !c.links {
		return nil
	}
	// A repeated reference puts the content in every time, so every time counts.
	limit := h.opts.Files.MaxFile()
	left := limit
	for _, s := range spans {
		if s.ref.Size > left {
			return errorResult(errorf(CodeInvalidArguments, "the files in the arguments are larger than %d bytes together (a file that is named twice counts twice)", limit))
		}
		left -= s.ref.Size
	}
	bot, _ := auth.Bot(ctx)
	release, ok := h.fileSlots.take(bot)
	if !ok {
		return errorResult(&toolError{
			code: CodeRateLimited, retryAfter: fileCallRetry,
			msg: fmt.Sprintf("too many calls with files are running (one per bot, %d in all); try again in %d seconds", maxFileCalls, fileCallRetry),
		})
	}
	c.cleanup = append(c.cleanup, release)
	c.spans = spans
	for _, s := range spans {
		if slices.ContainsFunc(c.files, func(f *files.Handle) bool { return f.Ref == s.ref }) {
			continue
		}
		f, err := h.opts.Files.Open(bot, s.ref)
		if err != nil {
			return errorResult(errorf(CodeInvalidArguments, "a file in the arguments is not known: an uploaded file is kept for %d minutes, only the last %d are kept, and only for the bot that uploaded it; upload it again (the same content gives the same reference)",
				int(files.UploadTTL/time.Minute), files.MaxUploads))
		}
		c.files = append(c.files, f)
		c.cleanup = append(c.cleanup, func() { _ = f.Close() })
	}
	return nil
}

// scanFiles looks for secrets in the files of the arguments that are text.
func (c *callCtx) scanFiles() (r secretscan.Result, err error) {
	for i, f := range c.files {
		data, err := readFile(f)
		if err != nil {
			return r, err
		}
		if utf8.Valid(data) {
			r.Add(secretscan.ScanText(fmt.Sprintf("file[%d]", i), string(data)))
		}
	}
	return r, nil
}

var errFileChanged = errors.New("a transferred file is not what was uploaded")

// readFile reads a file and checks that it is still the content that its
// reference names: that is what was scanned and approved.
func readFile(f *files.Handle) ([]byte, error) {
	data := make([]byte, f.Ref.Size)
	if _, err := io.ReadFull(io.NewSectionReader(f, 0, f.Ref.Size), data); err != nil {
		return nil, err
	}
	if sum := sha256.Sum256(data); hex.EncodeToString(sum[:]) != f.Ref.SHA256 {
		return nil, errFileChanged
	}
	return data, nil
}

// withFiles is the arguments with the base64 of the files in the place of their
// references. All other bytes stay as they are.
func (c *callCtx) withFiles() (json.RawMessage, error) {
	if len(c.spans) == 0 {
		return c.a.Arguments, nil
	}
	content := make(map[fileref.Ref][]byte, len(c.files))
	for _, f := range c.files {
		data, err := readFile(f)
		if err != nil {
			return nil, err
		}
		content[f.Ref] = data
	}
	size := len(c.a.Arguments)
	for _, s := range c.spans {
		size += base64.StdEncoding.EncodedLen(int(s.ref.Size)) - (s.end - s.start)
	}
	out := make([]byte, 0, size)
	pos := 0
	for _, s := range c.spans {
		out = append(out, c.a.Arguments[pos:s.start]...)
		out = base64.StdEncoding.AppendEncode(out, content[s.ref])
		pos = s.end
	}
	return append(out, c.a.Arguments[pos:]...), nil
}

// reportFiles writes an event for each file.
func (h *Hub) reportFiles(ctx context.Context, c *callCtx, event string, refs []fileref.Ref) {
	bot, _ := auth.Bot(ctx)
	for _, r := range refs {
		h.opts.Files.Report(ctx, files.Event{Name: event, Bot: bot, Server: c.a.Server, Tool: c.a.Tool, SHA256: r.SHA256, Size: r.Size})
	}
}
