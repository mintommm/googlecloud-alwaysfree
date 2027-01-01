package main

import (
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/bwmarrin/discordgo"
)

type ServerPhase string

const (
	PhaseStopped   ServerPhase = "stopped"
	PhaseStarting  ServerPhase = "starting"
	PhaseRunning   ServerPhase = "running"
	PhaseStopping  ServerPhase = "stopping"
	PhaseSwitching ServerPhase = "switching"
)

type PanelState struct {
	Phase           ServerPhase
	WorldLabel      string
	WorldLabelShort string
	OnlinePlayers   int
	ServerIP        string
	AutoStopAt      *time.Time
	StatusDetail    string
	ActorLabel      string
}

type PanelManager struct {
	mu           sync.Mutex
	syncMu       sync.Mutex
	channelID    string
	messageID    string
	state        PanelState
	opInProgress bool
	opName       string
}

func newPanelManager(channelID string) *PanelManager {
	return &PanelManager{
		channelID: channelID,
		state: PanelState{
			Phase:           PhaseStopped,
			WorldLabel:      "kiseki",
			WorldLabelShort: "kiseki",
		},
	}
}

func (pm *PanelManager) SetChannelID(channelID string) {
	pm.mu.Lock()
	pm.channelID = channelID
	pm.mu.Unlock()
}

func (pm *PanelManager) GetState() PanelState {
	pm.mu.Lock()
	defer pm.mu.Unlock()
	cp := pm.state
	if pm.state.AutoStopAt != nil {
		t := *pm.state.AutoStopAt
		cp.AutoStopAt = &t
	}
	return cp
}

func (pm *PanelManager) UpdateState(fn func(s *PanelState)) {
	pm.mu.Lock()
	defer pm.mu.Unlock()
	if fn != nil {
		fn(&pm.state)
	}
}

func (pm *PanelManager) IsBusy() bool {
	pm.mu.Lock()
	defer pm.mu.Unlock()
	return pm.opInProgress || isBusyPhase(pm.state.Phase)
}

func isBusyPhase(phase ServerPhase) bool {
	return phase == PhaseStarting || phase == PhaseStopping || phase == PhaseSwitching
}

// TryBeginOperation acquires the exclusive panel operation lock and transitions
// the panel into a busy phase without holding pm.mu across network calls.
func (pm *PanelManager) TryBeginOperation(phase ServerPhase, opName, actorLabel, detail string) (bool, string) {
	pm.mu.Lock()
	defer pm.mu.Unlock()
	if pm.opInProgress {
		return false, pm.opName
	}
	pm.opInProgress = true
	pm.opName = opName
	pm.state.Phase = phase
	pm.state.ActorLabel = actorLabel
	pm.state.StatusDetail = detail
	pm.state.AutoStopAt = nil
	return true, ""
}

// TryBeginOperationFrom atomically checks that no operation is in progress and
// that the panel is currently in requiredPhase before acquiring the lock.
func (pm *PanelManager) TryBeginOperationFrom(requiredPhase, nextPhase ServerPhase, opName, actorLabel, detail string) (bool, ServerPhase, string) {
	pm.mu.Lock()
	defer pm.mu.Unlock()
	if pm.opInProgress {
		return false, pm.state.Phase, pm.opName
	}
	if pm.state.Phase != requiredPhase {
		return false, pm.state.Phase, ""
	}
	pm.opInProgress = true
	pm.opName = opName
	pm.state.Phase = nextPhase
	pm.state.ActorLabel = actorLabel
	pm.state.StatusDetail = detail
	pm.state.AutoStopAt = nil
	return true, pm.state.Phase, ""
}

func (pm *PanelManager) EndOperation() {
	pm.mu.Lock()
	pm.opInProgress = false
	pm.opName = ""
	pm.state.ActorLabel = ""
	pm.state.StatusDetail = ""
	pm.mu.Unlock()
}

func (pm *PanelManager) FinishOperation(fn func(s *PanelState)) {
	pm.mu.Lock()
	pm.opInProgress = false
	pm.opName = ""
	pm.state.ActorLabel = ""
	pm.state.StatusDetail = ""
	if fn != nil {
		fn(&pm.state)
	}
	pm.mu.Unlock()
}

func BuildPanelMessage(state PanelState) (*discordgo.MessageEmbed, []discordgo.MessageComponent) {
	worldLabel := strings.TrimSpace(state.WorldLabel)
	if worldLabel == "" {
		worldLabel = "kiseki"
	}

	embed := &discordgo.MessageEmbed{
		Title:     PanelTitle,
		Timestamp: time.Now().Format(time.RFC3339),
	}

	switch state.Phase {
	case PhaseRunning:
		embed.Color = ColorRunning
		embed.Description = "🟢 **稼働中**"
		playersValue := fmt.Sprintf("%d人", state.OnlinePlayers)
		if state.OnlinePlayers == 0 && state.AutoStopAt != nil {
			loc := jstLocation
			if loc == nil {
				loc = time.FixedZone("JST", 9*60*60)
			}
			playersValue = fmt.Sprintf("0人（%s JST 自動停止予定）", state.AutoStopAt.In(loc).Format("15:04"))
		}
		embed.Fields = []*discordgo.MessageEmbedField{
			{Name: "ワールド", Value: worldLabel, Inline: true},
			{Name: "プレイヤー", Value: playersValue, Inline: true},
			{Name: "接続先", Value: fmt.Sprintf("`%s`", MinecraftServerAddress), Inline: true},
		}
		footerText := fmt.Sprintf("%s:%d", MinecraftServerAddress, MinecraftServerPort)
		if strings.TrimSpace(state.ServerIP) != "" {
			footerText = fmt.Sprintf("%s:%d | IP: %s", MinecraftServerAddress, MinecraftServerPort, strings.TrimSpace(state.ServerIP))
		}
		embed.Footer = &discordgo.MessageEmbedFooter{Text: footerText}

	case PhaseStarting, PhaseStopping, PhaseSwitching:
		embed.Color = ColorBusy
		statusText := "🟡 **処理中...**"
		switch state.Phase {
		case PhaseStarting:
			statusText = "🟡 **起動中...**"
		case PhaseStopping:
			statusText = "🟡 **停止中...**"
		case PhaseSwitching:
			statusText = "🟡 **ワールド切替中...**"
		}
		if strings.TrimSpace(state.StatusDetail) != "" {
			statusText += "\n" + strings.TrimSpace(state.StatusDetail)
		}
		embed.Description = statusText
		fields := []*discordgo.MessageEmbedField{
			{Name: "ワールド", Value: worldLabel, Inline: true},
		}
		if strings.TrimSpace(state.ActorLabel) != "" {
			fields = append(fields, &discordgo.MessageEmbedField{Name: "操作者", Value: strings.TrimSpace(state.ActorLabel), Inline: true})
		}
		embed.Fields = fields
		embed.Footer = &discordgo.MessageEmbedFooter{Text: fmt.Sprintf("%s:%d", MinecraftServerAddress, MinecraftServerPort)}

	default:
		embed.Color = ColorStopped
		embed.Description = "🔴 **停止中**"
		embed.Fields = []*discordgo.MessageEmbedField{
			{Name: "ワールド", Value: worldLabel, Inline: true},
		}
		embed.Footer = &discordgo.MessageEmbedFooter{Text: MinecraftServerAddress}
	}

	busy := isBusyPhase(state.Phase)
	components := []discordgo.MessageComponent{
		discordgo.ActionsRow{
			Components: []discordgo.MessageComponent{
				discordgo.Button{
					Label:    "▶ 起動",
					Style:    discordgo.SuccessButton,
					CustomID: "start",
					Disabled: state.Phase != PhaseStopped,
				},
				discordgo.Button{
					Label:    "⏹ 停止",
					Style:    discordgo.DangerButton,
					CustomID: "stop",
					Disabled: state.Phase != PhaseRunning,
				},
				discordgo.Button{
					Label:    "💾 バックアップ",
					Style:    discordgo.SecondaryButton,
					CustomID: "backup",
					Disabled: state.Phase != PhaseRunning,
				},
				discordgo.Button{
					Label:    "🔄 更新",
					Style:    discordgo.PrimaryButton,
					CustomID: "refresh",
					Disabled: busy,
				},
			},
		},
	}

	return embed, components
}

func formatPresenceStatus(state PanelState) string {
	switch state.Phase {
	case PhaseRunning:
		world := strings.TrimSpace(state.WorldLabelShort)
		if world == "" {
			world = strings.TrimSpace(state.WorldLabel)
		}
		if world == "" {
			world = "Minecraft"
		}
		return fmt.Sprintf("🟢 %s (%d人)", world, state.OnlinePlayers)
	case PhaseStarting:
		return "⏳ サーバー起動中..."
	case PhaseStopping:
		return "⏳ サーバー停止中..."
	case PhaseSwitching:
		return "⏳ ワールド切替中..."
	default:
		return "🔴 サーバー停止中"
	}
}

func updateBotPresence(s *discordgo.Session, state PanelState) {
	if s == nil {
		return
	}
	status := formatPresenceStatus(state)
	if err := s.UpdateCustomStatus(status); err != nil {
		componentLogger("panel").Warn("failed to update bot presence", "status", status, "err", err)
	}
}

func (pm *PanelManager) DiscoverExistingPanel(s *discordgo.Session) {
	if s == nil || s.State == nil || s.State.User == nil {
		return
	}
	pm.mu.Lock()
	channelID := pm.channelID
	pm.mu.Unlock()
	if channelID == "" {
		return
	}

	messages, err := s.ChannelMessages(channelID, 30, "", "", "")
	if err != nil {
		componentLogger("panel").Warn("failed to scan channel for existing panel", "channel_id", channelID, "err", err)
		return
	}

	botID := s.State.User.ID
	for _, msg := range messages {
		if msg.Author == nil || msg.Author.ID != botID {
			continue
		}
		for _, embed := range msg.Embeds {
			if embed != nil && embed.Title == PanelTitle {
				pm.mu.Lock()
				pm.messageID = msg.ID
				pm.mu.Unlock()
				componentLogger("panel").Info("discovered existing sticky panel", "channel_id", channelID, "message_id", msg.ID)
				return
			}
		}
	}
}

func (pm *PanelManager) SyncPanel(s *discordgo.Session, repost bool) {
	if s == nil {
		return
	}

	// Serialize panel HTTP operations separately from pm.mu so state locks never block on network I/O.
	pm.syncMu.Lock()
	defer pm.syncMu.Unlock()

	pm.mu.Lock()
	channelID := pm.channelID
	oldMessageID := pm.messageID
	state := pm.state
	if pm.state.AutoStopAt != nil {
		t := *pm.state.AutoStopAt
		state.AutoStopAt = &t
	}
	pm.mu.Unlock()

	if channelID == "" {
		return
	}

	updateBotPresence(s, state)
	embed, components := BuildPanelMessage(state)
	logger := componentLogger("panel")

	if !repost && oldMessageID != "" {
		edit := discordgo.NewMessageEdit(channelID, oldMessageID)
		edit.SetEmbeds([]*discordgo.MessageEmbed{embed})
		edit.Components = &components
		if _, err := s.ChannelMessageEditComplex(edit); err == nil {
			return
		} else {
			logger.Warn("in-place panel edit failed; posting replacement panel", "channel_id", channelID, "message_id", oldMessageID, "err", err)
		}
	}

	if repost && oldMessageID != "" {
		if err := s.ChannelMessageDelete(channelID, oldMessageID); err != nil {
			logger.Warn("failed to delete previous sticky panel", "channel_id", channelID, "message_id", oldMessageID, "err", err)
		}
	}

	sent, err := s.ChannelMessageSendComplex(channelID, &discordgo.MessageSend{
		Embeds:     []*discordgo.MessageEmbed{embed},
		Components: components,
	})
	if err != nil {
		logger.Error("failed to post sticky panel", "channel_id", channelID, "err", err)
		return
	}

	pm.mu.Lock()
	pm.messageID = sent.ID
	pm.mu.Unlock()
}

func refreshPanelStateFromLive(s *discordgo.Session) {
	if globalPanelManager == nil {
		return
	}
	if globalPanelManager.IsBusy() {
		return
	}

	worldLabel := "kiseki"
	worldShort := "kiseki"
	if resolved, err := loadResolvedWorld(); err == nil && resolved != nil {
		worldLabel = resolved.DisplayLabel()
		worldShort = resolved.ShortLabel()
	}

	status, ip, err := getMinecraftInstanceStatusAndIP()
	if err != nil {
		componentLogger("panel").Warn("failed to fetch live instance status for panel", "err", err)
		return
	}

	PlayersMutex.Lock()
	count := CurrentPlayers
	timerActive := isTimerActive
	var autoStopPtr *time.Time
	if count == 0 && timerActive {
		t := emptyStartTime.Add(10 * time.Minute)
		autoStopPtr = &t
	}
	PlayersMutex.Unlock()

	globalPanelManager.UpdateState(func(st *PanelState) {
		if isBusyPhase(st.Phase) {
			return
		}
		st.WorldLabel = worldLabel
		st.WorldLabelShort = worldShort
		if status == "RUNNING" {
			st.Phase = PhaseRunning
			st.ServerIP = ip
			st.OnlinePlayers = count
			st.AutoStopAt = autoStopPtr
		} else {
			st.Phase = PhaseStopped
			st.ServerIP = ""
			st.OnlinePlayers = 0
			st.AutoStopAt = nil
		}
	})
}

func resolveWorldLabels(world *ResolvedWorldConfig) (string, string) {
	if world != nil {
		return world.DisplayLabel(), world.ShortLabel()
	}
	if resolved, err := loadResolvedWorld(); err == nil && resolved != nil {
		return resolved.DisplayLabel(), resolved.ShortLabel()
	}
	return "kiseki", "kiseki"
}
