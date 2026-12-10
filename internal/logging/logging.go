// Package logging builds the JSON slog logger.
package logging

import (
	"io"
	"log/slog"
)

// New returns a JSON logger at level.
func New(w io.Writer, level slog.Leveler) *slog.Logger {
	return slog.New(slog.NewJSONHandler(w, &slog.HandlerOptions{Level: level}))
}
