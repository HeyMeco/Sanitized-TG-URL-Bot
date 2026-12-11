package main

import (
	"context"
	"io"
	"log"
	"log/slog"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	tele "gopkg.in/telebot.v4"

	"sanitizetelebot/internal/bot"
	"sanitizetelebot/internal/cleaner"
	"sanitizetelebot/internal/extractor"
	"sanitizetelebot/internal/media"
	"sanitizetelebot/internal/netutil"
	"sanitizetelebot/internal/obs"
	"sanitizetelebot/internal/settings"
	"sanitizetelebot/internal/version"
)

const (
	telegramTokenEnvVar         = "TELEGRAM_BOT_TOKEN"
	tokenFileName               = "token.txt"
	instagramLocalFetchEnvVar   = "INSTAGRAM_LOCAL_FETCH"
	instagramFallbackHostEnvVar = "INSTAGRAM_FALLBACK_HOST"
	settingsFileEnvVar          = "SETTINGS_FILE"
	healthAddrEnvVar            = "HEALTH_ADDR"
	botWorkersEnvVar            = "BOT_WORKERS"
	ramBudgetMBEnvVar           = "RAM_BUDGET_MB"
	ytdlpEnabledEnvVar          = "YTDLP_ENABLED"
	logLevelEnvVar              = "LOG_LEVEL"

	defaultRAMBudgetMB = 1024
	defaultWorkers     = 8
)

func main() {
	tokenStr := loadTelegramToken()
	if tokenStr == "" {
		log.Fatal("Error: Telegram bot token is empty or could not be loaded. Provide TELEGRAM_BOT_TOKEN env var or token.txt.")
	}

	// Redact the bot token from both standard log and structured slog output.
	log.SetOutput(&obs.RedactingWriter{W: os.Stderr, Secret: tokenStr})
	logger := obs.NewLogger(os.Stderr, tokenStr, parseLogLevel(os.Getenv(logLevelEnvVar)))
	slog.SetDefault(logger)

	igLocalFetch := envBool(instagramLocalFetchEnvVar, true)
	igFallbackHost := strings.TrimSpace(os.Getenv(instagramFallbackHostEnvVar))
	ytdlpEnabled := envBool(ytdlpEnabledEnvVar, false)
	workers := envInt(botWorkersEnvVar, defaultWorkers)
	ramBudgetBytes := int64(envInt(ramBudgetMBEnvVar, defaultRAMBudgetMB)) << 20
	settingsFile := strings.TrimSpace(os.Getenv(settingsFileEnvVar))
	if settingsFile == "" {
		settingsFile = "settings.json"
	}
	healthAddr := strings.TrimSpace(os.Getenv(healthAddrEnvVar))

	// SSRF-protected HTTP clients for page fetches and RAM video downloads.
	httpClient := netutil.NewSafeClient(20 * time.Second)
	videoHTTPClient := netutil.NewSafeClient(90 * time.Second)

	ytdlpExt := extractor.NewYTDLP(ytdlpEnabled)
	registry := extractor.NewRegistry(
		extractor.NewInstagram(httpClient, videoHTTPClient, igFallbackHost),
		extractor.NewTikTok(httpClient, videoHTTPClient),
		extractor.NewTwitter(httpClient, videoHTTPClient),
		extractor.NewReddit(httpClient),
		ytdlpExt,
	)

	store, err := settings.NewStore(settingsFile, settings.Defaults{
		InstagramLocalFetch:   igLocalFetch,
		InstagramFallbackHost: igFallbackHost,
		YTDLPEnabled:          ytdlpExt.Enabled,
	})
	if err != nil {
		logger.Warn("failed to load settings file, continuing with defaults", "path", settingsFile, "err", err)
	}

	metrics := obs.NewMetrics()
	budget := media.NewMemoryBudget(ramBudgetBytes)

	proc := &bot.Processor{
		Cleaner:  cleaner.Default,
		Registry: registry,
		HTTP:     httpClient,
		Budget:   budget,
		Metrics:  metrics,
		Logger:   logger,
	}

	tb, err := tele.NewBot(tele.Settings{
		Token:  tokenStr,
		Poller: &tele.LongPoller{Timeout: 10 * time.Second},
	})
	if err != nil {
		logger.Error("failed to create Telegram bot", "err", err)
		os.Exit(1)
	}

	app := bot.NewApp(tb, proc, store, metrics, logger, bot.Config{
		Workers:     workers,
		EnableYTDLP: ytdlpExt.Enabled,
	})

	stopHealth := obs.StartHealthServer(healthAddr, metrics, budget.InUse, logger)

	logger.Info("connected to Telegram; listening for messages",
		"version", version.Version,
		"bot", "@"+tb.Me.Username,
		"id", tb.Me.ID,
		"workers", workers,
		"ram_budget_mb", ramBudgetBytes>>20,
		"instagram_local_fetch", igLocalFetch,
		"instagram_fallback_host", igFallbackHost,
		"ytdlp_enabled", ytdlpExt.Enabled,
		"settings_file", settingsFile,
	)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	app.Run(ctx)

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	stopHealth(shutdownCtx)
}

func loadTelegramToken() string {
	if tokenStr := strings.TrimSpace(os.Getenv(telegramTokenEnvVar)); tokenStr != "" {
		return tokenStr
	}
	f, err := os.Open(tokenFileName)
	if err != nil {
		return ""
	}
	defer f.Close()
	b, err := io.ReadAll(f)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func envBool(name string, def bool) bool {
	v, err := strconv.ParseBool(strings.TrimSpace(os.Getenv(name)))
	if err != nil {
		return def
	}
	return v
}

func envInt(name string, def int) int {
	v, err := strconv.Atoi(strings.TrimSpace(os.Getenv(name)))
	if err != nil || v <= 0 {
		return def
	}
	return v
}

func parseLogLevel(raw string) slog.Level {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "debug":
		return slog.LevelDebug
	case "warn", "warning":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}
