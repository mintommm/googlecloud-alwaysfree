package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"cloud.google.com/go/logging"
)

const CloudLoggingLogID = "minecraft-controller"

type cloudLogSink interface {
	Log(logging.Entry)
}

type teeSlogHandler struct {
	stdout slog.Handler
	sink   cloudLogSink
	level  slog.Level
	attrs  []slog.Attr
	groups []string
}

func newTeeSlogHandler(out io.Writer, sink cloudLogSink, level slog.Level) *teeSlogHandler {
	return &teeSlogHandler{
		stdout: slog.NewTextHandler(out, &slog.HandlerOptions{Level: level}),
		sink:   sink,
		level:  level,
	}
}

func (h *teeSlogHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return level >= h.level || h.stdout.Enabled(ctx, level)
}

func (h *teeSlogHandler) Handle(ctx context.Context, r slog.Record) error {
	stdoutErr := h.stdout.Handle(ctx, r)
	if h.sink == nil || r.Level < h.level {
		return stdoutErr
	}

	payload := map[string]any{
		"message": r.Message,
	}
	target := payload
	for _, g := range h.groups {
		next := make(map[string]any)
		target[g] = next
		target = next
	}
	for _, a := range h.attrs {
		addAttrToMap(target, a)
	}
	r.Attrs(func(a slog.Attr) bool {
		addAttrToMap(target, a)
		return true
	})

	h.sink.Log(logging.Entry{
		Timestamp: r.Time,
		Severity:  slogLevelToCloudSeverity(r.Level),
		Payload:   payload,
	})

	return stdoutErr
}

func (h *teeSlogHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	merged := slices.Clone(h.attrs)
	merged = append(merged, attrs...)
	return &teeSlogHandler{
		stdout: h.stdout.WithAttrs(attrs),
		sink:   h.sink,
		level:  h.level,
		attrs:  merged,
		groups: slices.Clone(h.groups),
	}
}

func (h *teeSlogHandler) WithGroup(name string) slog.Handler {
	if name == "" {
		return h
	}
	groups := slices.Clone(h.groups)
	groups = append(groups, name)
	return &teeSlogHandler{
		stdout: h.stdout.WithGroup(name),
		sink:   h.sink,
		level:  h.level,
		attrs:  slices.Clone(h.attrs),
		groups: groups,
	}
}

func addAttrToMap(dst map[string]any, a slog.Attr) {
	a.Value = a.Value.Resolve()
	if a.Equal(slog.Attr{}) {
		return
	}
	switch a.Value.Kind() {
	case slog.KindGroup:
		attrs := a.Value.Group()
		if len(attrs) == 0 {
			return
		}
		if a.Key == "" {
			for _, sub := range attrs {
				addAttrToMap(dst, sub)
			}
			return
		}
		nested := make(map[string]any, len(attrs))
		for _, sub := range attrs {
			addAttrToMap(nested, sub)
		}
		dst[a.Key] = nested
	case slog.KindAny:
		v := a.Value.Any()
		if err, ok := v.(error); ok {
			dst[a.Key] = err.Error()
		} else {
			dst[a.Key] = v
		}
	case slog.KindDuration:
		dst[a.Key] = a.Value.Duration().String()
	case slog.KindTime:
		dst[a.Key] = a.Value.Time().Format(time.RFC3339Nano)
	default:
		dst[a.Key] = a.Value.Any()
	}
}

func slogLevelToCloudSeverity(l slog.Level) logging.Severity {
	switch {
	case l >= slog.LevelError:
		return logging.Error
	case l >= slog.LevelWarn:
		return logging.Warning
	case l >= slog.LevelInfo:
		return logging.Info
	default:
		return logging.Debug
	}
}

func componentLogger(component string) *slog.Logger {
	return slog.Default().With("component", component)
}

// initLogger configures slog to write structured text to stdout (journald) and
// asynchronously ship JSON entries to Cloud Logging. On client initialization
// failure it fails open to stdout-only so the bot keeps running.
func initLogger(ctx context.Context, projectID string) func() {
	level := slog.LevelInfo
	if strings.EqualFold(strings.TrimSpace(os.Getenv("LOG_LEVEL")), "debug") {
		level = slog.LevelDebug
	}

	if projectID == "" {
		slog.SetDefault(slog.New(newTeeSlogHandler(os.Stdout, nil, level)))
		return func() {}
	}

	initCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	client, err := logging.NewClient(initCtx, projectID)
	if err != nil {
		slog.SetDefault(slog.New(newTeeSlogHandler(os.Stdout, nil, level)))
		componentLogger("logger").Warn("cloud logging client init failed; falling back to stdout only", "project", projectID, "err", err)
		return func() {}
	}

	client.OnError = func(err error) {
		fmt.Fprintf(os.Stderr, "cloud logging async error: %v\n", err)
	}
	sink := client.Logger(CloudLoggingLogID)
	slog.SetDefault(slog.New(newTeeSlogHandler(os.Stdout, sink, level)))
	componentLogger("logger").Info("cloud logging initialized", "project", projectID, "log_id", CloudLoggingLogID)

	var closeOnce sync.Once
	return func() {
		closeOnce.Do(func() {
			if err := client.Close(); err != nil {
				fmt.Fprintf(os.Stderr, "cloud logging close error: %v\n", err)
			}
		})
	}
}
