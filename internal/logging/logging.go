// Package logging configures structured diagnostics for UCS commands.
package logging

import (
	"io"
	"log/slog"
)

// New creates a component logger. Commands pass stderr so stdout can carry YAML.
// A nil output discards every event.
func New(output io.Writer, component string, level slog.Level) *slog.Logger {
	if output == nil {
		output = io.Discard
	}

	handler := slog.NewJSONHandler(output, &slog.HandlerOptions{Level: level})

	return slog.New(handler).With("component", component)
}
