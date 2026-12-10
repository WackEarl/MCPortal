package config

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"time"

	"github.com/WackEarl/mcportal/internal/clock"
)

// PollInterval is how often the config file is checked for changes.
const PollInterval = 2 * time.Second

// Load reads and parses the file at path.
func Load(ctx context.Context, path string, lookup LookupFunc) (*Config, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}
	return Parse(data, lookup)
}

// Watcher polls a config file on size, mtime and content hash. It does not
// use fsnotify, which is unreliable for bind-mounted single files.
type Watcher struct {
	path   string
	lookup LookupFunc
	clock  clock.Clock

	size  int64
	mtime time.Time
	sum   [sha256.Size]byte
}

// NewWatcher returns a watcher whose baseline is the current file content.
func NewWatcher(ctx context.Context, path string, lookup LookupFunc, clk clock.Clock) *Watcher {
	w := &Watcher{path: path, lookup: lookup, clock: clk}
	if ctx.Err() != nil {
		return w
	}
	if fi, err := os.Stat(path); err == nil {
		w.size, w.mtime = fi.Size(), fi.ModTime()
		if data, err := os.ReadFile(path); err == nil {
			w.sum = sha256.Sum256(data)
		}
	}
	return w
}

// Run polls until ctx is done. onChange receives every changed, valid
// config; onError receives load errors (the old config stays active).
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
	if fi.Size() == w.size && fi.ModTime().Equal(w.mtime) {
		return nil, false, nil
	}
	data, err := os.ReadFile(w.path)
	if err != nil {
		return nil, false, fmt.Errorf("read config: %w", err)
	}
	sum := sha256.Sum256(data)
	w.size, w.mtime = fi.Size(), fi.ModTime()
	if bytes.Equal(sum[:], w.sum[:]) {
		return nil, false, nil
	}
	cfg, err := Parse(data, w.lookup)
	if err != nil {
		// Keep the old hash so that the next valid write is detected.
		return nil, false, err
	}
	w.sum = sum
	return cfg, true, nil
}
