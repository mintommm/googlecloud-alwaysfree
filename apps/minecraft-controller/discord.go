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
func startDiscordWatchdog(dg *discordgo.Session) {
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

	if i.Type == discordgo.InteractionApplicationCommand {
		actionName = i.ApplicationCommandData().Name
	} else if i.Type == discordgo.InteractionMessageComponent {
		actionName = i.MessageComponentData().CustomID
	}

	switch actionName {
	case "panel":
		_ = s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
			Type: discordgo.InteractionResponseChannelMessageWithSource,
			Data: &discordgo.InteractionResponseData{
				Content: "🎛️ **マインクラフトサーバー 遠隔制御パネル**\n以下のボタンからインスタンスおよびプロセスの状態を操作できます。",
				Components: []discordgo.MessageComponent{
					discordgo.ActionsRow{
						Components: []discordgo.MessageComponent{
							discordgo.Button{
								Label:    "サーバー起動",
								Style:    discordgo.SuccessButton,
								CustomID: "start",
							},
							discordgo.Button{
								Label:    "サーバー停止",
								Style:    discordgo.DangerButton,
								CustomID: "stop",
							},
							discordgo.Button{
								Label:    "ステータス確認",
								Style:    discordgo.PrimaryButton,
								CustomID: "status",
							},
						},
					},
				},
			},
		})

	case "start":
		_ = s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
			Type: discordgo.InteractionResponseChannelMessageWithSource,
			Data: &discordgo.InteractionResponseData{Content: "🚀 サーバー起動要求を送信しました。ワールド準備・ルール検証後に DNS を更新します..."},
		})
		go func() {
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

			if err != nil {
				_, _ = s.ChannelMessageSendEmbed(i.ChannelID, &discordgo.MessageEmbed{
					Title:       "❌ サーバー起動を中止しました",
					Description: fmt.Sprintf("ワールドルールの検証・適用を3回試行しましたが失敗したため、安全のためサーバーを自動停止しました（DNS は更新していません）。\n**詳細**: %v", err),
					Color:       0xE74C3C,
					Timestamp:   time.Now().Format(time.RFC3339),
				})
				return
			}

			worldLabel := "kiseki"
			if resolvedWorld != nil {
				worldLabel = resolvedWorld.DisplayLabel()
			}
			statusNote := "DNS 反映完了 ✅"
			if !propagated {
				statusNote = "DNS 伝播中 (最大1分ほどかかる場合があります) ⏳"
			}

			msg := fmt.Sprintf("%s 🟢 **マインクラフトサーバーの起動が完了しました！**\nワールド: %s (ルール検証完了 ✅)\nサーバーアドレス: `minecraft.krmtn.org`\nIPアドレス: `%s` (%s)",
				callerMention, worldLabel, ip, statusNote)
			_, _ = s.ChannelMessageSend(i.ChannelID, msg)
			go manageStreamLifecycle(s)
		}()

	case "stop":
		_ = s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
			Type: discordgo.InteractionResponseChannelMessageWithSource,
			Data: &discordgo.InteractionResponseData{Content: "🛑 サーバーのシャットダウン処理を実行します..."},
		})
		go func() {
			executeOfflineBackupSequence(s)
		}()

	case "status":
		_ = s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
			Type: discordgo.InteractionResponseChannelMessageWithSource,
			Data: &discordgo.InteractionResponseData{Content: "現在のサーバー状態を確認中..."},
		})
		go func() {
			worldLabel := "kiseki"
			if resolved, err := loadResolvedWorld(); err == nil {
				worldLabel = resolved.DisplayLabel()
			}
			if !isGCEInstanceRunning() {
				_, _ = s.ChannelMessageSend(i.ChannelID, fmt.Sprintf("🔴 GCEインスタンス状態: **TERMINATED** (停止中)\n🗺️ 設定ワールド: %s", worldLabel))
				return
			}
			PlayersMutex.Lock()
			count := CurrentPlayers
			PlayersMutex.Unlock()
			_, _ = s.ChannelMessageSend(i.ChannelID, fmt.Sprintf("🟢 GCEインスタンス状態: **RUNNING** (稼働中)\n🗺️ 有効ワールド: %s\n👥 オンラインプレイヤー数: **%d人**", worldLabel, count))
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
			_ = s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
				Type: discordgo.InteractionResponseChannelMessageWithSource,
				Data: &discordgo.InteractionResponseData{
					Content: "❌ コマンドが空です。",
					Flags:   discordgo.MessageFlagsEphemeral,
				},
			})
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
							Color:       0xe74c3c,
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
						Color:       0x3498db,
					},
				},
			})
		}()

	case "backup":
		_ = s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
			Type: discordgo.InteractionResponseChannelMessageWithSource,
			Data: &discordgo.InteractionResponseData{Content: "💾 バックアップを開始します..."},
		})
		go func() {
			if !isGCEInstanceRunning() {
				_, _ = s.ChannelMessageSend(i.ChannelID, "❌ サーバーが停止しているためバックアップを実行できません。")
				return
			}
			worldID, err := executeOnlineBackupFlow()
			if err != nil {
				_, _ = s.ChannelMessageSend(i.ChannelID, fmt.Sprintf("❌ バックアップ失敗: %v", err))
				return
			}
			_, _ = s.ChannelMessageSend(i.ChannelID, fmt.Sprintf("✅ **手動バックアップ完了**\n最新ワールドデータ (`world-data-%s.tar.gz`) を GCS (`gs://%s-minecraft-backup`) へ保存しました。", worldID, GCPProjectID))
		}()
	}
}
