// Package logging builds the app's structured logger.
package logging

import (
	"io"
	"log/slog"

	"github.com/wsbkhairulazryy/minochat/internal/platform/config"
)

// New returns JSON logs in production and readable text logs in development.
func New(w io.Writer, cfg config.Config) *slog.Logger {
	opts := &slog.HandlerOptions{Level: cfg.LogLevel}
	if cfg.IsProduction() {
		return slog.New(slog.NewJSONHandler(w, opts))
	}
	return slog.New(slog.NewTextHandler(w, opts))
}
