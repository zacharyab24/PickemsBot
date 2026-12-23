//go:build !test

/* main.go
 * The "main" method for running the bot. For details about the bot see `readme.md`
 * Deployment settings live in config.toml (see `go run ./scripts/configure`);
 * tournaments are chosen per channel with /config.
 * Secrets (Discord tokens, Postgres URI, API keys) live in .env.
 * Authors: Zachary Bower
 */

package main

import (
	"context"
	_ "embed"
	"fmt"
	"log/slog"
	"os"
	"time"

	"pickems-bot/app"
	bot "pickems-bot/bot"
	"pickems-bot/config"
	"pickems-bot/ingest"
	"pickems-bot/web"

	"github.com/joho/godotenv"
)

//go:embed CHANGELOG.md
var changelog string

func main() {
	startTime := time.Now()

	if err := godotenv.Load(); err != nil {
		slog.Info("no .env file found, using environment variables")
	}

	cfg, err := config.Load("config.toml")
	if err != nil {
		slog.Error("failed to load config", "error", err)
		os.Exit(1)
	}

	// Determine log level: explicit config value wins; otherwise debug in test
	// mode and info in production.
	level := slog.LevelInfo
	if cfg.LogLevel != "" {
		if parseErr := level.UnmarshalText([]byte(cfg.LogLevel)); parseErr != nil {
			slog.Warn("unrecognised log_level in config.toml, defaulting to info", "value", cfg.LogLevel)
			level = slog.LevelInfo
		}
	} else if cfg.Test {
		level = slog.LevelDebug
	}

	handler := slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: level})
	logger := slog.New(handler)
	slog.SetDefault(logger)

	apiInstance, err := app.NewApp(cfg, os.Getenv("POSTGRES_URI"), logger)
	if err != nil {
		logger.Error("failed to initialize app", "error", err)
		os.Exit(1)
	}
	defer apiInstance.Store.Close()
	apiInstance.Release = app.LatestRelease(changelog)

	// Background ingestion jobs keep the tournament catalog (/config picklist)
	// and VRS rankings fresh, independent of the live-match poller.
	ingestCtx := context.Background()
	if pandaKey := os.Getenv("PANDASCORE_API_KEY"); pandaKey != "" {
		go ingest.NewTournamentSync(apiInstance, pandaKey, time.Hour, logger).Start(ingestCtx)
	} else {
		logger.Warn("PANDASCORE_API_KEY not set, tournament catalog sync disabled")
	}
	go ingest.NewVRSSync(apiInstance, time.Hour, logger).Start(ingestCtx)

	var discordToken string
	if cfg.Test {
		discordToken = os.Getenv("DISCORD_BETA_TOKEN")
	} else {
		discordToken = os.Getenv("DISCORD_PROD_TOKEN")
	}
	botInstance, err := bot.NewBot(discordToken, apiInstance, logger, cfg.GuildID)
	if err != nil {
		logger.Error("failed to initialize bot", "error", err)
		os.Exit(1)
	}

	go func() {
		if err := web.StartTelemetryServer(web.TelemetryConfig{
			Addr:      ":9090",
			App:       apiInstance,
			Discord:   botInstance,
			StartTime: startTime,
			Logger:    logger,
		}); err != nil {
			logger.Error("telemetry server exited", "error", err)
			os.Exit(1)
		}
	}()

	// BootstrapPool re-seeds the monitoring pool (which starts empty on each
	// restart) from guild_config before the poller starts.
	if err := apiInstance.BootstrapPool(context.Background()); err != nil {
		logger.Error("failed to bootstrap monitoring pool", "error", err)
		os.Exit(1)
	}
	poller := web.NewPoller(apiInstance, os.Getenv("PANDASCORE_API_KEY"), cfg.PandaScore.APIURL, logger)
	go poller.Start()
	logger.Info("PandaScore poller started")

	// cfg.DataSource is already validated by app.NewApp above (it errors out
	// on anything but "pandascore"/"liquipedia"), so the Liquipedia webhook
	// route is the only extra bootstrap needed here - PandaScore tournaments
	// and match data are populated via ingest.TournamentSync and /config, not
	// from config.toml.
	webCfg := web.Config{Addr: ":8080", API: apiInstance, Logger: logger, Admin: adminConfig(cfg.Test, botInstance, logger)}
	if cfg.DataSource == "liquipedia" {
		dbTournamentID, err := apiInstance.Store.EnsureTournament(context.Background(), cfg.Liquipedia.Page, "liquipedia", cfg.TournamentName, 0)
		if err != nil {
			logger.Error("failed to ensure tournament in database", "error", err)
			os.Exit(1)
		}
		webCfg.Page = cfg.Liquipedia.Page
		webCfg.TournamentID = dbTournamentID
		webCfg.Round = cfg.Round
		logger.Info("Liquipedia webhook enabled", "db_tournament_id", dbTournamentID)
	} else {
		logger.Info("PandaScore data source configured; tournaments are tracked via /config")
	}
	go func() {
		if err := web.Start(webCfg); err != nil {
			logger.Error("web server exited", "error", err)
			// The bot runs fine without the admin page, but not without the webhook.
			if webCfg.Page != "" {
				os.Exit(1)
			}
		}
	}()

	if err := botInstance.Run(); err != nil {
		logger.Error("unrecoverable error running the bot", "error", fmt.Errorf("bot.Run: %w", err))
		os.Exit(1)
	}
}

// adminConfig returns the admin page config, or nil (page disabled) unless the
// Discord OAuth client credentials and redirect URL are all set.
func adminConfig(test bool, directory web.GuildDirectory, logger *slog.Logger) *web.AdminConfig {
	idKey, secretKey := "DISCORD_PROD_CLIENT_ID", "DISCORD_PROD_CLIENT_SECRET"
	if test {
		idKey, secretKey = "DISCORD_BETA_CLIENT_ID", "DISCORD_BETA_CLIENT_SECRET"
	}
	clientID, clientSecret, redirectURL := os.Getenv(idKey), os.Getenv(secretKey), os.Getenv("ADMIN_REDIRECT_URL")

	switch {
	case clientID == "" && clientSecret == "" && redirectURL == "":
		logger.Info("admin page disabled", "reason", "oauth settings not configured")
		return nil
	case clientID == "" || clientSecret == "" || redirectURL == "":
		logger.Warn("admin page disabled: set all of the client id, client secret and ADMIN_REDIRECT_URL",
			"client_id_key", idKey, "client_secret_key", secretKey)
		return nil
	}
	return &web.AdminConfig{ClientID: clientID, ClientSecret: clientSecret, RedirectURL: redirectURL, Directory: directory}
}
