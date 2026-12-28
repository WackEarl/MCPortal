package packages

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/WackEarl/mcportal/internal/harden"
)

// Cmd is one command of an installer (npm or uv).
type Cmd struct {
	Dir   string
	Name  string
	Args  []string
	Env   []string
	Stdin string
	// KeepUID runs the command with MCPortal's own UID and only the children's
	// GID.
	KeepUID bool
}

// Runner runs the installer commands. It returns the tail of their output,
// also on failure.
type Runner interface {
	Run(ctx context.Context, c Cmd) (output string, err error)
}

// noDump makes MCPortal non-dumpable before the first command runs, once.
var noDump = sync.OnceValue(harden.NoDump)

// outputLimit bounds the kept output of a command.
const outputLimit = 8 << 10

// execRunner runs commands in their own process group, under the children's
// UID/GID when set: the installers run third-party code (install scripts), so
// they get no more rights than the servers themselves.
type execRunner struct {
	uid, gid *uint32
}

// credential returns the ids for a command, nil without a child user.
func (r execRunner) credential(c Cmd) *syscall.Credential {
	if r.uid == nil || r.gid == nil {
		return nil
	}
	uid := *r.uid
	if c.KeepUID {
		uid = self()
	}
	return &syscall.Credential{Uid: uid, Gid: *r.gid, Groups: []uint32{}}
}

func (r execRunner) Run(ctx context.Context, c Cmd) (string, error) {
	// Installers run third-party code: without the hardening nothing starts.
	if err := noDump(); err != nil {
		return "", fmt.Errorf("harden process before running %s: %w", c.Name, err)
	}
	cmd := exec.CommandContext(ctx, c.Name, c.Args...) //nolint:gosec // G204: fixed installer commands; the arguments are validated package names and versions
	cmd.Dir = c.Dir
	cmd.Env = c.Env
	if c.Stdin != "" {
		cmd.Stdin = strings.NewReader(c.Stdin)
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Credential: r.credential(c)}
	// On cancellation the whole group dies: npm starts shells and scripts.
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return nil
		}
		return err
	}
	cmd.WaitDelay = 5 * time.Second
	tail := &tailBuffer{limit: outputLimit}
	cmd.Stdout, cmd.Stderr = tail, tail
	if err := cmd.Run(); err != nil {
		return tail.String(), fmt.Errorf("%s: %w", c.Name, err)
	}
	return tail.String(), nil
}

// tailBuffer keeps the last limit bytes written to it.
type tailBuffer struct {
	mu    sync.Mutex
	limit int
	buf   bytes.Buffer
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf.Write(p)
	if over := t.buf.Len() - t.limit; over > 0 {
		t.buf.Next(over)
	}
	return len(p), nil
}

func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return strings.ToValidUTF8(strings.TrimSpace(t.buf.String()), "")
}
