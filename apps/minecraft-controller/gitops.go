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
	"regexp"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

const (
	defaultRuleApplyMaxAttempts = 3
)

var (
	defaultRuleApplyRetryDelays = []time.Duration{3 * time.Second, 6 * time.Second}
	regexDifficultySet          = regexp.MustCompile(`(?i)set\s+(?:the\s+)?game\s+difficulty\s+to\s+([a-z0-9]+)`)
	regexGameruleSet            = regexp.MustCompile(`(?i)game\s+rule\s+([a-z0-9_]+)\s+has\s+been\s+updated\s+to\s+([a-z0-9_-]+)`)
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
	Rules    map[string]string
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

func (w *ResolvedWorldConfig) ShortLabel() string {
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
	return strings.Join(parts, " ")
}

func normalizeDifficulty(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "0", "p", "peaceful":
		return "peaceful"
	case "1", "e", "easy":
		return "easy"
	case "2", "n", "normal":
		return "normal"
	case "3", "h", "hard":
		return "hard"
	default:
		return strings.ToLower(strings.TrimSpace(raw))
	}
}

func normalizeRuleValue(key, raw string) string {
	if strings.EqualFold(key, "difficulty") {
		return normalizeDifficulty(raw)
	}
	return strings.ToLower(strings.TrimSpace(raw))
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

	rules := make(map[string]string, len(keys))
	for _, k := range keys {
		v := mergedSettings[k]
		valStr := fmt.Sprintf("%v", v)
		normKey := strings.ToLower(strings.TrimSpace(k))
		rules[normKey] = normalizeRuleValue(normKey, valStr)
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
		Rules:    rules,
	}, nil
}

func loadResolvedWorld() (*ResolvedWorldConfig, error) {
	yamlBytes, err := os.ReadFile(ConfigRepoDir + "/worlds.yaml")
	if err != nil {
		return nil, err
	}
	return resolveWorldConfig(yamlBytes)
}

// Batch commands into a single SSH execution with 0.3s pacing to avoid per-command SSH handshake overhead and console stdin pipe contention.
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

// buildApplyAndVerifyRulesScript records the current container log line count,
// sends all rule commands, waits briefly for Bedrock console output, and prints
// only the lines emitted during this attempt for read-back verification.
func buildApplyAndVerifyRulesScript(cmds []string) string {
	var lines []string
	lines = append(lines, "set -e")
	lines = append(lines, "START_LINE=$(sudo docker logs minecraft-bedrock 2>&1 | wc -l)")
	for idx, cmdStr := range cmds {
		if idx > 0 {
			lines = append(lines, "sleep 0.3")
		}
		lines = append(lines, fmt.Sprintf("sudo docker exec minecraft-bedrock send-command %q", cmdStr))
	}
	lines = append(lines, "sleep 1.5")
	lines = append(lines, "sudo docker logs minecraft-bedrock 2>&1 | tail -n +$((START_LINE + 1))")
	return strings.Join(lines, "\n")
}

func verifyRuleApplicationOutput(expectedRules map[string]string, output string) error {
	if len(expectedRules) == 0 {
		return nil
	}

	observed := make(map[string]string)
	for _, line := range strings.Split(output, "\n") {
		if m := regexDifficultySet.FindStringSubmatch(line); len(m) > 1 {
			observed["difficulty"] = normalizeDifficulty(m[1])
		}
		if m := regexGameruleSet.FindStringSubmatch(line); len(m) > 2 {
			ruleName := strings.ToLower(strings.TrimSpace(m[1]))
			observed[ruleName] = normalizeRuleValue(ruleName, m[2])
		}
	}

	var keys []string
	for k := range expectedRules {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var issues []string
	for _, k := range keys {
		want := normalizeRuleValue(k, expectedRules[k])
		got, ok := observed[k]
		if !ok {
			issues = append(issues, fmt.Sprintf("%s (not confirmed, expected %s)", k, want))
		} else if got != want {
			issues = append(issues, fmt.Sprintf("%s (got %s, expected %s)", k, got, want))
		}
	}

	if len(issues) > 0 {
		return fmt.Errorf("未反映・不一致ルール: %s", strings.Join(issues, ", "))
	}
	return nil
}

func truncateForLog(s string, maxLen int) string {
	trimmed := strings.TrimSpace(s)
	if maxLen <= 0 {
		return ""
	}
	runes := []rune(trimmed)
	if len(runes) <= maxLen {
		return trimmed
	}
	return string(runes[:maxLen]) + "...(truncated)"
}

func applyWorldRulesWithRetry(
	ctx context.Context,
	world *ResolvedWorldConfig,
	maxAttempts int,
	retryDelays []time.Duration,
	runner func(string) (string, error),
	onRetry func(attempt, maxAttempts int, err error),
) error {
	if world == nil {
		return fmt.Errorf("ワールド設定が nil です")
	}
	if maxAttempts <= 0 {
		maxAttempts = defaultRuleApplyMaxAttempts
	}

	script := buildApplyAndVerifyRulesScript(world.Commands)
	logger := componentLogger("gitops")
	var lastErr error

	for attempt := 1; attempt <= maxAttempts; attempt++ {
		out, err := runner(script)
		consoleOut := ""
		if err != nil {
			lastErr = fmt.Errorf("ルール送信エラー: %w", err)
		} else if verifyErr := verifyRuleApplicationOutput(world.Rules, out); verifyErr != nil {
			lastErr = verifyErr
			consoleOut = truncateForLog(out, 500)
		} else {
			logger.Info("world rules verified", "world", world.ID, "attempt", attempt, "rules_count", len(world.Rules))
			return nil
		}

		warnAttrs := []any{
			"world", world.ID,
			"attempt", attempt,
			"max_attempts", maxAttempts,
			"err", lastErr,
		}
		if consoleOut != "" {
			warnAttrs = append(warnAttrs, "console_output", consoleOut)
		}
		logger.Warn("world rule application attempt failed", warnAttrs...)

		if attempt < maxAttempts {
			if onRetry != nil {
				onRetry(attempt+1, maxAttempts, lastErr)
			}
			var delay time.Duration
			if attempt-1 < len(retryDelays) {
				delay = retryDelays[attempt-1]
			}
			if delay > 0 {
				select {
				case <-ctx.Done():
					return fmt.Errorf("ルール再適用がキャンセルされました (%v): %w", lastErr, ctx.Err())
				case <-time.After(delay):
				}
			}
		}
	}

	return fmt.Errorf("%d回試行しましたがワールドルールの反映を確認できませんでした: %w", maxAttempts, lastErr)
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

func shouldSwitchWorld(currentWorldID, targetWorldID string, lookupErr error) (bool, error) {
	if lookupErr != nil {
		return false, fmt.Errorf("現在のワールド確認に失敗しました: %w", lookupErr)
	}
	if currentWorldID == targetWorldID {
		return false, nil
	}
	return true, nil
}

func switchWorldIfNeeded(world *ResolvedWorldConfig, beforeSwitch func(prevWorldID string) error) (string, error) {
	currentWorldID, lookupErr := getServerPropertiesWorldIDWithErr()
	needSwitch, err := shouldSwitchWorld(currentWorldID, world.ID, lookupErr)
	if err != nil {
		return "", err
	}
	if !needSwitch {
		return "", nil
	}
	if beforeSwitch != nil {
		if err := beforeSwitch(currentWorldID); err != nil {
			return currentWorldID, err
		}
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
			_, _, _ = applyGitOpsChangesWithOptions(gitOpsApplyOptions{
				failClosedOnSwitch: true,
			})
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

type gitOpsApplyOptions struct {
	suppressSuccessNotify bool
	suppressErrorNotify   bool
	failClosedOnSwitch    bool
	isStartup             bool
	onRetry               func(attempt, maxAttempts int, err error)
}

func applyGitOpsChanges() (*ResolvedWorldConfig, error) {
	resolved, _, err := applyGitOpsChangesWithOptions(gitOpsApplyOptions{
		failClosedOnSwitch: true,
	})
	return resolved, err
}

func applyGitOpsChangesWithOptions(opts gitOpsApplyOptions) (*ResolvedWorldConfig, bool, error) {
	gitOpsMu.Lock()
	defer gitOpsMu.Unlock()

	repoDir := ConfigRepoDir

	if out, err := exec.Command("git", "-C", repoDir, "pull", "origin", "main").CombinedOutput(); err != nil {
		componentLogger("gitops").Warn("git pull returned error", "err", err, "output", strings.TrimSpace(string(out)))
	}

	yamlBytes, err := os.ReadFile(repoDir + "/worlds.yaml")
	if err != nil {
		componentLogger("gitops").Error("failed to read worlds.yaml", "err", err)
		if !opts.suppressErrorNotify {
			notifyGitOpsError(fmt.Sprintf("`worlds.yaml` の読み取りに失敗しました: %v", err))
		}
		return nil, false, err
	}

	resolvedWorld, err := resolveWorldConfig(yamlBytes)
	if err != nil {
		componentLogger("gitops").Error("world config validation failed", "err", err)
		if !opts.suppressErrorNotify {
			notifyGitOpsError(fmt.Sprintf("`worlds.yaml` の事前検証に失敗したため、設定の反映をスキップしました。\n**詳細**: %v", err))
		}
		return nil, false, err
	}

	if !isGCEInstanceRunning() {
		componentLogger("gitops").Info("skipping rule application because instance is stopped", "world", resolvedWorld.ID)
		if !opts.isStartup {
			notifyGitOpsInfo(formatSettingsDeferredMessage(resolvedWorld.ShortLabel()))
			if globalPanelManager != nil && !globalPanelManager.IsBusy() {
				globalPanelManager.UpdateState(func(st *PanelState) {
					st.WorldLabel = resolvedWorld.DisplayLabel()
					st.WorldLabelShort = resolvedWorld.ShortLabel()
				})
				globalPanelManager.SyncPanel(globalDiscordSession, false)
			}
		}
		return resolvedWorld, false, nil
	}

	if opts.isStartup {
		// Wait for SSH and google-startup-scripts.service to finish initial boot before checking server.properties
		// so a transient SSH failure does not trigger a spurious world switch / second startup script run.
		bootCtx, bootCancel := context.WithTimeout(context.Background(), 3*time.Minute)
		err := waitForBedrockServerReady(bootCtx, 3*time.Second, "")
		bootCancel()
		if err != nil {
			componentLogger("gitops").Error("initial bedrock server boot wait failed", "world", resolvedWorld.ID, "err", err)
			return resolvedWorld, false, err
		}
	}

	acquiredSwitchOp := false
	switchFailedClosed := false
	var switchResultErr error
	defer func() {
		if !acquiredSwitchOp || globalPanelManager == nil {
			return
		}
		if switchFailedClosed {
			globalPanelManager.FinishOperation(func(st *PanelState) {
				st.Phase = PhaseStopped
				st.WorldLabel = resolvedWorld.DisplayLabel()
				st.WorldLabelShort = resolvedWorld.ShortLabel()
				st.OnlinePlayers = 0
				st.ServerIP = ""
				st.AutoStopAt = nil
			})
			globalPanelManager.SyncPanel(globalDiscordSession, true)
			return
		}
		if switchResultErr == nil {
			globalPanelManager.FinishOperation(func(st *PanelState) {
				st.Phase = PhaseRunning
				st.WorldLabel = resolvedWorld.DisplayLabel()
				st.WorldLabelShort = resolvedWorld.ShortLabel()
			})
			globalPanelManager.SyncPanel(globalDiscordSession, true)
			return
		}
		globalPanelManager.EndOperation()
		refreshPanelStateFromLive(globalDiscordSession)
		globalPanelManager.SyncPanel(globalDiscordSession, true)
	}()

	var beforeSwitch func(prevWorldID string) error
	if !opts.isStartup && globalPanelManager != nil {
		beforeSwitch = func(prevWorldID string) error {
			detail := fmt.Sprintf("`%s` → %s へ切り替えています...", prevWorldID, resolvedWorld.ShortLabel())
			ok, busyOp := globalPanelManager.TryBeginOperation(PhaseSwitching, "ワールド切替", "設定リポジトリ更新", detail)
			if !ok {
				return fmt.Errorf("現在「%s」を実行中のためワールド切替をスキップしました", busyOp)
			}
			acquiredSwitchOp = true
			globalPanelManager.SyncPanel(globalDiscordSession, false)
			return nil
		}
	}

	previousWorldID, err := switchWorldIfNeeded(resolvedWorld, beforeSwitch)
	if err != nil {
		switchResultErr = err
		componentLogger("gitops").Error("world switch failed", "world", resolvedWorld.ID, "err", err)
		if !opts.suppressErrorNotify {
			notifyGitOpsError(fmt.Sprintf("ワールド %s への切り替えに失敗しました。\n**詳細**: %v", resolvedWorld.DisplayLabel(), err))
		}
		return resolvedWorld, false, err
	}
	switched := previousWorldID != ""
	if switched {
		notifyGitOpsInfo(formatWorldSwitchStartMessage(previousWorldID, resolvedWorld.DisplayLabel()))
	}

	// Bedrock drops console commands sent before "Server started.", and itzg resets difficulty to "easy" in server.properties on every container recreation.
	readyCtx, readyCancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer readyCancel()
	if err := waitForBedrockServerReady(readyCtx, 3*time.Second, resolvedWorld.ID); err != nil {
		switchResultErr = err
		componentLogger("gitops").Error("bedrock server readiness wait failed", "world", resolvedWorld.ID, "err", err)
		if switched && opts.failClosedOnSwitch && !opts.isStartup {
			switchFailedClosed = true
			executeFailClosedShutdown(false)
			if !opts.suppressErrorNotify {
				notifyGitOpsError(fmt.Sprintf("ワールド %s の起動完了待機中にエラーが発生したため、安全のためサーバーを自動停止しました。\n**詳細**: %v", resolvedWorld.DisplayLabel(), err))
			}
			return resolvedWorld, switched, err
		}
		if !opts.suppressErrorNotify {
			notifyGitOpsError(fmt.Sprintf("ワールド %s の起動完了待機中にエラーが発生しました。\n**詳細**: %v", resolvedWorld.DisplayLabel(), err))
		}
		return resolvedWorld, switched, err
	}

	onRetry := opts.onRetry
	if onRetry == nil && acquiredSwitchOp && globalPanelManager != nil {
		onRetry = func(attempt, maxAttempts int, _ error) {
			globalPanelManager.UpdateState(func(st *PanelState) {
				st.StatusDetail = fmt.Sprintf("ワールド設定を再適用中 (%d/%d)...", attempt, maxAttempts)
			})
			globalPanelManager.SyncPanel(globalDiscordSession, false)
		}
	}

	applyCtx, applyCancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer applyCancel()
	err = applyWorldRulesWithRetry(
		applyCtx,
		resolvedWorld,
		defaultRuleApplyMaxAttempts,
		defaultRuleApplyRetryDelays,
		func(script string) (string, error) {
			return executeRemoteCommandWithTimeout(script, 60*time.Second)
		},
		onRetry,
	)
	if err != nil {
		switchResultErr = err
		componentLogger("gitops").Error("world rule application failed after retries",
			"world", resolvedWorld.ID,
			"switched", switched,
			"is_startup", opts.isStartup,
			"err", err,
		)
		if opts.isStartup {
			// Startup handler performs full fail-closed shutdown (container + GCE instance).
			return resolvedWorld, switched, err
		}
		if switched && opts.failClosedOnSwitch {
			switchFailedClosed = true
			executeFailClosedShutdown(false)
			if !opts.suppressErrorNotify {
				notifyGitOpsError(fmt.Sprintf("ワールド %s の設定適用が3回連続で失敗したため、安全のためサーバーを自動停止しました。\n**詳細**: %v", resolvedWorld.DisplayLabel(), err))
			}
			return resolvedWorld, switched, err
		}
		// In-place Hot Reload failure: warn players in-game and alert Discord without disconnecting active sessions.
		_, _ = executeRemoteCommandWithTimeout(`sudo docker exec minecraft-bedrock send-command "say [WARNING] Failed to apply world rules. Please check Discord."`, 15*time.Second)
		if !opts.suppressErrorNotify {
			notifyGitOpsError(fmt.Sprintf("稼働中ワールド %s への設定適用が3回連続で失敗しました（プレイ中のため停止は行っていません）。ゲーム内に警告を送信しました。\n**詳細**: %v", resolvedWorld.DisplayLabel(), err))
		}
		return resolvedWorld, switched, err
	}

	componentLogger("gitops").Info("world rules applied", "world", resolvedWorld.ID, "world_name", resolvedWorld.Name)
	if !opts.suppressSuccessNotify {
		notifyGitOpsSuccess(resolvedWorld)
	}
	return resolvedWorld, switched, nil
}

type startupSteps struct {
	startInstance      func(ctx context.Context) error
	getIP              func() (string, error)
	applyRules         func() (*ResolvedWorldConfig, error)
	updateDNS          func(ip string) error
	waitDNS            func(ip string) bool
	failClosedShutdown func()
}

// runStartupSequence enforces fail-closed startup ordering: world rules are
// applied and verified BEFORE updating DNS. If rule verification fails, DNS is
// never updated and failClosedShutdown stops the server.
func runStartupSequence(ctx context.Context, steps startupSteps) (*ResolvedWorldConfig, string, bool, error) {
	if err := steps.startInstance(ctx); err != nil {
		return nil, "", false, fmt.Errorf("instance start failed: %w", err)
	}

	ip, err := steps.getIP()
	if err != nil {
		if steps.failClosedShutdown != nil {
			steps.failClosedShutdown()
		}
		return nil, "", false, fmt.Errorf("instance IP lookup failed: %w", err)
	}

	resolvedWorld, err := steps.applyRules()
	if err != nil {
		if steps.failClosedShutdown != nil {
			steps.failClosedShutdown()
		}
		return resolvedWorld, ip, false, err
	}

	if err := steps.updateDNS(ip); err != nil {
		componentLogger("dns").Error("failed to update minecraft DNS record", "record", "minecraft.krmtn.org", "ip", ip, "err", err)
	}

	propagated := steps.waitDNS(ip)
	return resolvedWorld, ip, propagated, nil
}

func notifyGitOpsError(reason string) {
	if globalDiscordSession != nil && NotificationChannel != "" {
		_, _ = globalDiscordSession.ChannelMessageSendEmbed(NotificationChannel, buildErrorEmbed("⚠️ ワールド設定のエラー", reason))
	}
}

func notifyGitOpsInfo(message string) {
	if globalDiscordSession != nil && NotificationChannel != "" {
		_, _ = globalDiscordSession.ChannelMessageSend(NotificationChannel, message)
	}
}

func notifyGitOpsSuccess(world *ResolvedWorldConfig) {
	if globalDiscordSession != nil && NotificationChannel != "" {
		worldLabel := "kiseki"
		if world != nil {
			worldLabel = world.ShortLabel()
		}
		_, _ = globalDiscordSession.ChannelMessageSend(NotificationChannel, formatSettingsAppliedMessage(worldLabel))
	}
}
