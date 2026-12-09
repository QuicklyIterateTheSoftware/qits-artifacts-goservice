package main

import (
	"io"
	"log/slog"

	"qits.wohlben.eu/qits-integrations-golib/telemetry"
)

// newLogger is the service's logger. With a telemetry endpoint every record
// goes there, and warnings and errors also go to stderr, so `docker logs`
// shows what went wrong. Without an endpoint every record goes to stderr.
func newLogger(name string, exporting bool, stderr io.Writer) *slog.Logger {
	if !exporting {
		return slog.New(slog.NewTextHandler(stderr, nil)).With("logger", name)
	}
	local := slog.NewTextHandler(stderr, &slog.HandlerOptions{Level: slog.LevelWarn})
	return slog.New(slog.NewMultiHandler(telemetry.Logger(name).Handler(), local.WithAttrs([]slog.Attr{slog.String("logger", name)})))
}
