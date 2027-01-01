package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"cloud.google.com/go/logging/logadmin"
	"github.com/bwmarrin/discordgo"
	"google.golang.org/api/iterator"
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

// Cloud Logging delivers GCE syslog entries as string textPayload and Docker/Fluentd entries as structured jsonPayload.
func extractCleanLogMessage(payload interface{}) string {
	var rawText string

	switch p := payload.(type) {
	case string:
		rawText = p
	case map[string]interface{}:
		if msg, ok := p["message"].(string); ok {
			rawText = msg
		} else if logStr, ok := p["log"].(string); ok {
			rawText = logStr
		} else {
			b, _ := json.Marshal(p)
			rawText = string(b)
		}
	default:
		rawText = fmt.Sprintf("%v", p)
	}

	trimmed := strings.TrimSpace(rawText)
	if matches := regexDockerPrefix.FindStringSubmatch(trimmed); len(matches) > 1 {
		return strings.TrimSpace(matches[1])
	}
	return trimmed
}

func handleCloudLogsCommand(s *discordgo.Session, i *discordgo.InteractionCreate, lines int, keyword string) {
	if lines <= 0 || lines > 30 {
		lines = 15
	}

	_ = s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseDeferredChannelMessageWithSource,
	})

	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		client, err := logadmin.NewClient(ctx, GCPProjectID)
		if err != nil {
			_, _ = s.FollowupMessageCreate(i.Interaction, true, &discordgo.WebhookParams{
				Content: fmt.Sprintf("❌ Cloud Logging クライアント初期化失敗: %v", err),
			})
			return
		}
		defer client.Close()

		filter := fmt.Sprintf(`resource.type="gce_instance" AND resource.labels.instance_id="%s"`, InstanceName)
		if keyword != "" {
			filter += fmt.Sprintf(` AND textPayload:"%s"`, keyword)
		}

		it := client.Entries(ctx, logadmin.Filter(filter), logadmin.NewestFirst())

		var logs []string
		for len(logs) < lines {
			entry, err := it.Next()
			if err == iterator.Done {
				break
			}
			if err != nil {
				componentLogger("discord").Error("cloud logging entry iteration failed", "err", err)
				break
			}

			msg := extractCleanLogMessage(entry.Payload)
			if msg == "" {
				continue
			}
			timestamp := entry.Timestamp.In(jstLocation).Format("2006-01-02 15:04:05")
			logs = append(logs, fmt.Sprintf("[%s] %s", timestamp, msg))
		}

		// logadmin.NewestFirst() fetches the most recent N entries; reverse them to display in chronological order.
		for l, r := 0, len(logs)-1; l < r; l, r = l+1, r-1 {
			logs[l], logs[r] = logs[r], logs[l]
		}

		logBlock := strings.Join(logs, "\n")
		if logBlock == "" {
			logBlock = "指定された条件に一致するログは見つかりませんでした。"
		} else if len(logBlock) > 3800 {
			logBlock = logBlock[len(logBlock)-3800:] + "\n...(文字数制限のため古いログを省略しました)"
		}

		title := fmt.Sprintf("📜 マインクラフト サーバーログ (直近 %d 行)", len(logs))
		if keyword != "" {
			title = fmt.Sprintf("📜 マインクラフト サーバーログ (絞り込み: \"%s\")", keyword)
		}

		_, _ = s.FollowupMessageCreate(i.Interaction, true, &discordgo.WebhookParams{
			Embeds: []*discordgo.MessageEmbed{
				{
					Title:       title,
					Description: fmt.Sprintf("```log\n%s\n```", logBlock),
					Color:       0x3498db,
					Footer: &discordgo.MessageEmbedFooter{
						Text: "Cloud Logging API | 全ログは GCP コンソールで検索可能",
					},
				},
			},
		})
	}()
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
			Data: &discordgo.InteractionResponseData{Content: "🚀 サーバー起動要求を送信しました。DNS更新およびワールド準備・ルール適用を行っています..."},
		})
		go func() {
			startCtx, startCancel := context.WithTimeout(context.Background(), 3*time.Minute)
			defer startCancel()
			cmdStart := exec.CommandContext(startCtx, "gcloud", "compute", "instances", "start", InstanceName, "--zone="+Zone, "--quiet")
			if err := cmdStart.Run(); err != nil {
				_, _ = s.ChannelMessageSend(i.ChannelID, fmt.Sprintf("❌ GCE 起動失敗: %v", err))
				return
			}

			ip, err := getMinecraftInstanceIP()
			if err != nil {
				_, _ = s.ChannelMessageSend(i.ChannelID, fmt.Sprintf("⚠️ インスタンス IP 取得失敗: %v", err))
				return
			}

			if err := updateMinecraftDNS(ip); err != nil {
				componentLogger("dns").Error("failed to update minecraft DNS record", "record", "minecraft.krmtn.org", "ip", ip, "err", err)
			}

			propagated := waitForDNSPropagation(ip, 30*time.Second)
			statusNote := "DNS 反映完了 ✅"
			if !propagated {
				statusNote = "DNS 伝播中 (数分かかる場合があります) ⏳"
			}

			resolvedWorld, gitOpsErr := applyGitOpsChanges()
			worldLabel := "kiseki"
			if resolvedWorld != nil {
				worldLabel = resolvedWorld.DisplayLabel()
			}
			ruleNote := "ワールドルール適用完了 ✅"
			if gitOpsErr != nil {
				ruleNote = fmt.Sprintf("ワールドルール適用エラー ⚠️ (%v)", gitOpsErr)
			}

			msg := fmt.Sprintf("%s 🟢 **マインクラフトサーバーの起動が完了しました！**\nワールド: %s (%s)\nサーバーアドレス: `minecraft.krmtn.org`\nIPアドレス: `%s` (%s)",
				callerMention, worldLabel, ruleNote, ip, statusNote)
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
				Data: &discordgo.InteractionResponseData{Content: "❌ コマンドが空です。"},
			})
			return
		}

		go func() {
			remoteCommand := fmt.Sprintf("sudo docker exec minecraft-bedrock send-command \"%s\"", cleanCmd)
			_, err := executeRemoteCommandGetStdout(remoteCommand)
			if err != nil {
				_ = s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
					Type: discordgo.InteractionResponseChannelMessageWithSource,
					Data: &discordgo.InteractionResponseData{
						Embeds: []*discordgo.MessageEmbed{
							{
								Title:       "💻 コマンド送信失敗",
								Description: fmt.Sprintf("実行者: %s\nコマンド: `%s`\nステータス: ❌ 送信失敗 (%v)", callerMention, cleanCmd, err),
								Color:       0xe74c3c,
							},
						},
					},
				})
				return
			}

			_ = s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
				Type: discordgo.InteractionResponseChannelMessageWithSource,
				Data: &discordgo.InteractionResponseData{
					Embeds: []*discordgo.MessageEmbed{
						{
							Title:       "💻 コマンド送信完了",
							Description: fmt.Sprintf("実行者: %s\nコマンド: `%s`\nステータス: ✅ サーバーへ正常に送信されました", callerMention, cleanCmd),
							Color:       0x3498db,
						},
					},
				},
			})
		}()

	case "logs":
		lines := 15
		keyword := ""
		if i.Type == discordgo.InteractionApplicationCommand {
			for _, opt := range i.ApplicationCommandData().Options {
				if opt.Name == "lines" {
					lines = int(opt.IntValue())
				} else if opt.Name == "query" {
					keyword = opt.StringValue()
				}
			}
		}
		handleCloudLogsCommand(s, i, lines, keyword)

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
