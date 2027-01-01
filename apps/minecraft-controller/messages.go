package main

import (
	"fmt"
	"strings"
	"time"

	"github.com/bwmarrin/discordgo"
)

const (
	PanelTitle             = "Minecraft Server"
	MinecraftServerAddress = "minecraft.krmtn.org"
	MinecraftServerPort    = 19132

	ColorRunning = 0x2ECC71
	ColorBusy    = 0xF1C40F
	ColorStopped = 0x95A5A6
	ColorError   = 0xE74C3C
	ColorInfo    = 0x3498DB
)

func formatStartupCompleteMessage(callerMention, worldLabel string, propagated bool) string {
	var parts []string
	if strings.TrimSpace(callerMention) != "" {
		parts = append(parts, strings.TrimSpace(callerMention))
	}
	parts = append(parts, fmt.Sprintf("🟢 サーバーを起動しました（%s / `%s`）", worldLabel, MinecraftServerAddress))
	msg := strings.Join(parts, " ")
	if !propagated {
		msg += "\n接続できない場合は 1 分ほど待ってから再試行してください。"
	}
	return msg
}

func buildStartupFailedEmbed(err error) *discordgo.MessageEmbed {
	description := fmt.Sprintf("ワールド設定の反映・確認に失敗したため、安全のためサーバーを自動停止しました。\n**詳細**: %v", err)
	if err != nil && strings.Contains(err.Error(), "instance start failed") {
		description = fmt.Sprintf("サーバーの起動処理に失敗しました。\n**詳細**: %v", err)
	}
	return &discordgo.MessageEmbed{
		Title:       "❌ サーバー起動を中止しました",
		Description: description,
		Color:       ColorError,
		Timestamp:   time.Now().Format(time.RFC3339),
	}
}

func formatStopCompleteMessage(worldLabel string) string {
	return fmt.Sprintf("🔴 サーバーを停止しました（%s・バックアップ済み）", worldLabel)
}

func formatPlayerJoinMessage(player string, count int) string {
	return fmt.Sprintf("📥 **%s** が参加しました（現在 %d人）", player, count)
}

func formatPlayerLeaveMessage(player string, count int) string {
	if count == 0 {
		return fmt.Sprintf("📤 **%s** が退出しました（現在 0人・10分後に自動停止）", player)
	}
	return fmt.Sprintf("📤 **%s** が退出しました（現在 %d人）", player, count)
}

func formatAutoStopStartMessage() string {
	return "⏱ 無人状態が続いたため自動停止を開始します..."
}

func formatBackupCompleteMessage(worldLabel string) string {
	return fmt.Sprintf("💾 バックアップを保存しました（%s）", worldLabel)
}

func formatSettingsAppliedMessage(worldLabel string) string {
	return fmt.Sprintf("⚙️ 設定を反映しました（%s）", worldLabel)
}

func formatSettingsDeferredMessage(worldLabel string) string {
	return fmt.Sprintf("ℹ️ 設定変更（%s）は次回起動時に反映されます。", worldLabel)
}

func formatWorldSwitchStartMessage(prevWorld, nextWorldLabel string) string {
	return fmt.Sprintf("🔄 ワールドを `%s` から %s へ切り替えます（旧ワールドのバックアップ済み）", prevWorld, nextWorldLabel)
}

func buildErrorEmbed(title, description string) *discordgo.MessageEmbed {
	return &discordgo.MessageEmbed{
		Title:       title,
		Description: description,
		Color:       ColorError,
		Timestamp:   time.Now().Format(time.RFC3339),
	}
}
