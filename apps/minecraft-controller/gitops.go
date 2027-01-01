package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"sort"
	"strings"
	"time"

	"github.com/bwmarrin/discordgo"
	"gopkg.in/yaml.v3"
)

type WorldEntry struct {
	ID       string                 `yaml:"id"`
	Name     string                 `yaml:"name"`
	Emoji    string                 `yaml:"emoji"`
	Settings map[string]interface{} `yaml:"settings"`
}

type WorldConfig struct {
	ActiveWorld string `yaml:"active_world"`
	Defaults    struct {
		Settings map[string]interface{} `yaml:"settings"`
	} `yaml:"defaults"`
	Worlds []WorldEntry `yaml:"worlds"`
}

type ResolvedWorldConfig struct {
	ID       string
	Name     string
	Emoji    string
	Seed     string
	Commands []string
}

func (w *ResolvedWorldConfig) DisplayLabel() string {
	if w == nil {
		return "kiseki"
	}
	var parts []string
	if strings.TrimSpace(w.Emoji) != "" {
		parts = append(parts, strings.TrimSpace(w.Emoji))
	}
	if strings.TrimSpace(w.Name) != "" {
		parts = append(parts, strings.TrimSpace(w.Name))
	}
	if len(parts) == 0 {
		return w.ID
	}
	return fmt.Sprintf("%s (`%s`)", strings.Join(parts, " "), w.ID)
}

func parseWorldConfig(yamlBytes []byte) (*WorldConfig, error) {
	var config WorldConfig
	if err := yaml.Unmarshal(yamlBytes, &config); err != nil {
		return nil, fmt.Errorf("worlds.yaml パースエラー: %w", err)
	}

	if len(config.Worlds) == 0 {
		return nil, fmt.Errorf("worlds.yaml にワールド定義が存在しません")
	}

	if config.Defaults.Settings == nil {
		return nil, fmt.Errorf("defaults.settings が定義されていません")
	}

	for _, w := range config.Worlds {
		if !regexValidWorldID.MatchString(w.ID) {
			return nil, fmt.Errorf("不正なワールドID形式です: %q", w.ID)
		}
	}

	config.ActiveWorld = strings.TrimSpace(config.ActiveWorld)
	if config.ActiveWorld == "" {
		return nil, fmt.Errorf("active_world が定義されていません")
	}
	if config.findWorld(config.ActiveWorld) == nil {
		return nil, fmt.Errorf("active_world %q が worlds に定義されていません", config.ActiveWorld)
	}

	return &config, nil
}

func (c *WorldConfig) findWorld(id string) *WorldEntry {
	for i := range c.Worlds {
		if c.Worlds[i].ID == id {
			return &c.Worlds[i]
		}
	}
	return nil
}

func resolveWorldConfig(yamlBytes []byte) (*ResolvedWorldConfig, error) {
	config, err := parseWorldConfig(yamlBytes)
	if err != nil {
		return nil, err
	}
	targetWorld := config.findWorld(config.ActiveWorld)

	// Require every world setting key (except seed) to have a baseline in defaults.settings
	// so removed keys revert to defaults instead of drifting in level.dat.
	var missingKeys []string
	for key := range targetWorld.Settings {
		if key == "seed" {
			continue
		}
		if _, ok := config.Defaults.Settings[key]; !ok {
			missingKeys = append(missingKeys, key)
		}
	}

	if len(missingKeys) > 0 {
		sort.Strings(missingKeys)
		return nil, fmt.Errorf("defaults.settings に未定義のキーが存在します: %s", strings.Join(missingKeys, ", "))
	}

	mergedSettings := make(map[string]interface{})
	for k, v := range config.Defaults.Settings {
		mergedSettings[k] = v
	}
	var seedStr string
	for k, v := range targetWorld.Settings {
		if k == "seed" {
			if v != nil {
				seedStr = strings.TrimSpace(fmt.Sprintf("%v", v))
			}
			continue
		}
		mergedSettings[k] = v
	}

	var cmds []string
	var keys []string
	for k := range mergedSettings {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	for _, k := range keys {
		v := mergedSettings[k]
		if k == "difficulty" {
			cmds = append(cmds, fmt.Sprintf("difficulty %v", v))
		} else {
			cmds = append(cmds, fmt.Sprintf("gamerule %s %v", k, v))
		}
	}

	return &ResolvedWorldConfig{
		ID:       targetWorld.ID,
		Name:     targetWorld.Name,
		Emoji:    targetWorld.Emoji,
		Seed:     seedStr,
		Commands: cmds,
	}, nil
}

func loadResolvedWorld() (*ResolvedWorldConfig, error) {
	yamlBytes, err := os.ReadFile(ConfigRepoDir + "/worlds.yaml")
	if err != nil {
		return nil, err
	}
	return resolveWorldConfig(yamlBytes)
}

// Prefer server.properties over worlds.yaml so backups target the world actually mounted on disk even before a pending world switch is applied.

func buildBatchSendCommandScript(cmds []string) string {
	var lines []string
	lines = append(lines, "set -e")
	for idx, cmdStr := range cmds {
		if idx > 0 {
			lines = append(lines, "sleep 0.3")
		}
		lines = append(lines, fmt.Sprintf("sudo docker exec minecraft-bedrock send-command %q", cmdStr))
	}
	return strings.Join(lines, "\n")
}

// Wait for google-startup-scripts.service to finish first so commands are not sent to a stale --restart=always container that minecraft-startup.sh is about to stop and recreate.
func checkBedrockServerReadyScript(expectedWorldID string) string {
	worldCheck := ""
	if strings.TrimSpace(expectedWorldID) != "" {
		worldCheck = fmt.Sprintf(`
CUR_WORLD=$(sudo docker exec minecraft-bedrock sh -c 'grep "^level-name=" /data/server.properties 2>/dev/null | tail -n 1 | cut -d= -f2- | tr -d "\r[:space:]"' 2>/dev/null || true)
if [ "$CUR_WORLD" != %q ]; then
    echo "WAITING:world_mismatch=$CUR_WORLD"
    exit 0
fi`, strings.TrimSpace(expectedWorldID))
	}

	return fmt.Sprintf(`STATE=$(systemctl show -p ActiveState --value google-startup-scripts.service 2>/dev/null || echo "unknown")
MONO=$(systemctl show -p ExecMainStartTimestampMonotonic --value google-startup-scripts.service 2>/dev/null || echo "0")
if [ "$STATE" != "inactive" ] || [ "${MONO:-0}" = "0" ]; then
    echo "WAITING:startup_state=${STATE},mono=${MONO}"
    exit 0
fi
RUNNING=$(sudo docker inspect -f '{{.State.Running}}' minecraft-bedrock 2>/dev/null || echo "false")
if [ "$RUNNING" != "true" ]; then
    echo "WAITING:container_running=${RUNNING}"
    exit 0
fi%s
if sudo docker logs minecraft-bedrock 2>&1 | grep -q "Server started."; then
    echo "READY"
else
    echo "WAITING:world_loading"
fi`, worldCheck)
}

func waitForBedrockServerReadyWithRunner(ctx context.Context, pollInterval time.Duration, expectedWorldID string, runner func(string) (string, error)) error {
	script := checkBedrockServerReadyScript(expectedWorldID)
	var lastStatus string
	for {
		out, err := runner(script)
		trimmed := strings.TrimSpace(out)
		if err == nil && strings.Contains(trimmed, "READY") {
			return nil
		}
		if err != nil {
			lastStatus = err.Error()
		} else {
			lastStatus = trimmed
		}

		select {
		case <-ctx.Done():
			return fmt.Errorf("Bedrockサーバー準備待機タイムアウト (%s): %w", lastStatus, ctx.Err())
		case <-time.After(pollInterval):
		}
	}
}

func waitForBedrockServerReady(ctx context.Context, pollInterval time.Duration, expectedWorldID string) error {
	return waitForBedrockServerReadyWithRunner(ctx, pollInterval, expectedWorldID, func(cmd string) (string, error) {
		return executeRemoteCommandWithTimeout(cmd, 15*time.Second)
	})
}

// Delegate container recreation and GCS restore to google_metadata_script_runner startup so world switching shares the exact same boot path as instance startup.
func buildWorldSwitchScript(world *ResolvedWorldConfig) (string, error) {
	if world == nil || !regexValidWorldID.MatchString(world.ID) {
		return "", fmt.Errorf("不正なワールドIDです")
	}
	if !regexValidWorldSeed.MatchString(world.Seed) {
		return "", fmt.Errorf("不正なシード値形式です: %q", world.Seed)
	}
	script := fmt.Sprintf(`set -e
sudo docker run --rm -v minecraft-data:/data alpine sh -c 'sed -i -e "s/^level-name=.*/level-name=%s/" -e "s/^level-seed=.*/level-seed=%s/" /data/server.properties'
sudo docker rm -f minecraft-bedrock || true
sudo google_metadata_script_runner startup`, world.ID, world.Seed)
	return script, nil
}

func switchWorldIfNeeded(world *ResolvedWorldConfig) (string, error) {
	currentWorldID := getServerPropertiesWorldID()
	if currentWorldID == world.ID {
		return "", nil
	}
	componentLogger("gitops").Info("switching active world", "from", currentWorldID, "to", world.ID)

	_, _ = executeRemoteCommandWithTimeout("sudo docker stop -t 10 minecraft-bedrock || true", 60*time.Second)

	// Abort the switch if backing up the previous world fails, preventing GCS from holding a stale archive when the world is later restored.
	if currentWorldID != "" {
		backupScript, err := buildWorldBackupScript(GCPProjectID, currentWorldID)
		if err != nil {
			return currentWorldID, err
		}
		if _, err := executeRemoteCommandWithTimeout(backupScript, 5*time.Minute); err != nil {
			return currentWorldID, fmt.Errorf("切り替え前の旧ワールド (%s) バックアップに失敗したため切り替えを中断しました: %w", currentWorldID, err)
		}
		componentLogger("gitops").Info("previous world backup completed", "world", currentWorldID)
	}

	switchScript, err := buildWorldSwitchScript(world)
	if err != nil {
		return currentWorldID, err
	}
	if _, err := executeRemoteCommandWithTimeout(switchScript, 5*time.Minute); err != nil {
		return currentWorldID, fmt.Errorf("ワールド (%s) への切り替えに失敗しました: %w", world.ID, err)
	}
	return currentWorldID, nil
}

func startWebhookServer() {
	http.HandleFunc("/webhook", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
			return
		}

		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1024*1024))
		if err != nil {
			http.Error(w, "Bad Request", http.StatusBadRequest)
			return
		}

		if WebhookSecret != "" {
			signature := r.Header.Get("X-Hub-Signature-256")
			if !verifyHMACSignature(body, signature, WebhookSecret) {
				http.Error(w, "Unauthorized", http.StatusUnauthorized)
				return
			}
		}

		go func() {
			componentLogger("webhook").Info("config repository webhook received; starting hot reload")
			_, _ = applyGitOpsChanges()
		}()

		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("OK"))
	})

	port := os.Getenv("WEBHOOK_PORT")
	if port == "" {
		port = "80"
	}

	componentLogger("webhook").Info("webhook server started", "port", port)
	if err := http.ListenAndServe(":"+port, nil); err != nil {
		componentLogger("webhook").Error("webhook server error", "err", err)
	}
}

func verifyHMACSignature(body []byte, signature, secret string) bool {
	if !strings.HasPrefix(signature, "sha256=") {
		return false
	}
	expectedMAC := hmac.New(sha256.New, []byte(secret))
	expectedMAC.Write(body)
	expectedSig := "sha256=" + hex.EncodeToString(expectedMAC.Sum(nil))
	return hmac.Equal([]byte(signature), []byte(expectedSig))
}

func applyGitOpsChanges() (*ResolvedWorldConfig, error) {
	gitOpsMu.Lock()
	defer gitOpsMu.Unlock()

	repoDir := ConfigRepoDir

	if out, err := exec.Command("git", "-C", repoDir, "pull", "origin", "main").CombinedOutput(); err != nil {
		componentLogger("gitops").Warn("git pull returned error", "err", err, "output", strings.TrimSpace(string(out)))
	}

	yamlBytes, err := os.ReadFile(repoDir + "/worlds.yaml")
	if err != nil {
		componentLogger("gitops").Error("failed to read worlds.yaml", "err", err)
		notifyGitOpsError(fmt.Sprintf("`worlds.yaml` の読み取りに失敗しました: %v", err))
		return nil, err
	}

	resolvedWorld, err := resolveWorldConfig(yamlBytes)
	if err != nil {
		componentLogger("gitops").Error("world config validation failed", "err", err)
		notifyGitOpsError(fmt.Sprintf("`worlds.yaml` の事前検証に失敗したため、設定の反映をスキップしました。\n**エラー内容**: %v", err))
		return nil, err
	}

	if !isGCEInstanceRunning() {
		componentLogger("gitops").Info("skipping rule application because instance is stopped", "world", resolvedWorld.ID)
		notifyGitOpsInfo(fmt.Sprintf("サーバー停止中のため、`worlds.yaml` の変更（有効ワールド: %s）は次回起動時に反映されます。現在のワールドと異なる場合は起動後に切り替えが行われます。", resolvedWorld.DisplayLabel()))
		return resolvedWorld, nil
	}

	previousWorldID, err := switchWorldIfNeeded(resolvedWorld)
	if err != nil {
		componentLogger("gitops").Error("world switch failed", "world", resolvedWorld.ID, "err", err)
		notifyGitOpsError(fmt.Sprintf("ワールド %s への切り替えに失敗しました。\n**エラー内容**: %v", resolvedWorld.DisplayLabel(), err))
		return resolvedWorld, err
	}
	if previousWorldID != "" {
		notifyGitOpsInfo(fmt.Sprintf("ワールドを `%s` から %s へ切り替えます（旧ワールドのバックアップ済み）。", previousWorldID, resolvedWorld.DisplayLabel()))
	}

	// Bedrock drops console commands sent before "Server started.", and itzg resets difficulty to "easy" in server.properties on every container recreation.
	readyCtx, readyCancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer readyCancel()
	if err := waitForBedrockServerReady(readyCtx, 3*time.Second, resolvedWorld.ID); err != nil {
		componentLogger("gitops").Error("bedrock server readiness wait failed", "world", resolvedWorld.ID, "err", err)
		notifyGitOpsError(fmt.Sprintf("ワールド %s の起動完了待機中にエラーが発生しました。\n**エラー内容**: %v", resolvedWorld.DisplayLabel(), err))
		return resolvedWorld, err
	}

	batchScript := buildBatchSendCommandScript(resolvedWorld.Commands)
	if _, err := executeRemoteCommandWithTimeout(batchScript, 60*time.Second); err != nil {
		componentLogger("gitops").Error("failed to send rule batch commands", "world", resolvedWorld.ID, "err", err)
		notifyGitOpsError(fmt.Sprintf("ワールド %s へのゲーム内ルール適用に失敗しました。\n**エラー内容**: %v", resolvedWorld.DisplayLabel(), err))
		return resolvedWorld, err
	}

	componentLogger("gitops").Info("world rules applied", "world", resolvedWorld.ID, "world_name", resolvedWorld.Name)
	notifyGitOpsSuccess(resolvedWorld)
	return resolvedWorld, nil
}

func notifyGitOpsError(reason string) {
	if globalDiscordSession != nil && NotificationChannel != "" {
		embed := &discordgo.MessageEmbed{
			Title:       "⚠️ GitOps 設定検証・適用エラー",
			Description: reason,
			Color:       0xE74C3C,
			Timestamp:   time.Now().Format(time.RFC3339),
		}
		_, _ = globalDiscordSession.ChannelMessageSendEmbed(NotificationChannel, embed)
	}
}

func notifyGitOpsInfo(message string) {
	if globalDiscordSession != nil && NotificationChannel != "" {
		_, _ = globalDiscordSession.ChannelMessageSend(NotificationChannel, "🔄 "+message)
	}
}

func notifyGitOpsSuccess(world *ResolvedWorldConfig) {
	if globalDiscordSession != nil && NotificationChannel != "" {
		worldLabel := "kiseki"
		if world != nil {
			worldLabel = world.DisplayLabel()
		}
		embed := &discordgo.MessageEmbed{
			Title:       "✅ GitOps 設定適用完了",
			Description: fmt.Sprintf("ワールド %s のゲーム内設定を稼働中サーバーへ適用しました。", worldLabel),
			Color:       0x2ECC71,
			Timestamp:   time.Now().Format(time.RFC3339),
		}
		_, _ = globalDiscordSession.ChannelMessageSendEmbed(NotificationChannel, embed)
	}
}
