package config

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"slices"
	"time"

	"github.com/WackEarl/mcportal/internal/clock"
)

// PollInterval is how often the config file is checked for changes.
const PollInterval = 2 * time.Second

// Load reads and parses the file at path.
func Load(ctx context.Context, path string, lookup LookupFunc, opts ...Option) (*Config, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}
	return Parse(data, lookup, protectConfig(path, opts)...)
}

// Watcher polls a config file on size, mtime and content hash, and the secret
// files that its ${file:...} references name on the hash of their value. It
// does not use fsnotify, which is unreliable for bind-mounted single files
// (and for the symbolic links that container secrets are made of).
type Watcher struct {
	path    string
	lookup  LookupFunc
	clock   clock.Clock
	opts    []Option
	secrets *secretOptions

	size  int64
	mtime time.Time
	sum   [sha256.Size]byte
	// files is the state of the secret files of the config that is active;
	// last is the state at the last time they were parsed, successfully or
	// not (what is not parsed again, so that a broken config is not reported
	// at every poll).
	files, last []SecretFile
	// extra returns the secret files that are not named in the config but by what
	// the config is used for (the instances of servers with bot variables), in the
	// state they were read in; nil without.
	extra func() []SecretFile
	// tried is the state of the extra files, by path, at the last parse that
	// failed; empty after one that succeeded.
	tried map[string]SecretFile
}

// SetExtraFiles makes the watcher reload when one of the files that f returns
// differs from the state f reports for it. Call it before Run.
func (w *Watcher) SetExtraFiles(f func() []SecretFile) { w.extra = f }

// NewWatcher returns a watcher for path. Its baseline is set by Load, which
// must be called once before Run. The options are those of Parse.
func NewWatcher(path string, lookup LookupFunc, clk clock.Clock, opts ...Option) *Watcher {
	return &Watcher{path: path, lookup: lookup, clock: clk, opts: opts, secrets: newSecretOptions(opts)}
}

// Load reads and parses the file and makes exactly the content it parsed
// the baseline of the watcher. A change written after the read is reported
// by Run; none can fall between loading and watching.
func (w *Watcher) Load(ctx context.Context) (*Config, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// Stat before the read: if the file changes in between, the newer
	// content is loaded and the next check only finds an equal hash.
	fi, err := os.Stat(w.path)
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}
	data, err := os.ReadFile(w.path)
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}
	cfg, err := Parse(data, w.lookup, protectConfig(w.path, w.opts)...)
	if err != nil {
		return nil, err
	}
	w.size, w.mtime, w.sum = fi.Size(), fi.ModTime(), sha256.Sum256(data)
	w.files, w.last = cfg.SecretFiles, cfg.SecretFiles
	return cfg, nil
}

// Run polls until ctx is done. onChange receives every changed, valid
// config (a config file that changed, or a secret file that one of its
// ${file:...} references names: the new config has the new values); onError receives load errors (the old config stays active).
// Run returns ctx.Err().
func (w *Watcher) Run(ctx context.Context, onChange func(context.Context, *Config), onError func(context.Context, error)) error {
	t := w.clock.NewTimer(PollInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C():
		}
		cfg, changed, err := w.check(ctx)
		switch {
		case err != nil:
			onError(ctx, err)
		case changed:
			onChange(ctx, cfg)
		}
		t.Reset(PollInterval)
	}
}

func (w *Watcher) check(ctx context.Context) (*Config, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	fi, err := os.Stat(w.path)
	if err != nil {
		return nil, false, fmt.Errorf("stat config: %w", err)
	}
	// The secret files are read at every poll, not only when their size or
	// time changed: a token is rotated by a file of the same length, and a
	// copy that keeps the time (cp -p, rsync -t) changes neither. They are
	// at most 64 KiB each.
	// pending: a file differs from what the active config was made with;
	// fresh: and it was not tried yet.
	now, pending := probeSecrets(w.secrets, w.files)
	fresh := pending && !slices.EqualFunc(now, w.last, SecretFile.equal)
	// A file of an instance that changed: parse again, so that the reload that
	// follows resolves the instances again and records the new state. While the
	// config cannot be parsed there is no reload and the file stays pending; it
	// is only tried again in a state that was not tried yet.
	var extraNow []SecretFile
	if w.extra != nil {
		want := w.extra()
		extraNow, _ = probeSecrets(w.secrets, want)
		for i, f := range extraNow {
			if f.equal(want[i]) {
				continue
			}
			pending = true
			if last, ok := w.tried[f.Path]; !ok || !f.equal(last) {
				fresh = true
			}
		}
	}
	if fi.Size() == w.size && fi.ModTime().Equal(w.mtime) && !fresh {
		return nil, false, nil
	}
	data, err := os.ReadFile(w.path)
	if err != nil {
		return nil, false, fmt.Errorf("read config: %w", err)
	}
	sum := sha256.Sum256(data)
	w.size, w.mtime = fi.Size(), fi.ModTime()
	if bytes.Equal(sum[:], w.sum[:]) && !pending {
		return nil, false, nil
	}
	cfg, err := Parse(data, w.lookup, protectConfig(w.path, w.opts)...)
	if err != nil {
		// Keep the old hash so that the next valid write is detected, and
		// the old files: they are what the active config was made with.
		w.last = now
		w.tried = make(map[string]SecretFile, len(extraNow))
		for _, f := range extraNow {
			w.tried[f.Path] = f
		}
		return nil, false, err
	}
	w.sum = sum
	w.files, w.last, w.tried = cfg.SecretFiles, cfg.SecretFiles, nil
	return cfg, true, nil
}
