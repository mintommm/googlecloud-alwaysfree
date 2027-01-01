package main

import (
	"bytes"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func attrsToMap(attrs []any) map[string]any {
	m := make(map[string]any, len(attrs)/2)
	for i := 0; i+1 < len(attrs); i += 2 {
		key, ok := attrs[i].(string)
		if !ok {
			continue
		}
		m[key] = attrs[i+1]
	}
	return m
}

func TestBuildMetricsScript(t *testing.T) {
	streamScript := buildMetricsScript(metricsSampleIntervalSec, metricsDiskUsageEveryN, false)
	for _, want := range []string{
		"/mnt/stateful_partition",
		"sudo bash -c",
		"/proc/[0-9]*",
		"write_bytes:",
		"ITER % 5",
		"read -r -t 60 _",
		`if [ "$rc" -ne 0 ] && [ "$rc" -le 128 ]; then`,
		"METRICS_LINE",
		"while true; do",
	} {
		if !strings.Contains(streamScript, want) {
			t.Errorf("stream script missing %q", want)
		}
	}
	if strings.Contains(streamScript, "if ! read -r -t") {
		t.Errorf("stream script must not negate read -r -t exit code")
	}
	if strings.Contains(streamScript, "getline") {
		t.Errorf("stream script must not use awk getline redirection (blocked by COS mawk sandbox mode)")
	}

	onceScript := buildMetricsScript(metricsSampleIntervalSec, metricsDiskUsageEveryN, true)
	for _, want := range []string{
		"/mnt/stateful_partition",
		"sudo bash -c",
		"/proc/[0-9]*",
		"write_bytes:",
		"METRICS_LINE",
		"emit_sample 1 0",
	} {
		if !strings.Contains(onceScript, want) {
			t.Errorf("once script missing %q", want)
		}
	}
	if strings.Contains(onceScript, "while true; do") {
		t.Errorf("once script should not contain streaming loop")
	}
	if strings.Contains(onceScript, "getline") {
		t.Errorf("once script must not use awk getline redirection (blocked by COS mawk sandbox mode)")
	}

	for name, script := range map[string]string{
		"stream":         streamScript,
		"once":           onceScript,
		"stream_wrapped": wrapBashCommand(streamScript),
		"once_wrapped":   wrapBashCommand(onceScript),
	} {
		t.Run("BashSyntax_"+name, func(t *testing.T) {
			cmd := exec.Command("bash", "-n")
			cmd.Stdin = strings.NewReader(script)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("bash -n failed for %s: %v\noutput: %s", name, err, string(out))
			}
		})
	}

	t.Run("BashLoopTimeoutAndEOF", func(t *testing.T) {
		shortScript := buildMetricsScript(1, 5, false)
		idx := strings.Index(shortScript, "\nITER=0\n")
		if idx < 0 {
			t.Fatalf("could not locate loop section in generated script")
		}
		loopOnly := "emit_sample() { echo \"sample:$2\"; }\n" + shortScript[idx:]

		cmd := exec.Command("bash", "-c", loopOnly)
		stdin, err := cmd.StdinPipe()
		if err != nil {
			t.Fatalf("StdinPipe error: %v", err)
		}
		var out bytes.Buffer
		cmd.Stdout = &out
		if err := cmd.Start(); err != nil {
			t.Fatalf("Start error: %v", err)
		}

		// Hold stdin open across one timeout so the loop must emit at least two iterations before EOF exits.
		time.Sleep(1500 * time.Millisecond)
		if err := stdin.Close(); err != nil {
			t.Fatalf("Close stdin error: %v", err)
		}
		if err := cmd.Wait(); err != nil {
			t.Fatalf("expected clean exit 0 on EOF, got err: %v (out=%q)", err, out.String())
		}
		if !strings.Contains(out.String(), "sample:0") || !strings.Contains(out.String(), "sample:1") {
			t.Errorf("expected loop to continue across timeout and emit sample:0 and sample:1, got %q", out.String())
		}
	})

	t.Run("BashProcIO", func(t *testing.T) {
		start := strings.Index(streamScript, "  PROC_IO=$(sudo bash -c '")
		end := strings.Index(streamScript, "\n\n  WORLD_ID=\"\"")
		if start < 0 || end < 0 || end <= start {
			t.Fatalf("could not locate PROC_IO block in generated script (start=%d end=%d)", start, end)
		}
		rawBlock := streamScript[start:end]

		writeFile := func(t *testing.T, path, content string) {
			t.Helper()
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatalf("MkdirAll %s: %v", path, err)
			}
			if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
				t.Fatalf("WriteFile %s: %v", path, err)
			}
		}

		procDir := filepath.Join(t.TempDir(), "proc")
		writeFile(t, filepath.Join(procDir, "980", "io"), "rchar: 100\nwrite_bytes: 368640\n")
		writeFile(t, filepath.Join(procDir, "980", "comm"), "fluent-bit\n")
		writeFile(t, filepath.Join(procDir, "265", "io"), "write_bytes: 36864\n")
		writeFile(t, filepath.Join(procDir, "265", "comm"), "jbd2/sda1-8\n")
		writeFile(t, filepath.Join(procDir, "80", "io"), "write_bytes: 4096\n")
		writeFile(t, filepath.Join(procDir, "80", "comm"), "kworker/1:11H-kverityd\n")
		writeFile(t, filepath.Join(procDir, "10", "io"), "write_bytes: 0\n")
		writeFile(t, filepath.Join(procDir, "10", "comm"), "idle-proc\n")
		writeFile(t, filepath.Join(procDir, "99", "comm"), "no-io-file\n")

		adapted := strings.Replace(rawBlock, "sudo bash -c", "bash -c", 1)
		adapted = strings.ReplaceAll(adapted, "/proc/[0-9]*", procDir+"/[0-9]*")
		adapted = strings.ReplaceAll(adapted, `"${d#/proc/}"`, `"${d#`+procDir+`/}"`)
		cmd := exec.Command("bash", "-c", adapted+"\nprintf '%s' \"$PROC_IO\"\n")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("bash execution failed: %v\noutput: %s", err, string(out))
		}

		sample, ok := parseMetricsLine("METRICS_LINE iter=0 ts_ms=1798780000000 proc_io=" + string(out))
		if !ok {
			t.Fatalf("parseMetricsLine failed for output %q", string(out))
		}
		if len(sample.procWriteBytes) != 3 {
			t.Fatalf("got %d procWriteBytes entries (%v), want 3", len(sample.procWriteBytes), sample.procWriteBytes)
		}
		if got := sample.procWriteBytes["980:fluent-bit"]; got != 368640 {
			t.Errorf("980:fluent-bit = %d, want 368640", got)
		}
		if got := sample.procWriteBytes["265:jbd2_sda1-8"]; got != 36864 {
			t.Errorf("265:jbd2_sda1-8 = %d, want 36864", got)
		}
		if got := sample.procWriteBytes["80:kworker_1_11H-kverityd"]; got != 4096 {
			t.Errorf("80:kworker_1_11H-kverityd = %d, want 4096", got)
		}
	})
}

func TestParseMetricsLine(t *testing.T) {
	t.Run("ValidFullLine", func(t *testing.T) {
		line := "METRICS_LINE iter=0 ts_ms=1798780000000 world=kiseki mem_total_kb=2020000 mem_avail_kb=1024000 mem_buffers_kb=65536 mem_cached_kb=450560 load1=0.25 load5=0.18 load15=0.12 disk_total_kb=8388608 disk_used_kb=4194304 disk_avail_kb=4194304 disk_used_pct=50 host_disk_write_bytes=104857600 c_running=true c_oom_killed=false c_restarts=1 c_mem_current_bytes=734003200 c_mem_anon_bytes=524288000 c_mem_inactive_file_bytes=209715200 c_cpu_usec=60000000 c_pids=18 world_kb=40960 proc_io=101:fluent-bit:52428800,202:bedrock_server:10485760,"
		s, ok := parseMetricsLine(line)
		if !ok {
			t.Fatal("expected parseMetricsLine to succeed")
		}
		if s.iter != 0 || s.tsMs != 1798780000000 || s.world != "kiseki" {
			t.Errorf("unexpected header fields: iter=%d ts=%d world=%q", s.iter, s.tsMs, s.world)
		}
		if !s.hasMemTotalKB || s.memTotalKB != 2020000 || !s.hasMemAvailKB || s.memAvailKB != 1024000 {
			t.Errorf("unexpected memory fields: total=%d avail=%d", s.memTotalKB, s.memAvailKB)
		}
		if !s.hasDiskUsedPct || s.diskUsedPct != 50 {
			t.Errorf("unexpected disk_used_pct: %v", s.diskUsedPct)
		}
		if !s.hasCRunning || !s.cRunning || !s.hasCOOMKilled || s.cOOMKilled || !s.hasCRestarts || s.cRestarts != 1 {
			t.Errorf("unexpected container state: running=%v oom=%v restarts=%d", s.cRunning, s.cOOMKilled, s.cRestarts)
		}
		if !s.hasCMemCurrentBytes || s.cMemCurrentBytes != 734003200 || !s.hasCMemInactiveFile || s.cMemInactiveFileBytes != 209715200 {
			t.Errorf("unexpected container memory: current=%d inactive=%d", s.cMemCurrentBytes, s.cMemInactiveFileBytes)
		}
		if !s.hasCCPUUsec || s.cCPUUsec != 60000000 || !s.hasCPIDs || s.cPIDs != 18 {
			t.Errorf("unexpected container cpu/pids: cpu=%d pids=%d", s.cCPUUsec, s.cPIDs)
		}
		if !s.hasWorldKB || s.worldKB != 40960 {
			t.Errorf("unexpected world_kb: %d", s.worldKB)
		}
		if got := s.procWriteBytes["101:fluent-bit"]; got != 52428800 {
			t.Errorf("procWriteBytes[101:fluent-bit] = %d, want 52428800", got)
		}
		if got := s.procWriteBytes["202:bedrock_server"]; got != 10485760 {
			t.Errorf("procWriteBytes[202:bedrock_server] = %d, want 10485760", got)
		}
	})

	t.Run("PartialLineStoppedContainer", func(t *testing.T) {
		line := "METRICS_LINE iter=1 ts_ms=1798780060000 world= mem_total_kb=2020000 mem_avail_kb=1500000 c_running=false c_oom_killed= c_restarts= c_mem_current_bytes= c_mem_anon_bytes= c_mem_inactive_file_bytes= c_cpu_usec= c_pids= world_kb= proc_io=badtoken,101:fluent-bit:1024,"
		s, ok := parseMetricsLine(line)
		if !ok {
			t.Fatal("expected parseMetricsLine to succeed for partial line")
		}
		if s.world != "" {
			t.Errorf("world = %q, want empty", s.world)
		}
		if !s.hasCRunning || s.cRunning {
			t.Errorf("cRunning = %v (has=%v), want false (has=true)", s.cRunning, s.hasCRunning)
		}
		if s.hasCMemCurrentBytes || s.hasCCPUUsec || s.hasWorldKB {
			t.Errorf("expected optional empty fields to remain unset")
		}
		if len(s.procWriteBytes) != 1 || s.procWriteBytes["101:fluent-bit"] != 1024 {
			t.Errorf("unexpected procWriteBytes: %v", s.procWriteBytes)
		}
	})

	t.Run("IgnoresNonMetricsLine", func(t *testing.T) {
		if _, ok := parseMetricsLine("some random ssh banner"); ok {
			t.Errorf("expected non-metrics line to be ignored")
		}
	})
}

func TestMetricsTrackerBuildLogAttrs(t *testing.T) {
	origInstance := InstanceName
	InstanceName = "minecraft01"
	defer func() { InstanceName = origInstance }()

	var tracker metricsTracker

	startupLine := "METRICS_LINE iter=0 ts_ms=1798780000000 world=kiseki mem_total_kb=2048000 mem_avail_kb=1024000 mem_buffers_kb=65536 mem_cached_kb=262144 load1=0.45 load5=0.30 load15=0.15 disk_total_kb=8388608 disk_used_kb=4194304 disk_avail_kb=4194304 disk_used_pct=50 host_disk_write_bytes=104857600 c_running=true c_oom_killed=false c_restarts=0 c_mem_current_bytes=734003200 c_mem_anon_bytes=524288000 c_mem_inactive_file_bytes=209715200 c_cpu_usec=60000000 c_pids=18 world_kb=40960 proc_io=101:fluent-bit:52428800,202:bedrock_server:10485760,"
	s1, ok := parseMetricsLine(startupLine)
	if !ok {
		t.Fatal("failed to parse startup line")
	}

	m1 := attrsToMap(tracker.buildLogAttrs(s1, "startup", 0, "fallback"))
	if m1["event"] != "startup" || m1["instance"] != "minecraft01" || m1["world"] != "kiseki" {
		t.Errorf("unexpected header attrs: %v", m1)
	}
	if m1["mem_total_mb"] != 2000.0 || m1["mem_available_mb"] != 1000.0 || m1["mem_used_no_cache_mb"] != 1000.0 || m1["mem_used_pct"] != 50.0 {
		t.Errorf("unexpected host memory attrs: %v", m1)
	}
	if m1["container_mem_mb"] != 500.0 || m1["container_mem_total_mb"] != 700.0 || m1["container_mem_anon_mb"] != 500.0 {
		t.Errorf("unexpected container memory attrs: %v", m1)
	}
	if m1["world_size_mb"] != 40.0 {
		t.Errorf("world_size_mb = %v, want 40.0", m1["world_size_mb"])
	}
	if m1["top_cum_write_proc"] != "fluent-bit" || m1["top_cum_write_mb"] != 50.0 {
		t.Errorf("unexpected cumulative top writer attrs: %v", m1)
	}
	if _, exists := m1["container_cpu_pct"]; exists {
		t.Errorf("did not expect container_cpu_pct on first sample")
	}
	if _, exists := m1["host_disk_write_delta_mb"]; exists {
		t.Errorf("did not expect host_disk_write_delta_mb on first sample")
	}

	// Second sample: 60s later, no world_kb, 15s CPU used across 60s wall time (25%), new PID 303 added.
	periodicLine := "METRICS_LINE iter=1 ts_ms=1798780060000 world=kiseki mem_total_kb=2048000 mem_avail_kb=921600 load1=0.50 disk_total_kb=8388608 disk_used_kb=4194304 disk_avail_kb=4194304 disk_used_pct=50 host_disk_write_bytes=120586240 c_running=true c_oom_killed=false c_restarts=0 c_mem_current_bytes=786432000 c_mem_anon_bytes=550502400 c_mem_inactive_file_bytes=209715200 c_cpu_usec=75000000 c_pids=19 world_kb= proc_io=101:fluent-bit:62914560,202:bedrock_server:12582912,303:dockerd:1048576,"
	s2, ok := parseMetricsLine(periodicLine)
	if !ok {
		t.Fatal("failed to parse periodic line")
	}

	m2 := attrsToMap(tracker.buildLogAttrs(s2, "periodic", 2, "fallback"))
	if m2["event"] != "periodic" || m2["online_players"] != 2 {
		t.Errorf("unexpected periodic header attrs: %v", m2)
	}
	if _, exists := m2["world_size_mb"]; exists {
		t.Errorf("did not expect world_size_mb when world_kb is empty")
	}
	if m2["container_cpu_pct"] != 25.0 {
		t.Errorf("container_cpu_pct = %v, want 25.0", m2["container_cpu_pct"])
	}
	if m2["host_disk_write_delta_mb"] != 15.0 {
		t.Errorf("host_disk_write_delta_mb = %v, want 15.0", m2["host_disk_write_delta_mb"])
	}
	if m2["live_proc_write_delta_mb"] != 13.0 {
		t.Errorf("live_proc_write_delta_mb = %v, want 13.0 (10+2+1)", m2["live_proc_write_delta_mb"])
	}
	if m2["top_write_proc"] != "fluent-bit" || m2["top_write_delta_mb"] != 10.0 {
		t.Errorf("unexpected top writer delta attrs: %v", m2)
	}
	if m2["top_write_procs"] != "fluent-bit:10.0MB,bedrock_server:2.0MB,dockerd:1.0MB" {
		t.Errorf("top_write_procs = %v", m2["top_write_procs"])
	}

	// Third sample: simulate counter reset (container restart & disk counter lower than prev).
	resetLine := "METRICS_LINE iter=2 ts_ms=1798780120000 world= mem_total_kb=2048000 mem_avail_kb=1536000 host_disk_write_bytes=1024 c_running=true c_oom_killed=false c_restarts=1 c_cpu_usec=500000 proc_io=101:fluent-bit:100,"
	s3, ok := parseMetricsLine(resetLine)
	if !ok {
		t.Fatal("failed to parse reset line")
	}

	m3 := attrsToMap(tracker.buildLogAttrs(s3, "periodic", 0, "kiseki"))
	if m3["world"] != "kiseki" {
		t.Errorf("world = %v, want fallback kiseki", m3["world"])
	}
	if _, exists := m3["container_cpu_pct"]; exists {
		t.Errorf("did not expect container_cpu_pct after counter reset, got %v", m3["container_cpu_pct"])
	}
	if _, exists := m3["host_disk_write_delta_mb"]; exists {
		t.Errorf("did not expect host_disk_write_delta_mb after counter reset, got %v", m3["host_disk_write_delta_mb"])
	}
	if m3["live_proc_write_delta_mb"] != 0.0 {
		t.Errorf("live_proc_write_delta_mb = %v, want 0.0 after PID counter reset", m3["live_proc_write_delta_mb"])
	}
}

func TestMetricsLoggingToCloudSink(t *testing.T) {
	origInstance := InstanceName
	InstanceName = "minecraft01"
	defer func() { InstanceName = origInstance }()

	var buf bytes.Buffer
	sink := &mockCloudLogSink{}
	logger := slog.New(newTeeSlogHandler(&buf, sink, slog.LevelInfo)).With("component", "metrics")

	sample, ok := parseMetricsLine("METRICS_LINE iter=0 ts_ms=1798780000000 world=kiseki mem_total_kb=2048000 mem_avail_kb=1024000 disk_used_pct=42 world_kb=27648 c_running=true c_mem_current_bytes=524288000 c_mem_inactive_file_bytes=0 proc_io=101:fluent-bit:1048576,")
	if !ok {
		t.Fatal("failed to parse sample")
	}
	var tracker metricsTracker
	attrs := tracker.buildLogAttrs(sample, "startup", 1, "kiseki")
	logger.Info("minecraft host metrics", attrs...)

	if len(sink.entries) != 1 {
		t.Fatalf("got %d cloud log entries, want 1", len(sink.entries))
	}
	payload, ok := sink.entries[0].Payload.(map[string]any)
	if !ok {
		t.Fatalf("payload type = %T, want map[string]any", sink.entries[0].Payload)
	}
	if payload["component"] != "metrics" {
		t.Errorf("payload[component] = %v, want metrics", payload["component"])
	}
	if payload["message"] != "minecraft host metrics" {
		t.Errorf("payload[message] = %v, want minecraft host metrics", payload["message"])
	}
	if payload["event"] != "startup" || payload["online_players"] != int64(1) && payload["online_players"] != 1 {
		t.Errorf("unexpected payload fields: %v", payload)
	}
	if payload["world_size_mb"] != 27.0 {
		t.Errorf("payload[world_size_mb] = %v, want 27.0", payload["world_size_mb"])
	}
}
