package unlock

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/WackEarl/mcportal/internal/store"
)

// MaxShownArguments is how many characters of a single call's arguments an
// approval service can show: the max_len of the parameter "arguments" of the
// unlock action (docs/approk.md).
const MaxShownArguments = 8192

// ShownInFull reports whether the operator can read the arguments of the
// single-call request r in full on the password page or with the CLI: they
// are kept (up to store.MaxStoredArguments, only while the request is
// pending).
func ShownInFull(r store.UnlockRequest) bool {
	return r.Arguments != "" && r.ArgsSize <= store.MaxStoredArguments
}

// ShownToApprover reports whether an approval service can show the arguments
// of the single-call request r in full: they are shown in full to the
// operator and, with invisible characters written out, fit the parameter.
func ShownToApprover(r store.UnlockRequest) bool {
	return ShownInFull(r) && utf8.RuneCountInString(EscapeInvisible(r.Arguments)) <= MaxShownArguments
}

// EscapeInvisible makes invisible and direction-changing characters of s
// visible as \uXXXX (\UXXXXXXXX beyond U+FFFF), so that text written by a model cannot hide anything
// from the operator who reads it. Spaces and line breaks stay.
func EscapeInvisible(s string) string {
	var out strings.Builder
	for _, r := range s {
		if r != '\n' && (unicode.Is(unicode.Cf, r) || !unicode.IsPrint(r) && r != ' ') {
			if r > 0xFFFF {
				// Four digits would read as the BMP character followed by a digit.
				fmt.Fprintf(&out, "\\U%08x", r)
			} else {
				fmt.Fprintf(&out, "\\u%04x", r)
			}
			continue
		}
		out.WriteRune(r)
	}
	return out.String()
}

// MaxReasonRunes is the longest reason a bot can give with request_unlock, in
// characters.
const MaxReasonRunes = 200

// CleanReason checks the reason a bot gives with request_unlock and returns
// it without leading and trailing white space; an empty or blank reason is
// no reason. The text comes from a model and is not trusted: it must be valid
// UTF-8, at most MaxReasonRunes characters and one line without control
// characters. Where it is shown it is escaped (see EscapeInvisible for the
// invisible characters that are allowed here) and marked as written by the
// bot. The error is ErrNotAllowed and never contains the text.
func CleanReason(s string) (string, error) {
	s = strings.TrimSpace(s)
	switch {
	case s == "":
		return "", nil
	case !utf8.ValidString(s):
		return "", fmt.Errorf("%w: \"reason\" must be valid UTF-8 text", ErrNotAllowed)
	case utf8.RuneCountInString(s) > MaxReasonRunes:
		return "", fmt.Errorf("%w: \"reason\" is longer than %d characters; say it in a short sentence", ErrNotAllowed, MaxReasonRunes)
	case strings.ContainsFunc(s, unicode.IsControl):
		return "", fmt.Errorf("%w: \"reason\" must be one line of text without control characters", ErrNotAllowed)
	}
	return s, nil
}

// QuoteForDisplay prepares text written by a model for a place where it sits
// between double quotes (the reason in approk): backslash and double quote
// are written as \\ and \", so that the text cannot end the quotation and
// pass off what follows as part of the message, and invisible characters are
// written out like EscapeInvisible does. A typed backslash and an escape
// written by EscapeInvisible stay apart (\\u202e against \u202e).
func QuoteForDisplay(s string) string {
	return EscapeInvisible(strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s))
}
