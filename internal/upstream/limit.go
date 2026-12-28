package upstream

import (
	"bytes"
	"errors"
	"fmt"
	"io"
)

// ErrResultTooLarge means that a stdio or docker server sent an answer longer than
// Options.MaxResultBytes. It comes with ErrTransport, because the session ends.
var ErrResultTooLarge = errors.New("upstream answer too large")

// ResultTooLargeError is ErrResultTooLarge with the limit that was passed. It
// holds nothing of the answer.
type ResultTooLargeError struct{ Limit int64 }

func (e *ResultTooLargeError) Error() string {
	return fmt.Sprintf("%s: more than %d bytes", ErrResultTooLarge, e.Limit)
}

// Unwrap makes errors.Is find ErrResultTooLarge.
func (e *ResultTooLargeError) Unwrap() error { return ErrResultTooLarge }

// lineLimitReader reads the output of a server, one message per line, and
// fails once a line is longer than limit. The SDK has a limit of its own, but
// its error cannot be told from any other broken connection.
type lineLimitReader struct {
	r     io.ReadCloser
	limit int64
	line  int64 // bytes since the last newline
	err   error // set once a line was too long
}

func (l *lineLimitReader) Read(p []byte) (int, error) {
	if l.err != nil {
		return 0, l.err
	}
	n, err := l.r.Read(p)
	for i := 0; i < n; {
		nl := bytes.IndexByte(p[i:n], '\n')
		end := n
		if nl >= 0 {
			end = i + nl
		}
		if int64(end-i) > l.limit-l.line {
			l.err = &ResultTooLargeError{Limit: l.limit}
			// What fits is passed on: it may end earlier messages.
			return i + int(l.limit-l.line), l.err
		}
		if nl < 0 {
			l.line += int64(end - i)
			break
		}
		l.line, i = 0, end+1
	}
	return n, err
}

func (l *lineLimitReader) Close() error { return l.r.Close() }
