package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/bwmarrin/discordgo"
)

// discordgo's internal reconnect can transiently drop DataReady; wait for 3 consecutive failures before forcing Close/Open or exiting for systemd recovery.
func startDiscordWatchdog(dg *discordgo.Session, flushLogs func()) {
	ticker := time.NewTicker(1 * time.Minute)
	defer ticker.Stop()

	consecutiveFailures := 0
	for range ticker.C {
		healthy := dg != nil && dg.DataReady
		if healthy {
			if _, err := dg.User("@me"); err != nil {
				healthy = false
			}
		}

		if healthy {
			consecutiveFailures = 0
			continue
		}

		consecutiveFailures++
		if consecutiveFailures < 3 {
			componentLogger("watchdog").Warn("discord gateway check failed; waiting for auto-reconnect", "attempt", consecutiveFailures, "max_attempts", 3)
			continue
		}

		componentLogger("watchdog").Warn("discord gateway check failed; attempting explicit reconnect", "attempt", consecutiveFailures, "max_attempts", 3)
		_ = dg.Close()
		if err := dg.Open(); err != nil {
			componentLogger("watchdog").Error("discord gateway reconnect failed", "attempt", consecutiveFailures, "max_attempts", 3, "err", err)
			componentLogger("watchdog").Error("discord gateway remained disconnected after 3 checks; exiting for systemd restart")
			if flushLogs != nil {
				flushLogs()
			}
			os.Exit(1)
		} else {
			componentLogger("watchdog").Info("discord gateway reconnected")
			consecutiveFailures = 0
		}
	}
}

func sanitizeMinecraftCommand(cmd string) string {
	cmd = strings.TrimSpace(cmd)
	if strings.HasPrefix(cmd, "/") {
		cmd = strings.TrimPrefix(cmd, "/")
	}
	return cmd
}

func targetChannelID(fallback string) string {
	if NotificationChannel != "" {
		return NotificationChannel
	}
	return fallback
}

func callerDisplayLabel(i *discordgo.InteractionCreate) string {
	if i.Member != nil {
		if strings.TrimSpace(i.Member.Nick) != "" {
			return strings.TrimSpace(i.Member.Nick)
		}
		if i.Member.User != nil && strings.TrimSpace(i.Member.User.Username) != "" {
			return strings.TrimSpace(i.Member.User.Username)
		}
	}
	if i.User != nil && strings.TrimSpace(i.User.Username) != "" {
		return strings.TrimSpace(i.User.Username)
	}
	return "ユーザー"
}

func respondEphemeral(s *discordgo.Session, i *discordgo.InteractionCreate, content string) {
	_ = s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseChannelMessageWithSource,
		Data: &discordgo.InteractionResponseData{
			Content: content,
			Flags:   discordgo.MessageFlagsEphemeral,
		},
	})
}

func respondDeferredEphemeral(s *discordgo.Session, i *discordgo.InteractionCreate) {
	_ = s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseDeferredChannelMessageWithSource,
		Data: &discordgo.InteractionResponseData{
			Flags: discordgo.MessageFlagsEphemeral,
		},
	})
}

func followupEphemeral(s *discordgo.Session, i *discordgo.InteractionCreate, content string) {
	_, _ = s.FollowupMessageCreate(i.Interaction, true, &discordgo.WebhookParams{
		Content: content,
		Flags:   discordgo.MessageFlagsEphemeral,
	})
}

func interactionCreate(s *discordgo.Session, i *discordgo.InteractionCreate) {
	if i.Type != discordgo.InteractionApplicationCommand && i.Type != discordgo.InteractionMessageComponent {
		return
	}

	var actionName string
	var callerMention string
	if i.Member != nil && i.Member.User != nil {
		callerMention = fmt.Sprintf("<@%s>", i.Member.User.ID)
	} else if i.User != nil {
		callerMention = fmt.Sprintf("<@%s>", i.User.ID)
	}
	callerLabel := callerDisplayLabel(i)
	notifyCh := targetChannelID(i.ChannelID)

	if i.Type == discordgo.InteractionApplicationCommand {
		actionName = i.ApplicationCommandData().Name
	} else if i.Type == discordgo.InteractionMessageComponent {
		actionName = i.MessageComponentData().CustomID
	}

	if globalPanelManager == nil {
		globalPanelManager = newPanelManager(notifyCh)
	} else if NotificationChannel == "" {
		globalPanelManager.SetChannelID(i.ChannelID)
	}

	switch actionName {
	case "panel":
		respondEphemeral(s, i, "🎛️ パネルを最下部に表示しました。")
		go func() {
			if !globalPanelManager.IsBusy() {
				refreshPanelStateFromLive(s)
			}
			globalPanelManager.SyncPanel(s, true)
		}()

	case "start":
		ok, _, busyOp := globalPanelManager.TryBeginOperationFrom(PhaseStopped, PhaseStarting, "サーバー起動", callerLabel, "起動しています...")
		if !ok {
			if busyOp != "" {
				respondEphemeral(s, i, fmt.Sprintf("⏳ 現在「%s」を実行中です。完了までお待ちください。", busyOp))
			} else {
				respondEphemeral(s, i, "🟢 サーバーはすでに稼働中です（最新状態を確認するには 🔄 更新 を押してください）。")
			}
			return
		}
		respondEphemeral(s, i, "🚀 サーバーを起動しています...")
		go func() {
			globalPanelManager.SyncPanel(s, false)

			startCtx, startCancel := context.WithTimeout(context.Background(), 3*time.Minute)
			defer startCancel()

			resolvedWorld, ip, propagated, err := runStartupSequence(startCtx, startupSteps{
				startInstance: func(ctx context.Context) error {
					return exec.CommandContext(ctx, "gcloud", "compute", "instances", "start", InstanceName, "--zone="+Zone, "--quiet").Run()
				},
				getIP: getMinecraftInstanceIP,
				applyRules: func() (*ResolvedWorldConfig, error) {
					w, _, applyErr := applyGitOpsChangesWithOptions(gitOpsApplyOptions{
						suppressSuccessNotify: true,
						suppressErrorNotify:   true,
						failClosedOnSwitch:    true,
						isStartup:             true,
						onRetry: func(attempt, maxAttempts int, _ error) {
							globalPanelManager.UpdateState(func(st *PanelState) {
								st.StatusDetail = fmt.Sprintf("ワールド設定を再適用中 (%d/%d)...", attempt, maxAttempts)
							})
							globalPanelManager.SyncPanel(s, false)
						},
					})
					return w, applyErr
				},
				updateDNS: updateMinecraftDNS,
				waitDNS: func(targetIP string) bool {
					return waitForDNSPropagation(targetIP, 30*time.Second)
				},
				failClosedShutdown: func() {
					executeFailClosedShutdown(true)
				},
			})

			worldLabel, worldShort := resolveWorldLabels(resolvedWorld)
			if err != nil {
				cancelEmptyServerTimer()
				globalPanelManager.FinishOperation(func(st *PanelState) {
					st.Phase = PhaseStopped
					st.WorldLabel = worldLabel
					st.WorldLabelShort = worldShort
					st.OnlinePlayers = 0
					st.ServerIP = ""
					st.AutoStopAt = nil
				})
				_, _ = s.ChannelMessageSendEmbed(notifyCh, buildStartupFailedEmbed(err))
				globalPanelManager.SyncPanel(s, true)
				return
			}

			cancelEmptyServerTimer()
			globalPanelManager.FinishOperation(func(st *PanelState) {
				st.Phase = PhaseRunning
				st.WorldLabel = worldLabel
				st.WorldLabelShort = worldShort
				st.OnlinePlayers = 0
				st.ServerIP = ip
				st.AutoStopAt = nil
			})
			_, _ = s.ChannelMessageSend(notifyCh, formatStartupCompleteMessage(callerMention, worldShort, propagated))
			globalPanelManager.SyncPanel(s, true)
			go manageStreamLifecycle(s)
		}()

	case "stop":
		ok, _, busyOp := globalPanelManager.TryBeginOperationFrom(PhaseRunning, PhaseStopping, "サーバー停止", callerLabel, "バックアップして停止しています...")
		if !ok {
			if busyOp != "" {
				respondEphemeral(s, i, fmt.Sprintf("⏳ 現在「%s」を実行中です。完了までお待ちください。", busyOp))
			} else {
				respondEphemeral(s, i, "🔴 サーバーはすでに停止中です（最新状態を確認するには 🔄 更新 を押してください）。")
			}
			return
		}
		cancelEmptyServerTimer()
		respondEphemeral(s, i, "🛑 バックアップを取ってサーバーを停止しています...")
		go func() {
			globalPanelManager.SyncPanel(s, false)
			executeOfflineBackupSequence(s)
			globalPanelManager.FinishOperation(func(st *PanelState) {
				st.Phase = PhaseStopped
				st.OnlinePlayers = 0
				st.ServerIP = ""
				st.AutoStopAt = nil
			})
			globalPanelManager.SyncPanel(s, true)
		}()

	case "status", "refresh":
		respondDeferredEphemeral(s, i)
		go func() {
			if !globalPanelManager.IsBusy() {
				refreshPanelStateFromLive(s)
			}
			globalPanelManager.SyncPanel(s, false)

			st := globalPanelManager.GetState()
			switch st.Phase {
			case PhaseRunning:
				followupEphemeral(s, i, fmt.Sprintf("🟢 稼働中（%s / 現在 %d人）", st.WorldLabelShort, st.OnlinePlayers))
			case PhaseStarting:
				followupEphemeral(s, i, "🟡 サーバー起動中です。")
			case PhaseStopping:
				followupEphemeral(s, i, "🟡 サーバー停止中です。")
			case PhaseSwitching:
				followupEphemeral(s, i, "🟡 ワールド切替中です。")
			default:
				followupEphemeral(s, i, fmt.Sprintf("🔴 停止中（%s）", st.WorldLabelShort))
			}
		}()

	case "cmd":
		var rawCmd string
		if i.Type == discordgo.InteractionApplicationCommand {
			options := i.ApplicationCommandData().Options
			if len(options) > 0 {
				rawCmd = options[0].StringValue()
			}
		}

		cleanCmd := sanitizeMinecraftCommand(rawCmd)
		if cleanCmd == "" {
			respondEphemeral(s, i, "❌ コマンドが空です。")
			return
		}

		_ = s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
			Type: discordgo.InteractionResponseDeferredChannelMessageWithSource,
		})

		go func() {
			remoteCommand := fmt.Sprintf("sudo docker exec minecraft-bedrock send-command %q", cleanCmd)
			_, err := executeRemoteCommandGetStdout(remoteCommand)
			if err != nil {
				_, _ = s.FollowupMessageCreate(i.Interaction, true, &discordgo.WebhookParams{
					Embeds: []*discordgo.MessageEmbed{
						{
							Title:       "💻 コマンド送信失敗",
							Description: fmt.Sprintf("実行者: %s\nコマンド: `%s`\nエラー: %v", callerMention, cleanCmd, err),
							Color:       ColorError,
						},
					},
				})
				return
			}

			_, _ = s.FollowupMessageCreate(i.Interaction, true, &discordgo.WebhookParams{
				Embeds: []*discordgo.MessageEmbed{
					{
						Title:       "💻 コマンド送信完了",
						Description: fmt.Sprintf("実行者: %s\nコマンド: `%s`", callerMention, cleanCmd),
						Color:       ColorInfo,
					},
				},
			})
		}()

	case "backup":
		if globalPanelManager.IsBusy() {
			respondEphemeral(s, i, "⏳ 別の処理を実行中です。完了までお待ちください。")
			return
		}
		respondDeferredEphemeral(s, i)
		go func() {
			if !isGCEInstanceRunning() {
				followupEphemeral(s, i, "❌ サーバーが停止しているためバックアップを実行できません。")
				return
			}
			worldID, err := executeOnlineBackupFlow()
			if err != nil {
				followupEphemeral(s, i, fmt.Sprintf("❌ バックアップに失敗しました: %v", err))
				return
			}
			worldLabel := resolveWorldDisplayForID(worldID)
			_, _ = s.ChannelMessageSend(notifyCh, formatBackupCompleteMessage(worldLabel))
			followupEphemeral(s, i, "✅ バックアップが完了しました。")
		}()
	}
}
