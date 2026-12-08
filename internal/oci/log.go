package oci

import (
	"context"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"

	"github.com/sirupsen/logrus"
)

// Distribution logs through the global logrus logger; its own logger
// package is internal, so the global one is the only knob. bridgeLogs sends
// its warnings and errors to the service's logger and drops the rest (one
// info line per request).
var (
	bridgeOnce sync.Once
	bridgeTo   atomic.Pointer[slog.Logger]
)

func bridgeLogs(log *slog.Logger) {
	bridgeTo.Store(log)
	bridgeOnce.Do(func() {
		std := logrus.StandardLogger()
		std.SetOutput(io.Discard)
		std.SetLevel(logrus.WarnLevel)
		std.AddHook(slogHook{})
	})
}

type slogHook struct{}

func (slogHook) Levels() []logrus.Level {
	return []logrus.Level{logrus.PanicLevel, logrus.FatalLevel, logrus.ErrorLevel, logrus.WarnLevel}
}

func (slogHook) Fire(e *logrus.Entry) error {
	log := bridgeTo.Load()
	if log == nil {
		return nil
	}
	level := slog.LevelWarn
	if e.Level <= logrus.ErrorLevel {
		level = slog.LevelError
	}
	// Distribution logs every answer that is not a success as an error,
	// also a 404 on a blob HEAD, which every push makes. Only its 5xx are
	// errors of the service.
	if e.Message == "response completed with error" {
		status, _ := e.Data["http.response.status"].(int)
		if status < 500 {
			return nil
		}
	}
	attrs := make([]any, 0, 2*len(e.Data))
	for _, k := range []string{"err.code", "err.message", "err.detail", "http.request.method", "http.request.uri", "http.response.status", "vars.name", "error"} {
		if v, ok := e.Data[k]; ok {
			attrs = append(attrs, k, v)
		}
	}
	log.Log(context.Background(), level, "distribution: "+e.Message, attrs...)
	return nil
}
