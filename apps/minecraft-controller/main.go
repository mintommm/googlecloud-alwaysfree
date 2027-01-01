package main

import (
	"context"
	"log"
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
)

var (
	CurrentPlayers = 0
	PlayersMutex   sync.Mutex
	isTimerActive  = false
	emptyStartTime time.Time
	streamCancel   context.CancelFunc
	streamMu       sync.Mutex
	tickerCancel   context.CancelFunc
	tickerMu       sync.Mutex
	gitOpsMu       sync.Mutex
	jstLocation    *time.Location
)

var (
	regexPlayerJoin   = regexp.MustCompile(`Player connected:\s+([^,]+)`)
	regexPlayerLeft   = regexp.MustCompile(`Player disconnected:\s+([^,]+)`)
	regexListCount    = regexp.MustCompile(`There are (\d+)/\d+ players online`)
	regexDockerPrefix = regexp.MustCompile(`^(?:[0-9T:.\-+]+Z?\s+)?(?:stdout|stderr):\s*(.*)$`)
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
	if Token == "" || GuildID == "" {
		log.Fatal("Required environment variables (DISCORD_TOKEN, DISCORD_GUILD_ID) must be set")
	}

	if Zone == "" {
		Zone = "asia-northeast1-a"
	}
	if InstanceName == "" {
		InstanceName = "minecraft01"
	}
	if GCPProjectID == "" {
		GCPProjectID = "mintommm-alwaysfree-gce"
	}

	go updateSelfDDNS()
	go startWebhookServer()

	dg, err := discordgo.New("Bot " + Token)
	if err != nil {
		log.Fatalf("Error creating Discord session: %v", err)
	}
	globalDiscordSession = dg

	dg.AddHandler(func(s *discordgo.Session, r *discordgo.Ready) {
		log.Printf("Bot logged in as: %v#%v", s.State.User.Username, s.State.User.Discriminator)
		go manageStreamLifecycle(dg)
		go startBackupTicker(dg)
	})
	dg.AddHandler(interactionCreate)

	if err := dg.Open(); err != nil {
		log.Fatalf("Error opening Discord connection: %v", err)
	}
	defer dg.Close()

	commands := []*discordgo.ApplicationCommand{
		{Name: "start", Description: "マインクラフトサーバーを起動します"},
		{Name: "stop", Description: "マインクラフトサーバーを停止します"},
		{Name: "status", Description: "サーバーのステータスとオンライン人数を確認します"},
		{Name: "panel", Description: "サーバー制御用のボタンパネルを表示します"},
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
		{
			Name:        "logs",
			Description: "マインクラフトサーバーの直近ログを Cloud Logging から安全に取得します",
			Options: []*discordgo.ApplicationCommandOption{
				{
					Type:        discordgo.ApplicationCommandOptionInteger,
					Name:        "lines",
					Description: "取得する行数 (デフォルト: 15, 範囲: 5〜30)",
					Required:    false,
				},
				{
					Type:        discordgo.ApplicationCommandOptionString,
					Name:        "query",
					Description: "絞り込みキーワード (例: Steve, INFO, ERROR)",
					Required:    false,
				},
			},
		},
		{Name: "backup", Description: "手動で即時バックアップを実行し GCS へ退避します"},
	}

	if _, err := dg.ApplicationCommandBulkOverwrite(dg.State.User.ID, GuildID, commands); err != nil {
		log.Fatalf("Could not register application commands: %v", err)
	}

	go startDiscordWatchdog(dg)

	log.Println("Bot is ready. Managing Minecraft server and lifecycles...")
	sc := make(chan os.Signal, 1)
	signal.Notify(sc, syscall.SIGINT, syscall.SIGTERM, os.Interrupt)
	<-sc

	stopBackupTicker()
	stopLogStream()
}

// Always Free GCE uses an ephemeral external IP to avoid static IP charges; Proxied=true terminates HTTPS at Cloudflare for GitHub Webhooks.
