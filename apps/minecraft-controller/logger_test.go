package main

import (
	"bytes"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"cloud.google.com/go/logging"
)

type mockCloudLogSink struct {
	entries []logging.Entry
}

func (m *mockCloudLogSink) Log(e logging.Entry) {
	m.entries = append(m.entries, e)
}

func TestSlogLevelToCloudSeverity(t *testing.T) {
	tests := []struct {
		level slog.Level
		want  logging.Severity
	}{
		{slog.LevelDebug, logging.Debug},
		{slog.LevelInfo, logging.Info},
		{slog.LevelWarn, logging.Warning},
		{slog.LevelError, logging.Error},
		{slog.LevelError + 4, logging.Error},
	}

	for _, tt := range tests {
		if got := slogLevelToCloudSeverity(tt.level); got != tt.want {
			t.Errorf("slogLevelToCloudSeverity(%v) = %v, want %v", tt.level, got, tt.want)
		}
	}
}

func TestTeeSlogHandler(t *testing.T) {
	var buf bytes.Buffer
	sink := &mockCloudLogSink{}
	handler := newTeeSlogHandler(&buf, sink, slog.LevelInfo)
	logger := slog.New(handler).With("component", "gitops").WithGroup("rule")

	logger.Error("failed to apply rules", "world", "kiseki", "err", errors.New("connection refused"))

	out := buf.String()
	for _, want := range []string{"level=ERROR", `msg="failed to apply rules"`, "component=gitops", "rule.world=kiseki", `rule.err="connection refused"`} {
		if !strings.Contains(out, want) {
			t.Errorf("stdout log missing %q:\n%s", want, out)
		}
	}

	if len(sink.entries) != 1 {
		t.Fatalf("got %d cloud log entries, want 1", len(sink.entries))
	}
	entry := sink.entries[0]
	if entry.Severity != logging.Error {
		t.Errorf("severity = %v, want %v", entry.Severity, logging.Error)
	}
	payload, ok := entry.Payload.(map[string]any)
	if !ok {
		t.Fatalf("payload type = %T, want map[string]any", entry.Payload)
	}
	if payload["message"] != "failed to apply rules" {
		t.Errorf("payload[message] = %v, want %q", payload["message"], "failed to apply rules")
	}
	ruleMap, ok := payload["rule"].(map[string]any)
	if !ok {
		t.Fatalf("payload[rule] type = %T, want map[string]any", payload["rule"])
	}
	if ruleMap["component"] != "gitops" {
		t.Errorf("rule[component] = %v, want %q", ruleMap["component"], "gitops")
	}
	if ruleMap["world"] != "kiseki" {
		t.Errorf("rule[world] = %v, want %q", ruleMap["world"], "kiseki")
	}
	if ruleMap["err"] != "connection refused" {
		t.Errorf("rule[err] = %v, want string %q", ruleMap["err"], "connection refused")
	}
}

func TestTeeSlogHandlerWithoutCloudSink(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(newTeeSlogHandler(&buf, nil, slog.LevelInfo))
	logger.Info("stdout only message", "component", "main")

	if !strings.Contains(buf.String(), "stdout only message") {
		t.Errorf("expected stdout log message, got %q", buf.String())
	}
}
