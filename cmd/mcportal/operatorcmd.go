package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"golang.org/x/term"

	"github.com/WackEarl/mcportal/internal/auth"
	"github.com/WackEarl/mcportal/internal/config"
	"github.com/WackEarl/mcportal/internal/store"
)

// lineReader reads answers from stdin; on a terminal without echo.
type lineReader struct {
	in  io.Reader
	sc  *bufio.Scanner
	out io.Writer
}

func newLineReader(in io.Reader, out io.Writer) *lineReader {
	return &lineReader{in: in, sc: bufio.NewScanner(in), out: out}
}

func (l *lineReader) read(prompt string, secret bool) (string, error) {
	if f, ok := l.in.(*os.File); ok && term.IsTerminal(int(f.Fd())) {
		fmt.Fprint(l.out, prompt)
		if secret {
			b, err := term.ReadPassword(int(f.Fd()))
			fmt.Fprintln(l.out)
			return string(b), err
		}
	}
	if !l.sc.Scan() {
		if err := l.sc.Err(); err != nil {
			return "", err
		}
		return "", io.ErrUnexpectedEOF
	}
	return strings.TrimRight(l.sc.Text(), "\r"), nil
}

// passwdCmd sets the operator password of the password page. It reads the
// password twice from stdin (on a terminal without echo). All sessions end.
func passwdCmd(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer, getenv func(string) string) int {
	if len(args) != 0 {
		fmt.Fprintln(stderr, "usage: mcportal passwd   (reads the new password twice from stdin)")
		return 2
	}
	lr := newLineReader(stdin, stderr)
	pw, err := lr.read("New password: ", true)
	if err != nil {
		fmt.Fprintln(stderr, "reading the password:", err)
		return 1
	}
	again, err := lr.read("Repeat it: ", true)
	if err != nil {
		fmt.Fprintln(stderr, "reading the password:", err)
		return 1
	}
	if pw != again {
		fmt.Fprintln(stderr, "the passwords differ; nothing changed")
		return 1
	}
	hash, err := auth.HashPassword(pw)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	env, err := openCLI(ctx, getenv, false)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	defer env.db.Close()
	if err := env.db.SetPassword(ctx, hash, "cli"); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	fmt.Fprintln(stdout, "password set; all sessions of the password page ended")
	return 0
}

const totpUsage = `usage:
  mcportal totp enable    create a TOTP secret, confirm it with a code from stdin
  mcportal totp disable
`

// totpCmd turns TOTP for the password page on or off. All sessions end.
func totpCmd(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer, getenv func(string) string) int {
	if len(args) != 1 || (args[0] != "enable" && args[0] != "disable") {
		fmt.Fprint(stderr, totpUsage)
		return 2
	}
	settings, err := config.LoadSettings(getenv)
	if err != nil {
		fmt.Fprintln(stderr, "settings:", err)
		return 1
	}
	env, err := openCLI(ctx, getenv, false)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	defer env.db.Close()
	if _, err := env.db.GetOperator(ctx); errors.Is(err, store.ErrNotFound) {
		fmt.Fprintln(stderr, `no operator password yet; run "mcportal passwd" first`)
		return 1
	} else if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	if args[0] == "disable" {
		if err := env.db.SetTOTP(ctx, "", 0, "cli"); err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		fmt.Fprintln(stdout, "TOTP disabled; all sessions of the password page ended")
		return 0
	}
	key, err := auth.ParseSecretKey(settings.SecretKey)
	if err != nil {
		fmt.Fprintln(stderr, "TOTP needs MCPORTAL_SECRET_KEY (32 random bytes, e.g. from \"openssl rand -hex 32\"):", err)
		return 1
	}
	secret := auth.NewTOTPSecret()
	fmt.Fprintln(stdout, "Add this to your authenticator app:")
	fmt.Fprintln(stdout, "  secret:", secret)
	fmt.Fprintln(stdout, "  uri:   ", auth.TOTPURI(secret, "MCPortal", "operator"))
	code, err := newLineReader(stdin, stderr).read("Code from the app: ", false)
	if err != nil {
		fmt.Fprintln(stderr, "reading the code:", err)
		return 1
	}
	step, ok := auth.CheckTOTP(secret, code, time.Now())
	if !ok {
		fmt.Fprintln(stderr, "wrong code; TOTP stays off")
		return 1
	}
	if err := env.db.SetTOTP(ctx, key.Seal(secret), step, "cli"); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	fmt.Fprintln(stdout, "TOTP enabled; all sessions of the password page ended")
	return 0
}
