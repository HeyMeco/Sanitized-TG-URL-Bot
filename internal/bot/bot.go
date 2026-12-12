package bot

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"html"
	"log/slog"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	tele "gopkg.in/telebot.v4"

	"sanitizetelebot/internal/extractor"
	"sanitizetelebot/internal/media"
	"sanitizetelebot/internal/obs"
	"sanitizetelebot/internal/settings"
	"sanitizetelebot/internal/version"
)

const (
	defaultWorkers          = 8
	defaultMaxPerChat       = 2
	defaultJobQueueSize     = 128
	defaultPerChatQueue     = 16
	defaultProcessTimeout   = 110 * time.Second
	deletePermissionBackoff = 15 * time.Minute
)

// Config configures the Telegram Bot App.
type Config struct {
	Workers     int
	MaxPerChat  int
	QueueSize   int
	EnableYTDLP bool
}

// App ties the Telegram bot, bounded worker pool, settings store, processor,
// and observability together.
type App struct {
	Bot       *tele.Bot
	Processor *Processor
	Settings  *settings.Store
	Metrics   *obs.Metrics
	Logger    *slog.Logger
	Config    Config

	sched     *scheduler
	wg        sync.WaitGroup
	runCtx    context.Context
	cancelRun context.CancelFunc
}

// NewApp creates an App wired with all handlers.
func NewApp(b *tele.Bot, proc *Processor, store *settings.Store, metrics *obs.Metrics, logger *slog.Logger, cfg Config) *App {
	if cfg.Workers <= 0 {
		cfg.Workers = defaultWorkers
	}
	if cfg.MaxPerChat <= 0 {
		cfg.MaxPerChat = defaultMaxPerChat
	}
	if cfg.QueueSize <= 0 {
		cfg.QueueSize = defaultJobQueueSize
	}
	ctx, cancel := context.WithCancel(context.Background())
	a := &App{
		Bot:       b,
		Processor: proc,
		Settings:  store,
		Metrics:   metrics,
		Logger:    logger,
		Config:    cfg,
		sched:     newScheduler(cfg.MaxPerChat, defaultPerChatQueue, cfg.QueueSize),
		runCtx:    ctx,
		cancelRun: cancel,
	}
	a.registerHandlers()
	return a
}

// Run starts the worker pool and Telegram poller, and blocks until ctx is
// cancelled, then drains in-flight jobs gracefully.
func (a *App) Run(ctx context.Context) {
	// Start worker pool.
	for i := 0; i < a.Config.Workers; i++ {
		a.wg.Add(1)
		go func() {
			defer a.wg.Done()
			for {
				j, ok := a.sched.next()
				if !ok {
					return
				}
				a.runJob(j)
			}
		}()
	}

	pollerDone := make(chan struct{})
	go func() {
		defer close(pollerDone)
		a.Bot.Start()
	}()

	<-ctx.Done()
	a.Logger.Info("shutting down bot gracefully...")
	a.Bot.Stop()
	a.cancelRun()
	<-pollerDone

	if dropped := a.sched.close(); dropped > 0 {
		a.Logger.Info("discarded queued messages on shutdown", "count", dropped)
	}
	drained := make(chan struct{})
	go func() {
		a.wg.Wait()
		close(drained)
	}()

	select {
	case <-drained:
		a.Logger.Info("all in-flight workers drained cleanly")
	case <-time.After(15 * time.Second):
		a.Logger.Warn("shutdown drain timed out with workers still running")
	}
}

func (a *App) registerHandlers() {
	a.Bot.Handle("/start", a.handleStartOrHelp)
	a.Bot.Handle("/help", a.handleStartOrHelp)
	a.Bot.Handle("/settings", a.handleSettingsCommand)
	a.Bot.Handle(tele.OnCallback, a.handleCallback)
	a.Bot.Handle(tele.OnQuery, a.handleInlineQuery)

	a.Bot.Handle(tele.OnText, func(c tele.Context) error {
		return a.enqueueMessage(c, false)
	})
	a.Bot.Handle(tele.OnEdited, func(c tele.Context) error {
		return a.enqueueMessage(c, false)
	})
	// Clean tracking links inside captions of user-uploaded media without deleting their media.
	for _, ep := range []string{tele.OnPhoto, tele.OnVideo, tele.OnAnimation, tele.OnDocument} {
		a.Bot.Handle(ep, func(c tele.Context) error {
			return a.enqueueMessage(c, true)
		})
	}
}

func (a *App) enqueueMessage(c tele.Context, isCaptionOnly bool) error {
	msg := c.Message()
	if msg == nil {
		return nil
	}
	chatID := msg.Chat.ID
	job := func() {
		if a.runCtx.Err() != nil {
			return
		}
		ctx, cancel := context.WithTimeout(a.runCtx, defaultProcessTimeout)
		defer cancel()
		if err := a.processTelegramMessage(ctx, msg, isCaptionOnly); err != nil {
			if a.Metrics != nil {
				a.Metrics.ErrorsTotal.Add(1)
			}
			a.Logger.Error("failed processing message",
				"chat_id", chatID,
				"msg_id", msg.ID,
				"err", err,
			)
		}
	}

	if !a.sched.submit(chatID, job) {
		if a.Metrics != nil {
			a.Metrics.DroppedUpdates.Add(1)
		}
		a.Logger.Warn("queue full, dropping update", "chat_id", chatID, "msg_id", msg.ID)
	}
	return nil
}

// runJob runs one scheduled job, keeping the worker alive if it panics.
func (a *App) runJob(j schedJob) {
	if a.Metrics != nil {
		a.Metrics.ActiveWorkers.Add(1)
	}
	defer func() {
		if r := recover(); r != nil {
			if a.Metrics != nil {
				a.Metrics.WorkerPanics.Add(1)
			}
			a.Logger.Error("worker recovered from panic", "chat_id", j.chat, "panic", r)
		}
		if a.Metrics != nil {
			a.Metrics.ActiveWorkers.Add(-1)
		}
		a.sched.done(j.chat)
	}()
	j.run()
}

func (a *App) processTelegramMessage(ctx context.Context, msg *tele.Message, isCaptionOnly bool) error {
	if msg.Sender == nil || msg.Chat == nil {
		return nil
	}
	if a.Metrics != nil {
		a.Metrics.MessagesProcessed.Add(1)
	}

	text := msg.Text
	entities := msg.Entities
	if isCaptionOnly {
		text = msg.Caption
		entities = msg.CaptionEntities
	}
	if strings.TrimSpace(text) == "" {
		return nil
	}

	cfg := a.Settings.Get(msg.Chat.ID)
	isGroup := msg.FromGroup()

	// Start periodic chat action + transient reaction only if this message
	// actually contains a link the pipeline will act on.
	originalDeleted := false
	if a.Processor.MayProcess(text, entities, cfg) {
		stopFeedback := a.startFeedback(ctx, msg)
		defer func() { stopFeedback(!originalDeleted) }()
	}

	fetchMedia := !isCaptionOnly
	res := a.Processor.ProcessMessage(ctx, text, entities, cfg, fetchMedia, isGroup)
	defer res.Release()
	if res.Ignored || !res.WasSanitized {
		return nil
	}
	if a.Metrics != nil {
		a.Metrics.MessagesSanitized.Add(1)
	}

	// Update chat action to uploading once media is ready in RAM.
	if len(res.Media) > 0 {
		action := tele.UploadingPhoto
		if res.HasVideo {
			action = tele.UploadingVideo
		}
		a.notifyAction(msg.Chat, action, msg.ThreadID)
	}

	senderLabel := formatSenderPrefix(msg.Sender)
	sendOpts := &tele.SendOptions{
		ParseMode:           tele.ModeHTML,
		DisableNotification: cfg.Silent,
		ThreadID:            msg.ThreadID,
		AllowWithoutReply:   true,
	}
	if isCaptionOnly {
		// Reply directly to the user's media message; never delete their uploaded photo/video.
		sendOpts.ReplyTo = msg
	} else if msg.IsReply() && msg.ReplyTo != nil {
		sendOpts.ReplyTo = msg.ReplyTo
	}

	buttons := buildActionButtons(res.OriginalURLs, res.HDVideoLinks, msg.Sender.ID, cfg)
	if len(buttons) > 0 {
		sendOpts.ReplyMarkup = &tele.ReplyMarkup{InlineKeyboard: buttons}
	}

	if isCaptionOnly {
		// Post cleaned links cleanly as a reply without re-uploading user's own media.
		var lines []string
		lines = append(lines, "🧹 <b>Cleaned links:</b>")
		for _, u := range res.CleanedURLs {
			lines = append(lines, html.EscapeString(u))
		}
		_, err := a.Bot.Send(msg.Chat, strings.Join(lines, "\n"), sendOpts)
		return err
	}

	var baseHTML string
	if res.UseAnon {
		baseHTML = res.RenderedHTML
	} else {
		baseHTML = senderLabel + " said: " + res.RenderedHTML
	}

	if len(res.Media) > 0 {
		if err := a.sendMediaBatches(msg.Chat, baseHTML, res, cfg, sendOpts); err != nil {
			return err
		}
		if a.Metrics != nil {
			a.Metrics.MediaItemsSent.Add(int64(len(res.Media)))
		}
	} else {
		if _, err := a.Bot.Send(msg.Chat, baseHTML, sendOpts); err != nil {
			return fmt.Errorf("send cleaned text: %w", err)
		}
	}

	// Delete the original message when configured and permitted.
	if cfg.DeleteOriginal && a.Settings.CanAttemptDelete(msg.Chat.ID) {
		if err := a.Bot.Delete(msg); err == nil {
			originalDeleted = true
		} else {
			if isPermissionError(err) {
				a.Settings.MarkCannotDelete(msg.Chat.ID, deletePermissionBackoff)
				a.Logger.Info("bot lacks delete permission in chat, backing off",
					"chat_id", msg.Chat.ID, "backoff", deletePermissionBackoff)
			} else {
				a.Logger.Warn("failed to delete original message",
					"chat_id", msg.Chat.ID, "msg_id", msg.ID, "err", err)
			}
		}
	}
	return nil
}

func (a *App) sendMediaBatches(chat *tele.Chat, baseHTML string, res ProcessResult, cfg settings.ChatSettings, sendOpts *tele.SendOptions) error {
	totalParts := (len(res.Media) + media.MaxMediaPerAlbum - 1) / media.MaxMediaPerAlbum

	for i := 0; i < len(res.Media); i += media.MaxMediaPerAlbum {
		end := i + media.MaxMediaPerAlbum
		if end > len(res.Media) {
			end = len(res.Media)
		}
		partNum := (i / media.MaxMediaPerAlbum) + 1
		captionBase := baseHTML
		if totalParts > 1 {
			captionBase = fmt.Sprintf("%s (Part %d/%d)", baseHTML, partNum, totalParts)
		}

		// Telegram's sendMediaGroup API ignores inline keyboards, so for multi-item
		// albums include compact clickable Original / HD links directly in the caption.
		isAlbum := end-i > 1
		if isAlbum && partNum == 1 && cfg.ShowOrigButton && len(res.OriginalURLs) > 0 {
			if linkLine := buildAlbumLinkFooter(res.OriginalURLs, res.HDVideoLinks); linkLine != "" {
				captionBase += "\n" + linkLine
			}
		}

		var notes []string
		if partNum == 1 && cfg.ShowCaptions {
			notes = res.MediaNotes
		}
		caption := media.BuildMediaCaption(captionBase, notes)

		album := make(tele.Album, 0, end-i)
		for j, m := range res.Media[i:end] {
			itemCaption := ""
			if j == 0 {
				itemCaption = caption
			}
			album = append(album, m.InputMedia(itemCaption))
		}

		var batchErr error
		if len(album) == 1 {
			_, batchErr = a.Bot.Send(chat, album[0], sendOpts)
		} else {
			albumOpts := *sendOpts
			albumOpts.ReplyMarkup = nil
			_, batchErr = a.Bot.SendAlbum(chat, album, &albumOpts)
		}
		if batchErr != nil {
			return fmt.Errorf("send media batch %d-%d: %w", i+1, end, batchErr)
		}
	}
	return nil
}

// startFeedback shows a 👀 reaction and a periodic "typing" action while a
// message is processed. All Telegram calls run in order on one background
// goroutine, so a slow Telegram API never holds up the worker. The returned
// stop function never blocks; clearReaction=false skips removing the reaction
// (e.g. when the original message was deleted).
func (a *App) startFeedback(ctx context.Context, msg *tele.Message) (stop func(clearReaction bool)) {
	stopCh := make(chan bool, 1)
	go func() {
		_ = a.Bot.React(msg.Chat, msg, tele.Reactions{
			Reactions: []tele.Reaction{{Type: "emoji", Emoji: "👀"}},
		})
		a.notifyAction(msg.Chat, tele.Typing, msg.ThreadID)

		ticker := time.NewTicker(4 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				a.notifyAction(msg.Chat, tele.Typing, msg.ThreadID)
			case clear := <-stopCh:
				if clear {
					_ = a.Bot.React(msg.Chat, msg, tele.Reactions{Reactions: []tele.Reaction{}})
				}
				return
			case <-ctx.Done():
				// A stop request may have raced with ctx cancellation; honor it.
				clear := true
				select {
				case clear = <-stopCh:
				default:
				}
				if clear {
					_ = a.Bot.React(msg.Chat, msg, tele.Reactions{Reactions: []tele.Reaction{}})
				}
				return
			}
		}
	}()

	var once sync.Once
	return func(clearReaction bool) {
		once.Do(func() { stopCh <- clearReaction })
	}
}

func (a *App) notifyAction(chat *tele.Chat, action tele.ChatAction, threadID int) {
	if threadID > 0 {
		_ = a.Bot.Notify(chat, action, threadID)
	} else {
		_ = a.Bot.Notify(chat, action)
	}
}

func (a *App) handleInlineQuery(c tele.Context) error {
	if a.Metrics != nil {
		a.Metrics.InlineQueries.Add(1)
	}
	q := c.Query()
	queryText := strings.TrimSpace(q.Text)
	if queryText == "" {
		resp := &tele.QueryResponse{
			Results: []tele.Result{&tele.ArticleResult{
				ResultBase:  tele.ResultBase{ID: "help"},
				Title:       "Paste a URL to sanitize",
				Description: "Removes tracking parameters and generates clean embed links",
				Text:        "Send me any link to strip tracking parameters!",
			}},
			CacheTime: 60,
		}
		return a.Bot.Answer(q, resp)
	}

	ctx, cancel := context.WithTimeout(a.runCtx, 15*time.Second)
	defer cancel()

	cfg := a.Settings.Get(0) // Global defaults for inline queries
	variants := a.Processor.ProcessInline(ctx, queryText, cfg)
	if len(variants) == 0 {
		resp := &tele.QueryResponse{
			Results: []tele.Result{&tele.ArticleResult{
				ResultBase:  tele.ResultBase{ID: "nourl"},
				Title:       "No URL found",
				Description: "Type or paste a link starting with https://",
				Text:        queryText,
			}},
			CacheTime: 10,
		}
		return a.Bot.Answer(q, resp)
	}

	results := make([]tele.Result, 0, len(variants))
	for _, v := range variants {
		h := sha256.Sum256([]byte(v.Kind + "|" + v.Text))
		art := &tele.ArticleResult{
			Title:       v.Title,
			Description: media.TruncateRunes(v.Description, 140),
			Text:        v.Text,
		}
		art.SetResultID(hex.EncodeToString(h[:8]))
		results = append(results, art)
	}

	return a.Bot.Answer(q, &tele.QueryResponse{
		Results:   results,
		CacheTime: 60,
	})
}

func (a *App) handleStartOrHelp(c tele.Context) error {
	helpText := strings.Join([]string{
		"<b>Sanitized URL Bot v" + html.EscapeString(version.Version) + "</b>",
		"",
		"Send or forward any link and I'll strip tracking parameters, unwrap redirects, and attach clean media (Instagram, TikTok, X, Reddit) directly in RAM.",
		"",
		"<b>Tips:</b>",
		"• Include <code>nocut</code> anywhere to make me ignore a message.",
		"• Include <code>anon</code> in groups to repost without your username.",
		"• Use <code>/settings</code> to customize behavior per chat (admins in groups).",
		"• Use inline mode: <code>@" + html.EscapeString(a.Bot.Me.Username) + " &lt;url&gt;</code> in any chat.",
	}, "\n")
	opts := &tele.SendOptions{ParseMode: tele.ModeHTML}
	if c.Message() != nil {
		opts.ThreadID = c.Message().ThreadID
	}
	return c.Send(helpText, opts)
}

func (a *App) handleSettingsCommand(c tele.Context) error {
	msg := c.Message()
	if msg == nil || msg.Chat == nil || msg.Sender == nil {
		return nil
	}
	if msg.FromGroup() && !a.isChatAdmin(msg.Chat, msg.Sender) {
		return c.Reply("Only group admins can change chat settings.")
	}
	cfg := a.Settings.Get(msg.Chat.ID)
	opts := &tele.SendOptions{
		ParseMode:   tele.ModeHTML,
		ReplyMarkup: a.settingsKeyboard(cfg),
		ThreadID:    msg.ThreadID,
	}
	return c.Send(formatSettingsText(cfg), opts)
}

func (a *App) handleCallback(c tele.Context) error {
	cb := c.Callback()
	if cb == nil || cb.Message == nil || cb.Sender == nil {
		return nil
	}
	data := cb.Data

	// Sender-only (or admin) 🗑️ delete button.
	if strings.HasPrefix(data, "del:") {
		ownerID, err := strconv.ParseInt(strings.TrimPrefix(data, "del:"), 10, 64)
		if err != nil {
			return c.Respond(&tele.CallbackResponse{Text: "Invalid button"})
		}
		allowed := cb.Sender.ID == ownerID || (cb.Message.FromGroup() && a.isChatAdmin(cb.Message.Chat, cb.Sender))
		if !allowed {
			return c.Respond(&tele.CallbackResponse{Text: "Only the original sender or an admin can delete this.", ShowAlert: true})
		}
		if err := a.Bot.Delete(cb.Message); err != nil {
			return c.Respond(&tele.CallbackResponse{Text: "Could not delete message."})
		}
		return c.Respond(&tele.CallbackResponse{Text: "Deleted"})
	}

	// Interactive /settings toggles.
	if strings.HasPrefix(data, "set:") {
		if cb.Message.FromGroup() && !a.isChatAdmin(cb.Message.Chat, cb.Sender) {
			return c.Respond(&tele.CallbackResponse{Text: "Only group admins can change settings.", ShowAlert: true})
		}
		key := strings.TrimPrefix(data, "set:")
		cfg, err := a.Settings.Update(cb.Message.Chat.ID, func(s *settings.ChatSettings) {
			switch key {
			case "delete":
				s.DeleteOriginal = !s.DeleteOriginal
			case "silent":
				s.Silent = !s.Silent
			case "anon":
				s.AnonDefault = !s.AnonDefault
			case "captions":
				s.ShowCaptions = !s.ShowCaptions
			case "origbtn":
				s.ShowOrigButton = !s.ShowOrigButton
			case "delbtn":
				s.ShowDeleteButton = !s.ShowDeleteButton
			case "ig":
				s.InstagramMode = settings.CycleMode(s.InstagramMode)
			case "tt":
				s.TikTokMode = settings.CycleMode(s.TikTokMode)
			case "tw":
				s.TwitterMode = settings.CycleMode(s.TwitterMode)
			case "twproxy":
				s.TwitterProxy = settings.CycleTwitterProxy(s.TwitterProxy)
			case "rd":
				s.RedditMode = settings.CycleMode(s.RedditMode)
			case "ytdlp":
				if s.YTDLPMode == extractor.ModeMedia {
					s.YTDLPMode = extractor.ModeOff
				} else {
					s.YTDLPMode = extractor.ModeMedia
				}
			}
		})
		if err != nil {
			a.Logger.Warn("failed to persist settings", "chat_id", cb.Message.Chat.ID, "err", err)
		}
		_ = c.Edit(formatSettingsText(cfg), &tele.SendOptions{
			ParseMode:   tele.ModeHTML,
			ReplyMarkup: a.settingsKeyboard(cfg),
		})
		return c.Respond(&tele.CallbackResponse{Text: "Updated"})
	}

	return c.Respond()
}

func (a *App) isChatAdmin(chat *tele.Chat, user *tele.User) bool {
	if chat == nil || user == nil {
		return false
	}
	if chat.Type == tele.ChatPrivate {
		return true
	}
	member, err := a.Bot.ChatMemberOf(chat, user)
	if err != nil || member == nil {
		return false
	}
	return member.Role == tele.Creator || member.Role == tele.Administrator
}

func formatSettingsText(cfg settings.ChatSettings) string {
	return strings.Join([]string{
		"<b>⚙️ Chat Settings</b>",
		"Tap any option below to toggle or cycle modes:",
		"",
		fmt.Sprintf("• Instagram: <code>%s</code> | TikTok: <code>%s</code>", cfg.InstagramMode, cfg.TikTokMode),
		fmt.Sprintf("• X/Twitter: <code>%s</code> (<code>%s</code>)", cfg.TwitterMode, html.EscapeString(cfg.TwitterProxy)),
		fmt.Sprintf("• Reddit: <code>%s</code> (<code>%s</code>)", cfg.RedditMode, html.EscapeString(cfg.RedditProxy)),
	}, "\n")
}

func (a *App) settingsKeyboard(cfg settings.ChatSettings) *tele.ReplyMarkup {
	onOff := func(b bool) string {
		if b {
			return "✅"
		}
		return "❌"
	}
	rows := [][]tele.InlineButton{
		{
			{Text: fmt.Sprintf("%s Delete Original", onOff(cfg.DeleteOriginal)), Data: "set:delete"},
			{Text: fmt.Sprintf("%s Silent Repost", onOff(cfg.Silent)), Data: "set:silent"},
		},
		{
			{Text: fmt.Sprintf("%s Anon Default", onOff(cfg.AnonDefault)), Data: "set:anon"},
			{Text: fmt.Sprintf("%s Captions", onOff(cfg.ShowCaptions)), Data: "set:captions"},
		},
		{
			{Text: fmt.Sprintf("%s Orig Link Btn", onOff(cfg.ShowOrigButton)), Data: "set:origbtn"},
			{Text: fmt.Sprintf("%s 🗑️ Undo Btn", onOff(cfg.ShowDeleteButton)), Data: "set:delbtn"},
		},
		{
			{Text: fmt.Sprintf("IG: %s", cfg.InstagramMode), Data: "set:ig"},
			{Text: fmt.Sprintf("TikTok: %s", cfg.TikTokMode), Data: "set:tt"},
		},
		{
			{Text: fmt.Sprintf("X: %s", cfg.TwitterMode), Data: "set:tw"},
			{Text: fmt.Sprintf("X Proxy: %s", cfg.TwitterProxy), Data: "set:twproxy"},
		},
		{
			{Text: fmt.Sprintf("Reddit: %s", cfg.RedditMode), Data: "set:rd"},
		},
	}
	if a.Config.EnableYTDLP {
		rows[len(rows)-1] = append(rows[len(rows)-1], tele.InlineButton{
			Text: fmt.Sprintf("yt-dlp: %s", cfg.YTDLPMode), Data: "set:ytdlp",
		})
	}
	return &tele.ReplyMarkup{InlineKeyboard: rows}
}

func formatSenderPrefix(sender *tele.User) string {
	if sender.Username != "" {
		return "@" + html.EscapeString(sender.Username)
	}
	name := sender.FirstName
	if name == "" {
		name = "User"
	}
	return fmt.Sprintf(`<a href="tg://user?id=%d">%s</a>`, sender.ID, html.EscapeString(name))
}

func buildActionButtons(urls []string, hdLinks map[int]string, senderID int64, cfg settings.ChatSettings) [][]tele.InlineButton {
	var rows [][]tele.InlineButton
	if cfg.ShowOrigButton {
		for i, u := range urls {
			if !isAbsHTTPURL(u) {
				continue
			}
			label := "Original Link"
			if len(urls) > 1 {
				label = fmt.Sprintf("Original Link #%d", i+1)
			}
			row := []tele.InlineButton{{Text: label, URL: u}}
			if hd := hdLinks[i]; isAbsHTTPURL(hd) {
				row = append(row, tele.InlineButton{Text: "HD Video", URL: hd})
			}
			rows = append(rows, row)
		}
	}
	if cfg.ShowDeleteButton && senderID != 0 {
		delBtn := tele.InlineButton{Text: "🗑️", Data: fmt.Sprintf("del:%d", senderID)}
		if len(rows) == 1 && len(rows[0]) < 3 {
			rows[0] = append(rows[0], delBtn)
		} else {
			rows = append(rows, []tele.InlineButton{delBtn})
		}
	}
	return rows
}

func buildAlbumLinkFooter(urls []string, hdLinks map[int]string) string {
	var parts []string
	for i, u := range urls {
		if !isAbsHTTPURL(u) {
			continue
		}
		label := "Original Link"
		if len(urls) > 1 {
			label = fmt.Sprintf("Original Link #%d", i+1)
		}
		parts = append(parts, fmt.Sprintf(`<a href="%s">%s</a>`, html.EscapeString(u), label))
		if hd := hdLinks[i]; isAbsHTTPURL(hd) {
			parts = append(parts, fmt.Sprintf(`<a href="%s">HD Video</a>`, html.EscapeString(hd)))
		}
	}
	return strings.Join(parts, " · ")
}

func isAbsHTTPURL(raw string) bool {
	u, err := url.ParseRequestURI(raw)
	if err != nil || !u.IsAbs() || u.Host == "" {
		return false
	}
	return u.Scheme == "http" || u.Scheme == "https"
}

func isPermissionError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "message can't be deleted") ||
		strings.Contains(msg, "not enough rights") ||
		strings.Contains(msg, "administrator rights") ||
		strings.Contains(msg, "forbidden")
}
