package main

import (
	"context"
	"os"
	"os/signal"
	"regexp"
	"sync"
	"syscall"
	"time"

	"github.com/bwmarrin/discordgo"
)

var (
	Token                = os.Getenv("DISCORD_TOKEN")
	GuildID              = os.Getenv("DISCORD_GUILD_ID")
	Zone                 = os.Getenv("MC_ZONE")
	InstanceName         = os.Getenv("MC_INSTANCE_NAME")
	NotificationChannel  = os.Getenv("DISCORD_NOTIFICATION_CHANNEL_ID")
	CFAPIToken           = os.Getenv("CF_API_TOKEN")
	CFZoneID             = os.Getenv("CF_ZONE_ID")
	GCPProjectID         = os.Getenv("GCP_PROJECT_ID")
	WebhookSecret        = os.Getenv("WEBHOOK_SECRET")
	globalDiscordSession *discordgo.Session
	globalPanelManager   *PanelManager
)

var (
	CurrentPlayers     = 0
	PlayersMutex       sync.Mutex
	isTimerActive      = false
	emptyStartTime     time.Time
	emptyTimerCancel   chan struct{}
	emptyServerTimeout = 10 * time.Minute
	streamCancel       context.CancelFunc
	streamMu           sync.Mutex
	tickerCancel       context.CancelFunc
	tickerMu           sync.Mutex
	gitOpsMu           sync.Mutex
	jstLocation        *time.Location
)

var (
	regexPlayerJoin   = regexp.MustCompile(`Player connected:\s+([^,]+)`)
	regexPlayerLeft   = regexp.MustCompile(`Player disconnected:\s+([^,]+)`)
	regexListCount    = regexp.MustCompile(`There are (\d+)/\d+ players online`)
	regexValidWorldID = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)
	// Bedrock level-seed is a signed 64-bit integer; an empty value means "random".
	regexValidWorldSeed = regexp.MustCompile(`^-?[0-9]*$`)
)

const (
	ConfigRepoDir = "/opt/minecraft-controller/config-repo"
)

func init() {
	var err error
	jstLocation, err = time.LoadLocation("Asia/Tokyo")
	if err != nil {
		jstLocation = time.FixedZone("JST", 9*60*60)
	}
}

func main() {
	if Zone == "" {
		Zone = "asia-northeast1-a"
	}
	if InstanceName == "" {
		InstanceName = "minecraft01"
	}
	if GCPProjectID == "" {
		GCPProjectID = "mintommm-alwaysfree-gce"
	}

	closeLogger := initLogger(context.Background(), GCPProjectID)
	defer closeLogger()
	logger := componentLogger("main")

	if Token == "" || GuildID == "" {
		logger.Error("required environment variables missing", "required", "DISCORD_TOKEN,DISCORD_GUILD_ID")
		closeLogger()
		os.Exit(1)
	}

	globalPanelManager = newPanelManager(NotificationChannel)

	go updateSelfDDNS()
	go startWebhookServer()

	dg, err := discordgo.New("Bot " + Token)
	if err != nil {
		logger.Error("failed to create discord session", "err", err)
		closeLogger()
		os.Exit(1)
	}
	globalDiscordSession = dg

	dg.AddHandler(func(s *discordgo.Session, r *discordgo.Ready) {
		componentLogger("discord").Info("bot logged in", "username", s.State.User.Username, "discriminator", s.State.User.Discriminator)
		if NotificationChannel != "" {
			globalPanelManager.SetChannelID(NotificationChannel)
			go func() {
				globalPanelManager.DiscoverExistingPanel(s)
				refreshPanelStateFromLive(s)
				globalPanelManager.SyncPanel(s, false)
			}()
		}
		go manageStreamLifecycle(dg)
		go startBackupTicker(dg)
	})
	dg.AddHandler(interactionCreate)

	if err := dg.Open(); err != nil {
		logger.Error("failed to open discord connection", "err", err)
		closeLogger()
		os.Exit(1)
	}
	defer dg.Close()

	commands := []*discordgo.ApplicationCommand{
		{Name: "start", Description: "マインクラフトサーバーを起動します"},
		{Name: "stop", Description: "マインクラフトサーバーを停止します"},
		{Name: "status", Description: "サーバーのステータスとオンライン人数を確認します"},
		{Name: "panel", Description: "サーバー制御パネルを最下部に表示します"},
		{
			Name:        "cmd",
			Description: "サーバー内で直接コマンドを実行します",
			Options: []*discordgo.ApplicationCommandOption{
				{
					Type:        discordgo.ApplicationCommandOptionString,
					Name:        "command",
					Description: "実行するマインクラフトコマンド (先頭スラッシュは不要)",
					Required:    true,
				},
			},
		},
		{Name: "backup", Description: "手動で即時バックアップを実行します"},
	}

	if _, err := dg.ApplicationCommandBulkOverwrite(dg.State.User.ID, GuildID, commands); err != nil {
		logger.Error("failed to register application commands", "err", err)
		closeLogger()
		os.Exit(1)
	}

	go startDiscordWatchdog(dg, closeLogger)

	logger.Info("bot is ready", "zone", Zone, "instance", InstanceName)
	sc := make(chan os.Signal, 1)
	signal.Notify(sc, syscall.SIGINT, syscall.SIGTERM, os.Interrupt)
	<-sc

	stopBackupTicker()
	stopLogStream()
}

// Always Free GCE uses an ephemeral external IP to avoid static IP charges; Proxied=true terminates HTTPS at Cloudflare for GitHub Webhooks.
