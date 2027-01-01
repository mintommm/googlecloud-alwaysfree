package main

import (
	"strings"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
)

func TestBuildPanelMessage(t *testing.T) {
	extractButtons := func(t *testing.T, components []discordgo.MessageComponent) map[string]discordgo.Button {
		t.Helper()
		if len(components) != 1 {
			t.Fatalf("expected 1 ActionsRow, got %d", len(components))
		}
		row, ok := components[0].(discordgo.ActionsRow)
		if !ok {
			t.Fatalf("expected discordgo.ActionsRow, got %T", components[0])
		}
		btns := make(map[string]discordgo.Button, len(row.Components))
		for _, comp := range row.Components {
			btn, ok := comp.(discordgo.Button)
			if !ok {
				t.Fatalf("expected discordgo.Button, got %T", comp)
			}
			btns[btn.CustomID] = btn
		}
		return btns
	}

	t.Run("Stopped", func(t *testing.T) {
		embed, comps := BuildPanelMessage(PanelState{
			Phase:      PhaseStopped,
			WorldLabel: "🌍 Main World (`kiseki`)",
			ServerIP:   "34.84.126.40",
		})
		if embed.Title != "Minecraft Server" {
			t.Errorf("Title = %q, want %q", embed.Title, "Minecraft Server")
		}
		if embed.Color != ColorStopped {
			t.Errorf("Color = %#x, want %#x", embed.Color, ColorStopped)
		}
		if embed.Footer == nil || strings.Contains(embed.Footer.Text, "34.84.126.40") {
			t.Errorf("stopped footer must not expose IP, got %+v", embed.Footer)
		}
		btns := extractButtons(t, comps)
		if btns["start"].Disabled {
			t.Errorf("start button should be enabled when stopped")
		}
		if !btns["stop"].Disabled || !btns["backup"].Disabled {
			t.Errorf("stop and backup buttons should be disabled when stopped")
		}
		if btns["refresh"].Disabled {
			t.Errorf("refresh button should be enabled when stopped")
		}
	})

	t.Run("RunningWithIPAndAutoStopCountdown", func(t *testing.T) {
		autoStop := time.Date(2027, 1, 1, 3, 15, 0, 0, time.UTC) // 12:15 JST
		embed, comps := BuildPanelMessage(PanelState{
			Phase:         PhaseRunning,
			WorldLabel:    "🌍 Main World (`kiseki`)",
			OnlinePlayers: 0,
			ServerIP:      "34.84.126.40",
			AutoStopAt:    &autoStop,
		})
		if embed.Color != ColorRunning {
			t.Errorf("Color = %#x, want %#x", embed.Color, ColorRunning)
		}
		if embed.Footer == nil || embed.Footer.Text != "minecraft.krmtn.org:19132 | IP: 34.84.126.40" {
			t.Errorf("Footer = %+v, want minecraft.krmtn.org:19132 | IP: 34.84.126.40", embed.Footer)
		}
		foundCountdown := false
		for _, f := range embed.Fields {
			if f.Name == "プレイヤー" && strings.Contains(f.Value, "12:15 JST 自動停止予定") {
				foundCountdown = true
			}
		}
		if !foundCountdown {
			t.Errorf("expected auto-stop countdown in player field, got %+v", embed.Fields)
		}
		btns := extractButtons(t, comps)
		if !btns["start"].Disabled {
			t.Errorf("start button should be disabled when running")
		}
		if btns["stop"].Disabled || btns["backup"].Disabled || btns["refresh"].Disabled {
			t.Errorf("stop, backup, and refresh buttons should be enabled when running")
		}
	})

	for _, phase := range []ServerPhase{PhaseStarting, PhaseStopping, PhaseSwitching} {
		t.Run("Busy_"+string(phase), func(t *testing.T) {
			embed, comps := BuildPanelMessage(PanelState{
				Phase:        phase,
				WorldLabel:   "🌍 Main World (`kiseki`)",
				ServerIP:     "34.84.126.40",
				ActorLabel:   "alice",
				StatusDetail: "処理中...",
			})
			if embed.Color != ColorBusy {
				t.Errorf("Color = %#x, want %#x", embed.Color, ColorBusy)
			}
			if embed.Footer == nil || strings.Contains(embed.Footer.Text, "34.84.126.40") {
				t.Errorf("busy footer must not expose IP, got %+v", embed.Footer)
			}
			btns := extractButtons(t, comps)
			for id, btn := range btns {
				if !btn.Disabled {
					t.Errorf("button %q should be disabled during %s", id, phase)
				}
			}
		})
	}
}

func TestPanelManagerOperationLock(t *testing.T) {
	pm := newPanelManager("chan-1")

	ok, busy := pm.TryBeginOperation(PhaseStarting, "サーバー起動", "alice", "起動中...")
	if !ok || busy != "" {
		t.Fatalf("first TryBeginOperation failed: ok=%v busy=%q", ok, busy)
	}
	if !pm.IsBusy() {
		t.Fatalf("expected IsBusy() == true")
	}

	ok2, busy2 := pm.TryBeginOperation(PhaseStopping, "サーバー停止", "bob", "停止中...")
	if ok2 || busy2 != "サーバー起動" {
		t.Fatalf("second TryBeginOperation should be rejected: ok=%v busy=%q", ok2, busy2)
	}

	pm.FinishOperation(func(st *PanelState) {
		st.Phase = PhaseRunning
		st.ServerIP = "34.84.126.40"
	})
	if pm.IsBusy() {
		t.Fatalf("expected IsBusy() == false after FinishOperation")
	}

	ok3, busy3 := pm.TryBeginOperation(PhaseStopping, "サーバー停止", "bob", "停止中...")
	if !ok3 || busy3 != "" {
		t.Fatalf("TryBeginOperation after FinishOperation failed: ok=%v busy=%q", ok3, busy3)
	}
	pm.FinishOperation(func(st *PanelState) {
		st.Phase = PhaseRunning
	})

	// Now Phase is PhaseRunning; starting should be rejected with empty busyOp.
	if ok, cur, busyOp := pm.TryBeginOperationFrom(PhaseStopped, PhaseStarting, "サーバー起動", "alice", "起動中..."); ok || cur != PhaseRunning || busyOp != "" {
		t.Fatalf("expected start while running to be rejected: ok=%v cur=%s busy=%q", ok, cur, busyOp)
	}
	// Stopping from PhaseRunning should succeed.
	if ok, cur, busyOp := pm.TryBeginOperationFrom(PhaseRunning, PhaseStopping, "サーバー停止", "bob", "停止中..."); !ok || cur != PhaseStopping || busyOp != "" {
		t.Fatalf("expected stop while running to succeed: ok=%v cur=%s busy=%q", ok, cur, busyOp)
	}
	// Starting while stopping is busy should return busyOp.
	if ok, cur, busyOp := pm.TryBeginOperationFrom(PhaseStopped, PhaseStarting, "サーバー起動", "alice", "起動中..."); ok || cur != PhaseStopping || busyOp != "サーバー停止" {
		t.Fatalf("expected start while stopping to return busyOp: ok=%v cur=%s busy=%q", ok, cur, busyOp)
	}
	pm.FinishOperation(func(st *PanelState) {
		st.Phase = PhaseStopped
	})
	// Stopping from PhaseStopped should be rejected with empty busyOp.
	if ok, cur, busyOp := pm.TryBeginOperationFrom(PhaseRunning, PhaseStopping, "サーバー停止", "bob", "停止中..."); ok || cur != PhaseStopped || busyOp != "" {
		t.Fatalf("expected stop while stopped to be rejected: ok=%v cur=%s busy=%q", ok, cur, busyOp)
	}
	// Starting from PhaseStopped should succeed.
	if ok, cur, busyOp := pm.TryBeginOperationFrom(PhaseStopped, PhaseStarting, "サーバー起動", "alice", "起動中..."); !ok || cur != PhaseStarting || busyOp != "" {
		t.Fatalf("expected start while stopped to succeed: ok=%v cur=%s busy=%q", ok, cur, busyOp)
	}
	pm.EndOperation()
}

func TestFormatMessages(t *testing.T) {
	startupOK := formatStartupCompleteMessage("<@123>", "🌍 Main World", true)
	if !strings.Contains(startupOK, "minecraft.krmtn.org") {
		t.Errorf("startup message missing minecraft.krmtn.org: %q", startupOK)
	}
	if strings.Contains(startupOK, "34.84") || strings.Contains(startupOK, "IP") {
		t.Errorf("startup message should not expose raw IP: %q", startupOK)
	}

	startupPropagating := formatStartupCompleteMessage("<@123>", "🌍 Main World", false)
	if !strings.Contains(startupPropagating, "1 分ほど待って") {
		t.Errorf("startup message when !propagated should mention waiting 1 minute: %q", startupPropagating)
	}

	samples := []string{
		startupOK,
		startupPropagating,
		formatStopCompleteMessage("🌍 Main World"),
		formatPlayerJoinMessage("Steve", 2),
		formatPlayerLeaveMessage("Steve", 1),
		formatPlayerLeaveMessage("Alex", 0),
		formatAutoStopStartMessage(),
		formatBackupCompleteMessage("🌍 Main World"),
		formatSettingsAppliedMessage("🌍 Main World"),
		formatSettingsDeferredMessage("🌍 Main World"),
		formatWorldSwitchStartMessage("old_world", "🌍 Main World (`kiseki`)"),
	}

	forbidden := []string{"GCE", "TERMINATED", "gs://", ".tar.gz", "GitOps"}
	for _, msg := range samples {
		for _, term := range forbidden {
			if strings.Contains(msg, term) {
				t.Errorf("message %q contains forbidden internal term %q", msg, term)
			}
		}
	}

	if got := formatPlayerLeaveMessage("Alex", 0); !strings.Contains(got, "10分後に自動停止") {
		t.Errorf("leave-to-zero message should include auto-stop notice: %q", got)
	}
	if got := formatPlayerLeaveMessage("Steve", 1); strings.Contains(got, "自動停止") {
		t.Errorf("leave with remaining players should not include auto-stop notice: %q", got)
	}
}
