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
// from the operator who reads it. Spaces and line breaks stay. Besides the
// format and unprintable characters these are variation selectors, fillers and
// other characters that show nothing, and combining marks that can hide (UTS
// #39, section 5.4): without a base, the same one twice in a row, or from the
// fifth in a row on.
func EscapeInvisible(s string) string {
	var out strings.Builder
	base := false // a combining mark has something to sit on
	var prev rune
	marks := 0 // combining marks in a row
	for _, r := range s {
		hide := invisible(r)
		mark := unicode.In(r, unicode.Mn, unicode.Me)
		if mark && !hide {
			marks++
			hide = !base || r == prev || marks > maxMarks
		}
		if hide {
			if r > 0xFFFF {
				// Four digits would read as the BMP character followed by a digit.
				fmt.Fprintf(&out, "\\U%08x", r)
			} else {
				fmt.Fprintf(&out, "\\u%04x", r)
			}
			// A written out character is no base for the next mark.
			base, prev, marks = false, 0, 0
			continue
		}
		if !mark {
			base = unicode.IsLetter(r) || unicode.IsNumber(r) || unicode.Is(unicode.Mc, r)
			marks = 0
		}
		prev = r
		out.WriteRune(r)
	}
	return out.String()
}

// maxMarks is the longest run of combining marks that is left as it is:
// ordinary Burmese needs three.
const maxMarks = 4

// invisible reports whether r shows nothing or changes how its neighbours are
// shown, wherever it stands.
func invisible(r rune) bool {
	switch r {
	case '\n', ' ':
		return false
	case 0x2800, 0x16FE4, 0x1D159: // blanks that print
		return true
	}
	return !unicode.IsPrint(r) || unicode.In(r, unicode.Cf, unicode.Variation_Selector, unicode.Other_Default_Ignorable_Code_Point)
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
