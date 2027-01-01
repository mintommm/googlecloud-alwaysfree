package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/bwmarrin/discordgo"
)

func getGCEMetadataAccessToken(ctx context.Context, metadataBaseURL string) (string, error) {
	url := strings.TrimRight(metadataBaseURL, "/") + "/computeMetadata/v1/instance/service-accounts/default/token"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Metadata-Flavor", "Google")

	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("metadata token status %d", resp.StatusCode)
	}

	var payload struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return "", err
	}
	if payload.AccessToken == "" {
		return "", fmt.Errorf("empty access_token in metadata response")
	}
	return payload.AccessToken, nil
}

// Query Compute Engine REST API directly instead of spawning python-based gcloud subprocesses, which cause high CPU spikes on e2-micro.
func fetchGCEInstanceStatusAndIP(ctx context.Context, computeBaseURL, token, project, zone, instance string) (string, string, error) {
	url := fmt.Sprintf("%s/compute/v1/projects/%s/zones/%s/instances/%s",
		strings.TrimRight(computeBaseURL, "/"), project, zone, instance)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", "", err
	}
	req.Header.Set("Authorization", "Bearer "+token)

	client := &http.Client{Timeout: 8 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return "", "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", "", fmt.Errorf("compute API status %d", resp.StatusCode)
	}

	var inst struct {
		Status            string `json:"status"`
		NetworkInterfaces []struct {
			AccessConfigs []struct {
				NatIP string `json:"natIP"`
			} `json:"accessConfigs"`
		} `json:"networkInterfaces"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&inst); err != nil {
		return "", "", err
	}

	var natIP string
	if len(inst.NetworkInterfaces) > 0 && len(inst.NetworkInterfaces[0].AccessConfigs) > 0 {
		natIP = inst.NetworkInterfaces[0].AccessConfigs[0].NatIP
	}
	return inst.Status, natIP, nil
}

func getMinecraftInstanceStatusAndIP() (string, string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if token, err := getGCEMetadataAccessToken(ctx, "http://metadata.google.internal"); err == nil {
		if status, ip, err := fetchGCEInstanceStatusAndIP(ctx, "https://compute.googleapis.com", token, GCPProjectID, Zone, InstanceName); err == nil {
			return status, ip, nil
		}
	}

	cmd := exec.CommandContext(ctx, "gcloud", "compute", "instances", "describe", InstanceName,
		"--zone="+Zone, "--format=value(status,networkInterfaces[0].accessConfigs[0].natIP)")
	out, err := cmd.Output()
	if err != nil {
		return "", "", err
	}
	fields := strings.Fields(strings.TrimSpace(string(out)))
	if len(fields) == 0 {
		return "", "", fmt.Errorf("empty instance status response")
	}
	status := fields[0]
	var ip string
	if len(fields) > 1 {
		ip = fields[1]
	}
	return status, ip, nil
}

func getMinecraftInstanceIP() (string, error) {
	_, ip, err := getMinecraftInstanceStatusAndIP()
	if err != nil {
		return "", err
	}
	return ip, nil
}

func manageStreamLifecycle(dg *discordgo.Session) {
	streamMu.Lock()
	if streamCancel != nil {
		streamMu.Unlock()
		return
	}
	var ctx context.Context
	ctx, streamCancel = context.WithCancel(context.Background())
	streamMu.Unlock()

	defer func() {
		streamMu.Lock()
		streamCancel = nil
		streamMu.Unlock()
	}()

	for {
		select {
		case <-ctx.Done():
			return
		default:
			if isGCEInstanceRunning() {
				readyCtx, readyCancel := context.WithTimeout(ctx, 90*time.Second)
				err := waitForBedrockServerReady(readyCtx, 3*time.Second, "")
				readyCancel()
				if err != nil {
					componentLogger("stream").Warn("container not ready for log stream", "err", err)
					select {
					case <-ctx.Done():
						return
					case <-time.After(5 * time.Second):
					}
					continue
				}

				syncOnlinePlayersDirect(dg)
				componentLogger("stream").Info("starting container log stream")
				err = startLogStreamProcess(ctx, dg)
				if err != nil {
					componentLogger("stream").Warn("container log stream disconnected; retrying in 5s", "err", err)
				}
				select {
				case <-ctx.Done():
					return
				case <-time.After(5 * time.Second):
				}
			} else {
				if globalPanelManager != nil && !globalPanelManager.IsBusy() && globalPanelManager.GetState().Phase == PhaseRunning {
					cancelEmptyServerTimer()
					globalPanelManager.UpdateState(func(st *PanelState) {
						if isBusyPhase(st.Phase) || st.Phase != PhaseRunning {
							return
						}
						st.Phase = PhaseStopped
						st.OnlinePlayers = 0
						st.ServerIP = ""
						st.AutoStopAt = nil
					})
					globalPanelManager.SyncPanel(dg, false)
				}
				select {
				case <-ctx.Done():
					return
				case <-time.After(30 * time.Second):
				}
			}
		}
	}
}

func stopLogStream() {
	streamMu.Lock()
	if streamCancel != nil {
		streamCancel()
		streamCancel = nil
		componentLogger("stream").Info("stopped container log stream")
	}
	streamMu.Unlock()
}

const (
	MinecraftInternalHost = "minecraft01.asia-northeast1-a.c.mintommm-alwaysfree-gce.internal"
	BotSSHKeyPath         = "/root/.ssh/bot_id_ed25519"
)

func startLogStreamProcess(ctx context.Context, dg *discordgo.Session) error {
	var cmd *exec.Cmd
	if _, err := os.Stat(BotSSHKeyPath); err == nil {
		cmd = exec.CommandContext(ctx, "ssh",
			"-i", BotSSHKeyPath,
			"-o", "StrictHostKeyChecking=no",
			"-o", "UserKnownHostsFile=/dev/null",
			"-o", "ServerAliveInterval=15",
			"-o", "ServerAliveCountMax=3",
			"-o", "ConnectTimeout=5",
			"bot@"+MinecraftInternalHost,
			"sudo docker logs -f --tail=20 minecraft-bedrock",
		)
	} else {
		cmd = exec.CommandContext(ctx, "gcloud", "compute", "ssh", InstanceName,
			"--zone="+Zone,
			"--internal-ip",
			"--quiet",
			"--ssh-flag=-o ServerAliveInterval=15",
			"--ssh-flag=-o ServerAliveCountMax=3",
			"--command=sudo docker logs -f --tail=20 minecraft-bedrock",
		)
	}

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	var stderrBuf strings.Builder
	cmd.Stderr = &stderrBuf

	if err := cmd.Start(); err != nil {
		return err
	}

	scanner := bufio.NewScanner(stdout)
	for scanner.Scan() {
		line := scanner.Text()
		handleLogLineEvents(dg, line)
	}

	if err := cmd.Wait(); err != nil {
		return fmt.Errorf("%w, stderr: %s", err, strings.TrimSpace(stderrBuf.String()))
	}
	return nil
}

// Caller must hold PlayersMutex.
func cancelEmptyServerTimerLocked() {
	if emptyTimerCancel != nil {
		close(emptyTimerCancel)
		emptyTimerCancel = nil
	}
	isTimerActive = false
}

func cancelEmptyServerTimer() {
	PlayersMutex.Lock()
	cancelEmptyServerTimerLocked()
	CurrentPlayers = 0
	PlayersMutex.Unlock()
}

// runAutoStopIfDue verifies that the timer is still active, the panel is in
// PhaseRunning (atomically acquiring the stop lock), and the GCE instance is
// still running before announcing and executing auto-stop.
func runAutoStopIfDue(startTime time.Time, dg *discordgo.Session, pm *PanelManager, isRunning func() bool, onStop func()) bool {
	PlayersMutex.Lock()
	if !(isTimerActive && emptyStartTime.Equal(startTime)) {
		PlayersMutex.Unlock()
		return false
	}
	cancelEmptyServerTimerLocked()
	PlayersMutex.Unlock()

	logger := componentLogger("gce")
	if pm != nil {
		ok, currentPhase, busyOp := pm.TryBeginOperationFrom(PhaseRunning, PhaseStopping, "自動停止", "自動停止タイマー", "バックアップして停止しています...")
		if !ok {
			if busyOp != "" {
				logger.Info("skipping auto-stop because another operation is in progress", "busy_op", busyOp)
			} else {
				logger.Info("skipping auto-stop because server is not running", "phase", string(currentPhase))
			}
			return false
		}
	}

	if isRunning != nil && !isRunning() {
		logger.Info("skipping auto-stop because GCE instance is already stopped")
		if pm != nil {
			pm.FinishOperation(func(st *PanelState) {
				st.Phase = PhaseStopped
				st.OnlinePlayers = 0
				st.ServerIP = ""
				st.AutoStopAt = nil
			})
			pm.SyncPanel(dg, false)
		}
		return false
	}

	if dg != nil && NotificationChannel != "" {
		_, _ = dg.ChannelMessageSend(NotificationChannel, formatAutoStopStartMessage())
	}
	if pm != nil {
		pm.SyncPanel(dg, false)
	}

	if onStop != nil {
		onStop()
	}

	if pm != nil {
		pm.FinishOperation(func(st *PanelState) {
			st.Phase = PhaseStopped
			st.OnlinePlayers = 0
			st.ServerIP = ""
			st.AutoStopAt = nil
		})
		pm.SyncPanel(dg, true)
	}
	return true
}

// Caller must hold PlayersMutex.
func triggerEmptyServerTimerLocked(dg *discordgo.Session) {
	if CurrentPlayers == 0 && !isTimerActive {
		cancelCh := make(chan struct{})
		emptyTimerCancel = cancelCh
		isTimerActive = true
		emptyStartTime = time.Now()
		startTime := emptyStartTime
		timeout := emptyServerTimeout

		go func() {
			timer := time.NewTimer(timeout)
			defer timer.Stop()

			select {
			case <-cancelCh:
				return
			case <-timer.C:
			}

			runAutoStopIfDue(startTime, dg, globalPanelManager, isGCEInstanceRunning, func() {
				executeOfflineBackupSequence(dg)
			})
		}()
	}
}

func handleLogLineEvents(dg *discordgo.Session, line string) {
	if NotificationChannel == "" {
		return
	}

	if matches := regexPlayerJoin.FindStringSubmatch(line); len(matches) > 1 {
		player := matches[1]
		PlayersMutex.Lock()
		CurrentPlayers++
		cancelEmptyServerTimerLocked()
		count := CurrentPlayers
		PlayersMutex.Unlock()
		if dg != nil {
			_, _ = dg.ChannelMessageSend(NotificationChannel, formatPlayerJoinMessage(player, count))
		}
		if globalPanelManager != nil {
			globalPanelManager.UpdateState(func(st *PanelState) {
				st.OnlinePlayers = count
				st.AutoStopAt = nil
			})
			globalPanelManager.SyncPanel(dg, false)
		}
		return
	}

	if matches := regexPlayerLeft.FindStringSubmatch(line); len(matches) > 1 {
		player := matches[1]
		PlayersMutex.Lock()
		CurrentPlayers--
		if CurrentPlayers < 0 {
			CurrentPlayers = 0
		}
		triggerEmptyServerTimerLocked(dg)
		count := CurrentPlayers
		var autoStopPtr *time.Time
		if count == 0 && isTimerActive {
			t := emptyStartTime.Add(10 * time.Minute)
			autoStopPtr = &t
		}
		PlayersMutex.Unlock()
		if dg != nil {
			_, _ = dg.ChannelMessageSend(NotificationChannel, formatPlayerLeaveMessage(player, count))
		}
		if globalPanelManager != nil {
			globalPanelManager.UpdateState(func(st *PanelState) {
				st.OnlinePlayers = count
				st.AutoStopAt = autoStopPtr
			})
			globalPanelManager.SyncPanel(dg, false)
		}
		return
	}
}

func startBackupTicker(dg *discordgo.Session) {
	tickerMu.Lock()
	if tickerCancel != nil {
		tickerMu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	tickerCancel = cancel
	tickerMu.Unlock()

	ticker := time.NewTicker(1 * time.Hour)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			if isGCEInstanceRunning() {
				componentLogger("backup").Info("starting scheduled silent backup")
				if _, err := executeOnlineBackupFlow(); err != nil {
					componentLogger("backup").Error("scheduled backup failed", "err", err)
				}
			}
		case <-ctx.Done():
			return
		}
	}
}

func stopBackupTicker() {
	tickerMu.Lock()
	if tickerCancel != nil {
		tickerCancel()
		tickerCancel = nil
	}
	tickerMu.Unlock()
}

func parseServerPropertiesLevelName(content string) string {
	var levelName string
	for _, rawLine := range strings.Split(content, "\n") {
		line := strings.TrimSpace(rawLine)
		if strings.HasPrefix(line, "#") || !strings.HasPrefix(line, "level-name=") {
			continue
		}
		val := strings.TrimSpace(strings.TrimPrefix(line, "level-name="))
		if regexValidWorldID.MatchString(val) {
			levelName = val
		}
	}
	return levelName
}

// Read server.properties from the running container, or via a lightweight alpine mount if the container is currently stopped.
func getServerPropertiesWorldIDWithErr() (string, error) {
	cmd := `sudo docker exec minecraft-bedrock sh -c 'cat /data/server.properties 2>/dev/null' 2>/dev/null || sudo docker run --rm -v minecraft-data:/data:ro alpine sh -c 'cat /data/server.properties 2>/dev/null' 2>/dev/null || true`
	out, err := executeRemoteCommandWithTimeout(cmd, 15*time.Second)
	if err != nil {
		return "", err
	}
	return parseServerPropertiesLevelName(out), nil
}

func getServerPropertiesWorldID() string {
	worldID, err := getServerPropertiesWorldIDWithErr()
	if err != nil {
		return ""
	}
	return worldID
}

func resolveBackupTargetWorldID() string {
	if propsID := getServerPropertiesWorldID(); propsID != "" {
		return propsID
	}
	if resolved, err := loadResolvedWorld(); err == nil {
		return resolved.ID
	}
	return "kiseki"
}

func resolveWorldDisplayForID(worldID string) string {
	if resolved, err := loadResolvedWorld(); err == nil && resolved != nil && resolved.ID == worldID {
		return resolved.ShortLabel()
	}
	return worldID
}

func buildWorldBackupScript(projectID, worldID string) (string, error) {
	trimmedWorld := strings.TrimSpace(worldID)
	if !regexValidWorldID.MatchString(trimmedWorld) {
		return "", fmt.Errorf("不正なワールドID形式です: %q", worldID)
	}
	script := fmt.Sprintf(`sudo docker run --rm -i \
		-e WORLD_ID=%q \
		-v minecraft-data:/data:ro \
		google/cloud-sdk:alpine sh -s << 'EOF'
set -e
cd /data/worlds
if [ ! -d "$WORLD_ID" ]; then
    echo "backup target directory not found: $WORLD_ID" >&2
    exit 1
fi
tar -czf - "$WORLD_ID" | gcloud storage cp - "gs://%s-minecraft-backup/world-data-${WORLD_ID}.tar.gz" --quiet
EOF`, trimmedWorld, projectID)
	return script, nil
}

// Batch commands into a single SSH execution with 0.3s pacing to avoid per-command SSH handshake overhead and console stdin pipe contention.

func executeOnlineBackupFlow() (string, error) {
	worldID := resolveBackupTargetWorldID()
	backupScript, err := buildWorldBackupScript(GCPProjectID, worldID)
	if err != nil {
		return "", err
	}

	// Freeze LevelDB compaction on disk during tar streaming so the archive snapshot is consistent.
	_, err = executeRemoteCommandWithTimeout("sudo docker exec minecraft-bedrock send-command \"save hold\"", 60*time.Second)
	if err != nil {
		return worldID, fmt.Errorf("failed to send save hold: %w", err)
	}

	time.Sleep(3 * time.Second)

	_, err = executeRemoteCommandWithTimeout(backupScript, 5*time.Minute)
	_, _ = executeRemoteCommandWithTimeout("sudo docker exec minecraft-bedrock send-command \"save resume\"", 60*time.Second)

	if err != nil {
		return worldID, fmt.Errorf("GCS バックアップ失敗: %w", err)
	}

	componentLogger("backup").Info("world backup uploaded", "bucket", GCPProjectID+"-minecraft-backup", "world", worldID, "object", "world-data-"+worldID+".tar.gz")
	return worldID, nil
}

func executeOfflineBackupSequence(dg *discordgo.Session) {
	cancelEmptyServerTimer()
	worldID := resolveBackupTargetWorldID()
	backupLogger := componentLogger("backup")
	gceLogger := componentLogger("gce")

	_, _ = executeRemoteCommandWithTimeout("sudo docker stop -t 10 minecraft-bedrock", 60*time.Second)
	// Remove the container on shutdown so Docker's --restart=always does not briefly start the old container on next boot before minecraft-startup.sh runs.
	_, _ = executeRemoteCommandWithTimeout("sudo docker rm -f minecraft-bedrock || true", 30*time.Second)
	stopLogStream()

	backupScript, err := buildWorldBackupScript(GCPProjectID, worldID)
	if err != nil {
		backupLogger.Error("failed to build offline backup script", "world", worldID, "err", err)
	} else if _, err := executeRemoteCommandWithTimeout(backupScript, 5*time.Minute); err != nil {
		backupLogger.Error("offline world backup failed", "bucket", GCPProjectID+"-minecraft-backup", "world", worldID, "err", err)
	} else {
		backupLogger.Info("offline world backup uploaded", "bucket", GCPProjectID+"-minecraft-backup", "world", worldID, "object", "world-data-"+worldID+".tar.gz")
	}

	stopCtx, stopCancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer stopCancel()
	if err := exec.CommandContext(stopCtx, "gcloud", "compute", "instances", "stop", InstanceName, "--zone="+Zone, "--quiet").Run(); err != nil {
		gceLogger.Error("failed to stop GCE instance", "instance", InstanceName, "zone", Zone, "err", err)
	} else {
		gceLogger.Info("GCE instance stopped", "instance", InstanceName, "zone", Zone, "world", worldID)
	}
	if dg != nil && NotificationChannel != "" {
		_, _ = dg.ChannelMessageSend(NotificationChannel, formatStopCompleteMessage(resolveWorldDisplayForID(worldID)))
	}
}

// executeFailClosedShutdown stops and removes the Bedrock container immediately
// so players cannot enter an unconfigured world. On startup failures,
// stopInstance should be true to also stop the GCE instance.
func executeFailClosedShutdown(stopInstance bool) {
	cancelEmptyServerTimer()
	logger := componentLogger("gce")
	logger.Error("initiating fail-closed shutdown", "stop_instance", stopInstance)

	_, _ = executeRemoteCommandWithTimeout("sudo docker stop -t 10 minecraft-bedrock || true", 60*time.Second)
	_, _ = executeRemoteCommandWithTimeout("sudo docker rm -f minecraft-bedrock || true", 30*time.Second)
	stopLogStream()

	if stopInstance {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer stopCancel()
		if err := exec.CommandContext(stopCtx, "gcloud", "compute", "instances", "stop", InstanceName, "--zone="+Zone, "--quiet").Run(); err != nil {
			logger.Error("failed to stop GCE instance during fail-closed shutdown", "instance", InstanceName, "err", err)
		}
	}
}

func executeRemoteCommandGetStdout(commandLine string) (string, error) {
	return executeRemoteCommandWithTimeout(commandLine, 60*time.Second)
}

func executeRemoteCommandWithTimeout(commandLine string, timeout time.Duration) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	var cmd *exec.Cmd
	if _, err := os.Stat(BotSSHKeyPath); err == nil {
		cmd = exec.CommandContext(ctx, "ssh",
			"-i", BotSSHKeyPath,
			"-o", "StrictHostKeyChecking=no",
			"-o", "UserKnownHostsFile=/dev/null",
			"-o", "ConnectTimeout=5",
			"bot@"+MinecraftInternalHost,
			commandLine,
		)
	} else {
		cmd = exec.CommandContext(ctx, "gcloud", "compute", "ssh", InstanceName,
			"--zone="+Zone,
			"--internal-ip",
			"--quiet",
			"--command="+commandLine,
		)
	}

	var stdoutBuf, stderrBuf strings.Builder
	cmd.Stdout = &stdoutBuf
	cmd.Stderr = &stderrBuf

	err := cmd.Run()
	if err != nil {
		return "", fmt.Errorf("error: %v, stderr: %s", err, stderrBuf.String())
	}
	return stdoutBuf.String(), nil
}

func isGCEInstanceRunning() bool {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if token, err := getGCEMetadataAccessToken(ctx, "http://metadata.google.internal"); err == nil {
		if status, _, err := fetchGCEInstanceStatusAndIP(ctx, "https://compute.googleapis.com", token, GCPProjectID, Zone, InstanceName); err == nil {
			return status == "RUNNING"
		}
	}

	cmd := exec.CommandContext(ctx, "gcloud", "compute", "instances", "describe", InstanceName,
		"--zone="+Zone, "--format=get(status)")
	out, err := cmd.Output()
	if err != nil {
		return false
	}
	return strings.TrimSpace(string(out)) == "RUNNING"
}

func syncOnlinePlayersDirect(dg *discordgo.Session) {
	_, err := executeRemoteCommandGetStdout("sudo docker exec minecraft-bedrock send-command list")
	if err != nil {
		return
	}
	time.Sleep(500 * time.Millisecond)
	logOut, err := executeRemoteCommandGetStdout("sudo docker logs --tail=5 minecraft-bedrock")
	if err != nil {
		return
	}

	lines := strings.Split(logOut, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if matches := regexListCount.FindStringSubmatch(lines[i]); len(matches) > 1 {
			var count int
			_, _ = fmt.Sscanf(matches[1], "%d", &count)
			PlayersMutex.Lock()
			CurrentPlayers = count
			var autoStopPtr *time.Time
			if count > 0 {
				cancelEmptyServerTimerLocked()
			} else {
				triggerEmptyServerTimerLocked(dg)
				if isTimerActive {
					t := emptyStartTime.Add(10 * time.Minute)
					autoStopPtr = &t
				}
			}
			PlayersMutex.Unlock()
			if globalPanelManager != nil {
				globalPanelManager.UpdateState(func(st *PanelState) {
					st.OnlinePlayers = count
					st.AutoStopAt = autoStopPtr
				})
				globalPanelManager.SyncPanel(dg, false)
			}
			componentLogger("stream").Info("online player count synced", "players", count)
			return
		}
	}
}
