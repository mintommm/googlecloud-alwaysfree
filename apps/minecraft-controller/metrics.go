package main

import (
	"bufio"
	"context"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	metricsSampleIntervalSec = 60
	metricsDiskUsageEveryN   = 5
	metricsLinePrefix        = "METRICS_LINE "
	metricsSnapshotTimeout   = 15 * time.Second
	metricsStreamRetryDelay  = 10 * time.Second
	metricsScannerMaxBytes   = 512 * 1024
)

type rawMetricsSample struct {
	iter                   int
	tsMs                   int64
	world                  string
	memTotalKB             uint64
	hasMemTotalKB          bool
	memAvailKB             uint64
	hasMemAvailKB          bool
	memFreeKB              uint64
	hasMemFreeKB           bool
	memBuffersKB           uint64
	hasMemBuffersKB        bool
	memCachedKB            uint64
	hasMemCachedKB         bool
	load1                  float64
	hasLoad1               bool
	load5                  float64
	hasLoad5               bool
	load15                 float64
	hasLoad15              bool
	diskTotalKB            uint64
	hasDiskTotalKB         bool
	diskUsedKB             uint64
	hasDiskUsedKB          bool
	diskAvailKB            uint64
	hasDiskAvailKB         bool
	diskUsedPct            float64
	hasDiskUsedPct         bool
	hostDiskWriteBytes     uint64
	hasHostDiskWriteBytes  bool
	cRunning               bool
	hasCRunning            bool
	cOOMKilled             bool
	hasCOOMKilled          bool
	cRestarts              int64
	hasCRestarts           bool
	cMemCurrentBytes       uint64
	hasCMemCurrentBytes    bool
	cMemAnonBytes          uint64
	hasCMemAnonBytes       bool
	cMemInactiveFileBytes  uint64
	hasCMemInactiveFile    bool
	cCPUUsec               uint64
	hasCCPUUsec            bool
	cPIDs                  int64
	hasCPIDs               bool
	worldKB                uint64
	hasWorldKB             bool
	procWriteBytes         map[string]uint64
}

type metricsTracker struct {
	hasPrev                bool
	prevTsMs               int64
	prevHasCPU             bool
	prevCPUUsec            uint64
	prevHasHostDiskWrite   bool
	prevHostDiskWriteBytes uint64
	prevProcWriteBytes     map[string]uint64
}

type procWriteEntry struct {
	name  string
	bytes uint64
}

func buildMetricsScript(intervalSec, duEveryN int, once bool) string {
	if intervalSec <= 0 {
		intervalSec = metricsSampleIntervalSec
	}
	if duEveryN <= 0 {
		duEveryN = metricsDiskUsageEveryN
	}

	const header = `DISK_TARGET="/mnt/stateful_partition"
[ -d "$DISK_TARGET" ] || DISK_TARGET="/"
AWK_BIN=$(command -v awk 2>/dev/null || echo awk)
DATA_DIR=$(sudo docker volume inspect --format '{{.Mountpoint}}' minecraft-data 2>/dev/null || echo "/var/lib/docker/volumes/minecraft-data/_data")

emit_sample() {
  RUN_DU="$1"
  ITER="$2"

  TS_MS=$(date +%s%3N 2>/dev/null || true)
  case "$TS_MS" in
    ''|*[!0-9]*) TS_MS="$(date +%s)000" ;;
  esac

  MEM_TOTAL_KB=""
  MEM_AVAIL_KB=""
  MEM_FREE_KB=""
  MEM_BUFFERS_KB=""
  MEM_CACHED_KB=""
  read -r MEM_TOTAL_KB MEM_AVAIL_KB MEM_FREE_KB MEM_BUFFERS_KB MEM_CACHED_KB < <(awk '
    /^MemTotal:/     { mt=$2 }
    /^MemFree:/      { mf=$2 }
    /^MemAvailable:/ { ma=$2 }
    /^Buffers:/      { mb=$2 }
    /^Cached:/       { mc=$2 }
    /^SReclaimable:/ { sr=$2 }
    END { printf "%d %d %d %d %d\n", mt+0, ma+0, mf+0, mb+0, mc+sr+0 }
  ' /proc/meminfo 2>/dev/null || true)

  LOAD1=""
  LOAD5=""
  LOAD15=""
  read -r LOAD1 LOAD5 LOAD15 < <(awk '{ print $1, $2, $3 }' /proc/loadavg 2>/dev/null || true)

  DISK_TOTAL_KB=""
  DISK_USED_KB=""
  DISK_AVAIL_KB=""
  DISK_USED_PCT=""
  read -r DISK_TOTAL_KB DISK_USED_KB DISK_AVAIL_KB DISK_USED_PCT < <(df -Pk "$DISK_TARGET" 2>/dev/null | awk 'NR==2 { gsub(/%/, "", $5); print $2, $3, $4, $5 }' || true)

  HOST_DISK_WRITE_BYTES=$(awk '$3 ~ /^(sd[a-z]|vd[a-z]|nvme[0-9]+n[0-9]+)$/ { w += $10 } END { printf "%.0f\n", w * 512 }' /proc/diskstats 2>/dev/null || true)

  CG=""
  C_PID=""
  C_RUNNING=""
  C_OOM_KILLED=""
  C_RESTARTS=""
  C_MEM_CURRENT_BYTES=""
  C_MEM_ANON_BYTES=""
  C_MEM_INACTIVE_FILE_BYTES=""
  C_CPU_USEC=""
  C_PIDS=""
  INSPECT_OUT=$(sudo docker inspect --format '{{.State.Pid}} {{.State.Running}} {{.State.OOMKilled}} {{.RestartCount}}' minecraft-bedrock 2>/dev/null || true)
  if [ -n "$INSPECT_OUT" ]; then
    read -r C_PID C_RUNNING C_OOM_KILLED C_RESTARTS <<< "$INSPECT_OUT"
  fi
  case "$C_PID" in
    ''|*[!0-9]*|0) ;;
    *)
      CG_CONTENT=$(sudo cat "/proc/$C_PID/cgroup" 2>/dev/null || true)
      V2_REL=$(printf '%s\n' "$CG_CONTENT" | awk -F: '$1=="0" { print $3; exit }')
      if [ -n "$V2_REL" ] && [ -r "/sys/fs/cgroup${V2_REL}/memory.current" ]; then
        CG="/sys/fs/cgroup${V2_REL}"
        C_MEM_CURRENT_BYTES=$(cat "$CG/memory.current" 2>/dev/null || true)
        read -r C_MEM_ANON_BYTES C_MEM_INACTIVE_FILE_BYTES < <(awk '
          $1=="anon"          { a=$2 }
          $1=="inactive_file" { f=$2 }
          END { print (a!=""?a:"-"), (f!=""?f:"-") }
        ' "$CG/memory.stat" 2>/dev/null || echo "- -")
        [ "$C_MEM_ANON_BYTES" = "-" ] && C_MEM_ANON_BYTES=""
        [ "$C_MEM_INACTIVE_FILE_BYTES" = "-" ] && C_MEM_INACTIVE_FILE_BYTES=""
        C_CPU_USEC=$(awk '$1=="usage_usec" { print $2; exit }' "$CG/cpu.stat" 2>/dev/null || true)
        C_PIDS=$(cat "$CG/pids.current" 2>/dev/null || true)
      else
        MEM_REL=$(printf '%s\n' "$CG_CONTENT" | awk -F: '$2 ~ /(^|,)memory(,|$)/ { print $3; exit }')
        if [ -n "$MEM_REL" ] && [ -r "/sys/fs/cgroup/memory${MEM_REL}/memory.usage_in_bytes" ]; then
          C_MEM_CURRENT_BYTES=$(cat "/sys/fs/cgroup/memory${MEM_REL}/memory.usage_in_bytes" 2>/dev/null || true)
          read -r C_MEM_ANON_BYTES C_MEM_INACTIVE_FILE_BYTES < <(awk '
            $1=="total_rss"           { tr=$2 }
            $1=="rss"                 { r=$2 }
            $1=="total_inactive_file" { tf=$2 }
            $1=="inactive_file"       { f=$2 }
            END {
              a = (tr!="" ? tr : r)
              inf = (tf!="" ? tf : f)
              print (a!=""?a:"-"), (inf!=""?inf:"-")
            }
          ' "/sys/fs/cgroup/memory${MEM_REL}/memory.stat" 2>/dev/null || echo "- -")
          [ "$C_MEM_ANON_BYTES" = "-" ] && C_MEM_ANON_BYTES=""
          [ "$C_MEM_INACTIVE_FILE_BYTES" = "-" ] && C_MEM_INACTIVE_FILE_BYTES=""
        fi
        CPU_REL=$(printf '%s\n' "$CG_CONTENT" | awk -F: '$2 ~ /(^|,)cpuacct(,|$)/ { print $3; exit }')
        CPU_CTRL=$(printf '%s\n' "$CG_CONTENT" | awk -F: '$2 ~ /(^|,)cpuacct(,|$)/ { print $2; exit }')
        if [ -n "$CPU_REL" ]; then
          CPU_DIR="/sys/fs/cgroup/${CPU_CTRL}${CPU_REL}"
          [ -r "$CPU_DIR/cpuacct.usage" ] || CPU_DIR="/sys/fs/cgroup/cpuacct${CPU_REL}"
          if [ -r "$CPU_DIR/cpuacct.usage" ]; then
            C_CPU_USEC=$(awk '{ printf "%.0f\n", $1 / 1000 }' "$CPU_DIR/cpuacct.usage" 2>/dev/null || true)
          fi
        fi
        PIDS_REL=$(printf '%s\n' "$CG_CONTENT" | awk -F: '$2 ~ /(^|,)pids(,|$)/ { print $3; exit }')
        if [ -n "$PIDS_REL" ] && [ -r "/sys/fs/cgroup/pids${PIDS_REL}/pids.current" ]; then
          C_PIDS=$(cat "/sys/fs/cgroup/pids${PIDS_REL}/pids.current" 2>/dev/null || true)
        fi
      fi
      ;;
  esac

  PROC_IO=$(ls /proc 2>/dev/null | sudo "$AWK_BIN" '
    /^[0-9]+$/ {
      pid = $0
      io = "/proc/" pid "/io"
      wb = -1
      while ((getline line < io) > 0) {
        if (line ~ /^write_bytes:/) {
          split(line, f, " ")
          wb = f[2] + 0
          break
        }
      }
      close(io)
      if (wb > 0) {
        cf = "/proc/" pid "/comm"
        name = "?"
        if ((getline cname < cf) > 0) name = cname
        close(cf)
        gsub(/[^a-zA-Z0-9._-]/, "_", name)
        printf "%s:%s:%.0f,", pid, name, wb
      }
    }
  ' 2>/dev/null || true)

  if [ -z "$PROC_IO" ]; then
    PROC_IO=$(
      for d in /sys/fs/cgroup/system.slice/* /sys/fs/cgroup/docker/*; do
        [ -r "$d/io.stat" ] && printf '%s\n' "$d"
      done | awk -v mc_cg="$CG" '
        {
          dir = $0
          f = dir "/io.stat"
          wb = 0
          while ((getline line < f) > 0) {
            n = split(line, a, " ")
            for (i = 2; i <= n; i++) {
              if (a[i] ~ /^wbytes=/) {
                sub(/^wbytes=/, "", a[i])
                wb += a[i] + 0
              }
            }
          }
          close(f)
          if (wb > 0) {
            if (mc_cg != "" && dir == mc_cg) {
              name = "minecraft-bedrock"
            } else {
              name = dir
              sub(/^.*\//, "", name)
              gsub(/[^a-zA-Z0-9._-]/, "_", name)
            }
            printf "cg:%s:%.0f,", name, wb
          }
        }
      ' 2>/dev/null || true
    )
  fi

  WORLD_ID=""
  if sudo test -f "$DATA_DIR/server.properties" 2>/dev/null; then
    WORLD_ID=$(sudo grep "^level-name=" "$DATA_DIR/server.properties" 2>/dev/null | tail -n 1 | cut -d= -f2- | tr -d "\r[:space:]" || true)
  fi
  if ! printf '%s' "$WORLD_ID" | grep -Eq '^[a-zA-Z0-9_-]+$'; then
    WORLD_ID=""
  fi

  WORLD_KB=""
  if [ "$RUN_DU" = "1" ] && [ -n "$WORLD_ID" ] && sudo test -d "$DATA_DIR/worlds/$WORLD_ID" 2>/dev/null; then
    WORLD_KB=$(sudo du -sk "$DATA_DIR/worlds/$WORLD_ID" 2>/dev/null | awk '{print $1}' || true)
  fi

  printf 'METRICS_LINE iter=%s ts_ms=%s world=%s mem_total_kb=%s mem_avail_kb=%s mem_free_kb=%s mem_buffers_kb=%s mem_cached_kb=%s load1=%s load5=%s load15=%s disk_total_kb=%s disk_used_kb=%s disk_avail_kb=%s disk_used_pct=%s host_disk_write_bytes=%s c_running=%s c_oom_killed=%s c_restarts=%s c_mem_current_bytes=%s c_mem_anon_bytes=%s c_mem_inactive_file_bytes=%s c_cpu_usec=%s c_pids=%s world_kb=%s proc_io=%s\n' \
    "$ITER" "$TS_MS" "$WORLD_ID" \
    "$MEM_TOTAL_KB" "$MEM_AVAIL_KB" "$MEM_FREE_KB" "$MEM_BUFFERS_KB" "$MEM_CACHED_KB" \
    "$LOAD1" "$LOAD5" "$LOAD15" \
    "$DISK_TOTAL_KB" "$DISK_USED_KB" "$DISK_AVAIL_KB" "$DISK_USED_PCT" \
    "$HOST_DISK_WRITE_BYTES" \
    "$C_RUNNING" "$C_OOM_KILLED" "$C_RESTARTS" \
    "$C_MEM_CURRENT_BYTES" "$C_MEM_ANON_BYTES" "$C_MEM_INACTIVE_FILE_BYTES" \
    "$C_CPU_USEC" "$C_PIDS" \
    "$WORLD_KB" "$PROC_IO"
}
`

	if once {
		return header + "\nemit_sample 1 0\n"
	}

	loop := fmt.Sprintf(`
ITER=0
while true; do
  RUN_DU=0
  if [ "$ITER" -eq 0 ] || [ $((ITER %% %d)) -eq 0 ]; then
    RUN_DU=1
  fi
  emit_sample "$RUN_DU" "$ITER"
  ITER=$((ITER + 1))
  read -r -t %d _
  rc=$?
  if [ "$rc" -ne 0 ] && [ "$rc" -le 128 ]; then
    exit 0
  fi
done
`, duEveryN, intervalSec)

	return header + loop
}

func wrapBashCommand(script string) string {
	return "bash -c '" + strings.ReplaceAll(script, "'", `'\''`) + "'"
}

func parseMetricsLine(line string) (*rawMetricsSample, bool) {
	trimmed := strings.TrimSpace(line)
	if !strings.HasPrefix(trimmed, metricsLinePrefix) {
		return nil, false
	}

	sample := &rawMetricsSample{
		procWriteBytes: make(map[string]uint64),
	}
	body := strings.TrimPrefix(trimmed, metricsLinePrefix)
	for _, tok := range strings.Fields(body) {
		key, val, ok := strings.Cut(tok, "=")
		if !ok || val == "" {
			continue
		}
		switch key {
		case "iter":
			if v, err := strconv.Atoi(val); err == nil {
				sample.iter = v
			}
		case "ts_ms":
			if v, err := strconv.ParseInt(val, 10, 64); err == nil {
				sample.tsMs = v
			}
		case "world":
			if regexValidWorldID.MatchString(val) {
				sample.world = val
			}
		case "mem_total_kb":
			if v, err := strconv.ParseUint(val, 10, 64); err == nil {
				sample.memTotalKB = v
				sample.hasMemTotalKB = true
			}
		case "mem_avail_kb":
			if v, err := strconv.ParseUint(val, 10, 64); err == nil {
				sample.memAvailKB = v
				sample.hasMemAvailKB = true
			}
		case "mem_free_kb":
			if v, err := strconv.ParseUint(val, 10, 64); err == nil {
				sample.memFreeKB = v
				sample.hasMemFreeKB = true
			}
		case "mem_buffers_kb":
			if v, err := strconv.ParseUint(val, 10, 64); err == nil {
				sample.memBuffersKB = v
				sample.hasMemBuffersKB = true
			}
		case "mem_cached_kb":
			if v, err := strconv.ParseUint(val, 10, 64); err == nil {
				sample.memCachedKB = v
				sample.hasMemCachedKB = true
			}
		case "load1":
			if v, err := strconv.ParseFloat(val, 64); err == nil {
				sample.load1 = v
				sample.hasLoad1 = true
			}
		case "load5":
			if v, err := strconv.ParseFloat(val, 64); err == nil {
				sample.load5 = v
				sample.hasLoad5 = true
			}
		case "load15":
			if v, err := strconv.ParseFloat(val, 64); err == nil {
				sample.load15 = v
				sample.hasLoad15 = true
			}
		case "disk_total_kb":
			if v, err := strconv.ParseUint(val, 10, 64); err == nil {
				sample.diskTotalKB = v
				sample.hasDiskTotalKB = true
			}
		case "disk_used_kb":
			if v, err := strconv.ParseUint(val, 10, 64); err == nil {
				sample.diskUsedKB = v
				sample.hasDiskUsedKB = true
			}
		case "disk_avail_kb":
			if v, err := strconv.ParseUint(val, 10, 64); err == nil {
				sample.diskAvailKB = v
				sample.hasDiskAvailKB = true
			}
		case "disk_used_pct":
			if v, err := strconv.ParseFloat(val, 64); err == nil {
				sample.diskUsedPct = v
				sample.hasDiskUsedPct = true
			}
		case "host_disk_write_bytes":
			if v, err := strconv.ParseUint(val, 10, 64); err == nil {
				sample.hostDiskWriteBytes = v
				sample.hasHostDiskWriteBytes = true
			}
		case "c_running":
			if v, err := strconv.ParseBool(val); err == nil {
				sample.cRunning = v
				sample.hasCRunning = true
			}
		case "c_oom_killed":
			if v, err := strconv.ParseBool(val); err == nil {
				sample.cOOMKilled = v
				sample.hasCOOMKilled = true
			}
		case "c_restarts":
			if v, err := strconv.ParseInt(val, 10, 64); err == nil {
				sample.cRestarts = v
				sample.hasCRestarts = true
			}
		case "c_mem_current_bytes":
			if v, err := strconv.ParseUint(val, 10, 64); err == nil {
				sample.cMemCurrentBytes = v
				sample.hasCMemCurrentBytes = true
			}
		case "c_mem_anon_bytes":
			if v, err := strconv.ParseUint(val, 10, 64); err == nil {
				sample.cMemAnonBytes = v
				sample.hasCMemAnonBytes = true
			}
		case "c_mem_inactive_file_bytes":
			if v, err := strconv.ParseUint(val, 10, 64); err == nil {
				sample.cMemInactiveFileBytes = v
				sample.hasCMemInactiveFile = true
			}
		case "c_cpu_usec":
			if v, err := strconv.ParseUint(val, 10, 64); err == nil {
				sample.cCPUUsec = v
				sample.hasCCPUUsec = true
			}
		case "c_pids":
			if v, err := strconv.ParseInt(val, 10, 64); err == nil {
				sample.cPIDs = v
				sample.hasCPIDs = true
			}
		case "world_kb":
			if v, err := strconv.ParseUint(val, 10, 64); err == nil {
				sample.worldKB = v
				sample.hasWorldKB = true
			}
		case "proc_io":
			for _, item := range strings.Split(val, ",") {
				if item == "" {
					continue
				}
				parts := strings.Split(item, ":")
				if len(parts) != 3 || parts[0] == "" || parts[1] == "" {
					continue
				}
				b, err := strconv.ParseUint(parts[2], 10, 64)
				if err != nil {
					continue
				}
				sample.procWriteBytes[parts[0]+":"+parts[1]] = b
			}
		}
	}

	return sample, true
}

func round1(v float64) float64 {
	return math.Round(v*10) / 10
}

func round2(v float64) float64 {
	return math.Round(v*100) / 100
}

func kbToMiB(kb uint64) float64 {
	return float64(kb) / 1024.0
}

func bytesToMiB(b uint64) float64 {
	return float64(b) / (1024.0 * 1024.0)
}

func topProcWriters(byComm map[string]uint64, limit int) []procWriteEntry {
	entries := make([]procWriteEntry, 0, len(byComm))
	for name, b := range byComm {
		if b == 0 {
			continue
		}
		entries = append(entries, procWriteEntry{name: name, bytes: b})
	}
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].bytes != entries[j].bytes {
			return entries[i].bytes > entries[j].bytes
		}
		return entries[i].name < entries[j].name
	})
	if limit > 0 && len(entries) > limit {
		entries = entries[:limit]
	}
	return entries
}

func formatTopProcWriters(entries []procWriteEntry) string {
	parts := make([]string, 0, len(entries))
	for _, e := range entries {
		parts = append(parts, fmt.Sprintf("%s:%.1fMB", e.name, bytesToMiB(e.bytes)))
	}
	return strings.Join(parts, ",")
}

func (mt *metricsTracker) buildLogAttrs(sample *rawMetricsSample, event string, onlinePlayers int, fallbackWorld string) []any {
	world := sample.world
	if world == "" {
		world = fallbackWorld
	}

	attrs := []any{
		"event", event,
		"instance", InstanceName,
		"world", world,
		"online_players", onlinePlayers,
	}

	if sample.hasMemTotalKB {
		attrs = append(attrs, "mem_total_mb", round1(kbToMiB(sample.memTotalKB)))
	}
	if sample.hasMemAvailKB {
		attrs = append(attrs, "mem_available_mb", round1(kbToMiB(sample.memAvailKB)))
	}
	if sample.hasMemTotalKB && sample.hasMemAvailKB {
		var usedNoCacheKB uint64
		if sample.memTotalKB >= sample.memAvailKB {
			usedNoCacheKB = sample.memTotalKB - sample.memAvailKB
		}
		attrs = append(attrs, "mem_used_no_cache_mb", round1(kbToMiB(usedNoCacheKB)))
		if sample.memTotalKB > 0 {
			attrs = append(attrs, "mem_used_pct", round1(float64(usedNoCacheKB)/float64(sample.memTotalKB)*100.0))
		}
	}
	if sample.hasMemCachedKB {
		attrs = append(attrs, "mem_cached_mb", round1(kbToMiB(sample.memCachedKB)))
	}
	if sample.hasMemBuffersKB {
		attrs = append(attrs, "mem_buffers_mb", round1(kbToMiB(sample.memBuffersKB)))
	}

	if sample.hasLoad1 {
		attrs = append(attrs, "load1", round2(sample.load1))
	}
	if sample.hasLoad5 {
		attrs = append(attrs, "load5", round2(sample.load5))
	}
	if sample.hasLoad15 {
		attrs = append(attrs, "load15", round2(sample.load15))
	}

	if sample.hasDiskTotalKB {
		attrs = append(attrs, "disk_total_mb", round1(kbToMiB(sample.diskTotalKB)))
	}
	if sample.hasDiskUsedKB {
		attrs = append(attrs, "disk_used_mb", round1(kbToMiB(sample.diskUsedKB)))
	}
	if sample.hasDiskAvailKB {
		attrs = append(attrs, "disk_avail_mb", round1(kbToMiB(sample.diskAvailKB)))
	}
	if sample.hasDiskUsedPct {
		attrs = append(attrs, "disk_used_pct", round1(sample.diskUsedPct))
	}
	if sample.hasWorldKB {
		attrs = append(attrs, "world_size_mb", round1(kbToMiB(sample.worldKB)))
	}

	if sample.hasCRunning {
		attrs = append(attrs, "container_running", sample.cRunning)
	}
	if sample.hasCOOMKilled {
		attrs = append(attrs, "container_oom_killed", sample.cOOMKilled)
	}
	if sample.hasCRestarts {
		attrs = append(attrs, "container_restarts", sample.cRestarts)
	}
	if sample.hasCMemCurrentBytes {
		workingBytes := sample.cMemCurrentBytes
		if sample.hasCMemInactiveFile {
			if workingBytes >= sample.cMemInactiveFileBytes {
				workingBytes -= sample.cMemInactiveFileBytes
			} else {
				workingBytes = 0
			}
		}
		attrs = append(attrs, "container_mem_mb", round1(bytesToMiB(workingBytes)))
		attrs = append(attrs, "container_mem_total_mb", round1(bytesToMiB(sample.cMemCurrentBytes)))
	}
	if sample.hasCMemAnonBytes {
		attrs = append(attrs, "container_mem_anon_mb", round1(bytesToMiB(sample.cMemAnonBytes)))
	}
	if sample.hasCPIDs {
		attrs = append(attrs, "container_pids", sample.cPIDs)
	}
	if mt.hasPrev && mt.prevHasCPU && sample.hasCCPUUsec && sample.tsMs > mt.prevTsMs && sample.cCPUUsec >= mt.prevCPUUsec {
		deltaUsec := float64(sample.cCPUUsec - mt.prevCPUUsec)
		dtUsec := float64(sample.tsMs-mt.prevTsMs) * 1000.0
		attrs = append(attrs, "container_cpu_pct", round1(deltaUsec/dtUsec*100.0))
	}

	if sample.hasHostDiskWriteBytes {
		attrs = append(attrs, "host_disk_write_total_mb", round1(bytesToMiB(sample.hostDiskWriteBytes)))
	}
	if mt.hasPrev {
		if mt.prevHasHostDiskWrite && sample.hasHostDiskWriteBytes && sample.hostDiskWriteBytes >= mt.prevHostDiskWriteBytes {
			attrs = append(attrs, "host_disk_write_delta_mb", round2(bytesToMiB(sample.hostDiskWriteBytes-mt.prevHostDiskWriteBytes)))
		}
		deltaByComm := make(map[string]uint64)
		var liveDelta uint64
		for key, curr := range sample.procWriteBytes {
			var delta uint64
			if prev, seen := mt.prevProcWriteBytes[key]; seen {
				if curr < prev {
					continue
				}
				delta = curr - prev
			} else {
				delta = curr
			}
			_, comm, ok := strings.Cut(key, ":")
			if !ok {
				comm = key
			}
			deltaByComm[comm] += delta
			liveDelta += delta
		}
		attrs = append(attrs, "live_proc_write_delta_mb", round2(bytesToMiB(liveDelta)))
		if top := topProcWriters(deltaByComm, 3); len(top) > 0 {
			attrs = append(attrs,
				"top_write_proc", top[0].name,
				"top_write_delta_mb", round2(bytesToMiB(top[0].bytes)),
				"top_write_procs", formatTopProcWriters(top),
			)
		}
	} else {
		cumByComm := make(map[string]uint64)
		for key, curr := range sample.procWriteBytes {
			_, comm, ok := strings.Cut(key, ":")
			if !ok {
				comm = key
			}
			cumByComm[comm] += curr
		}
		if top := topProcWriters(cumByComm, 3); len(top) > 0 {
			attrs = append(attrs,
				"top_cum_write_proc", top[0].name,
				"top_cum_write_mb", round1(bytesToMiB(top[0].bytes)),
				"top_cum_write_procs", formatTopProcWriters(top),
			)
		}
	}

	mt.hasPrev = true
	mt.prevTsMs = sample.tsMs
	mt.prevHasCPU = sample.hasCCPUUsec
	mt.prevCPUUsec = sample.cCPUUsec
	mt.prevHasHostDiskWrite = sample.hasHostDiskWriteBytes
	mt.prevHostDiskWriteBytes = sample.hostDiskWriteBytes
	nextProc := make(map[string]uint64, len(sample.procWriteBytes))
	for k, v := range sample.procWriteBytes {
		nextProc[k] = v
	}
	mt.prevProcWriteBytes = nextProc

	return attrs
}

func getCurrentOnlinePlayers() int {
	PlayersMutex.Lock()
	defer PlayersMutex.Unlock()
	return CurrentPlayers
}

func resolveMetricsFallbackWorldID() string {
	if resolved, err := loadResolvedWorld(); err == nil && resolved != nil && resolved.ID != "" {
		return resolved.ID
	}
	return "kiseki"
}

func runMetricsStreamSession(ctx context.Context, emittedStartup *bool) error {
	script := buildMetricsScript(metricsSampleIntervalSec, metricsDiskUsageEveryN, false)
	cmd := buildSSHCommand(ctx, wrapBashCommand(script))

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return err
	}
	var stderrBuf strings.Builder
	cmd.Stderr = &stderrBuf

	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		return err
	}

	sessionDone := make(chan struct{})
	closeWatchDone := make(chan struct{})
	go func() {
		defer close(closeWatchDone)
		select {
		case <-ctx.Done():
		case <-sessionDone:
		}
		_ = stdin.Close()
	}()
	defer func() {
		close(sessionDone)
		<-closeWatchDone
	}()

	var tracker metricsTracker
	logger := componentLogger("metrics")

	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 0, 64*1024), metricsScannerMaxBytes)
	for scanner.Scan() {
		sample, ok := parseMetricsLine(scanner.Text())
		if !ok {
			continue
		}
		event := "periodic"
		if emittedStartup != nil && !*emittedStartup {
			event = "startup"
			*emittedStartup = true
		}
		attrs := tracker.buildLogAttrs(sample, event, getCurrentOnlinePlayers(), resolveMetricsFallbackWorldID())
		logger.Info("minecraft host metrics", attrs...)
	}
	scanErr := scanner.Err()

	waitErr := cmd.Wait()

	if scanErr != nil {
		return fmt.Errorf("metrics scanner error: %w", scanErr)
	}
	if waitErr != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("%w, stderr: %s", waitErr, strings.TrimSpace(stderrBuf.String()))
	}
	return nil
}

func runMetricsStreamLoop(ctx context.Context) {
	logger := componentLogger("metrics")
	emittedStartup := false
	for ctx.Err() == nil {
		err := runMetricsStreamSession(ctx, &emittedStartup)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			logger.Warn("metrics stream disconnected; retrying", "retry_in", metricsStreamRetryDelay.String(), "err", err)
		} else {
			logger.Warn("metrics stream ended unexpectedly; retrying", "retry_in", metricsStreamRetryDelay.String())
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(metricsStreamRetryDelay):
		}
	}
}

func collectMetricsSnapshot(event string) {
	logger := componentLogger("metrics")
	script := buildMetricsScript(metricsSampleIntervalSec, metricsDiskUsageEveryN, true)
	out, err := executeRemoteCommandWithTimeout(wrapBashCommand(script), metricsSnapshotTimeout)
	if err != nil {
		logger.Warn("failed to collect metrics snapshot", "event", event, "err", err)
		return
	}

	var tracker metricsTracker
	for _, line := range strings.Split(out, "\n") {
		if sample, ok := parseMetricsLine(line); ok {
			attrs := tracker.buildLogAttrs(sample, event, getCurrentOnlinePlayers(), resolveMetricsFallbackWorldID())
			logger.Info("minecraft host metrics", attrs...)
			return
		}
	}
	logger.Warn("metrics snapshot contained no METRICS_LINE", "event", event)
}
