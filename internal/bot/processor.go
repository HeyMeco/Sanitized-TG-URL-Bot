// Package bot implements the Telegram message pipeline, concurrent worker pool,
// interactive /settings menu, sender-only delete controls, and rich inline mode.
package bot

import (
	"context"
	"log/slog"
	"net/http"
	"net/url"

	tele "gopkg.in/telebot.v4"

	"sanitizetelebot/internal/cleaner"
	"sanitizetelebot/internal/entity"
	"sanitizetelebot/internal/extractor"
	"sanitizetelebot/internal/media"
	"sanitizetelebot/internal/obs"
	"sanitizetelebot/internal/settings"
)

const defaultMaxMediaFetchesPerMsg = 5

// ProcessResult is the complete outcome of sanitizing a Telegram message.
type ProcessResult struct {
	RenderedHTML string         // Telegram HTML preserving original formatting
	PlainText    string         // Plain text version (for inline results)
	WasSanitized bool           // True if any URL changed or media was downloaded
	Ignored      bool           // True if the message contained standalone "nocut"
	UseAnon      bool           // True if repost should omit "@user said:"
	Media        []media.Item   // Pure-RAM downloaded photos/videos
	MediaNotes   []string       // Post descriptions for expandable blockquotes
	OriginalURLs []string       // Original URLs found in the message
	CleanedURLs  []string       // Final cleaned/rewritten URLs (aligned with OriginalURLs)
	HDVideoLinks map[int]string // Index into OriginalURLs -> HD download URL
	HasVideo     bool           // True if any downloaded media item is a video

	ram *media.MemoryBudget // Per-message child budget holding Media's RAM
}

// Release returns all RAM held for this result's media to the global budget.
// Safe to call more than once.
func (r *ProcessResult) Release() { r.ram.ReleaseAll() }

// InlineVariant represents one option shown to a user in Telegram inline mode.
type InlineVariant struct {
	Kind        string // "clean", "proxy", "already_clean"
	Title       string
	Description string
	Text        string
}

// Processor orchestrates URL extraction, cleaning, shortlink expansion, and
// pluggable RAM-only platform media extraction.
type Processor struct {
	Cleaner            *cleaner.Cleaner
	Registry           *extractor.Registry
	HTTP               *http.Client
	Budget             *media.MemoryBudget
	Metrics            *obs.Metrics
	Logger             *slog.Logger
	MaxMediaPerMessage int
}

// MayProcess is a cheap, network-free pre-check reporting whether
// ProcessMessage could act on this message: it contains a URL (and no "nocut")
// that is an expandable short link, would be changed by the local cleaner, or
// matches an enabled platform extractor. Used to decide whether to show
// processing feedback (👀 reaction / chat action) at all.
func (p *Processor) MayProcess(text string, entities tele.Entities, cfg settings.ChatSettings) bool {
	spans := entity.ExtractURLSpans(text, entities)
	if len(spans) == 0 || entity.HasKeywordNoCut(text, spans) {
		return false
	}
	cl := p.Cleaner
	if cl == nil {
		cl = cleaner.Default
	}
	for _, sp := range spans {
		u, err := url.Parse(sp.RawURL)
		if err != nil {
			continue
		}
		if p.HTTP != nil && cleaner.ShouldExpandShortURL(u) {
			return true
		}
		if c := cl.Clean(u); c.Changed {
			return true
		}
		if p.Registry != nil {
			if plat := p.Registry.Match(u); plat != nil && cfg.ModeFor(plat.Name()) != extractor.ModeOff {
				return true
			}
		}
	}
	return false
}

// ProcessMessage sanitizes every URL in text (preserving Telegram formatting
// entities) and optionally downloads media into RAM according to cfg.
func (p *Processor) ProcessMessage(
	ctx context.Context,
	text string,
	entities tele.Entities,
	cfg settings.ChatSettings,
	fetchMedia bool,
	isGroup bool,
) ProcessResult {
	var out ProcessResult
	spans := entity.ExtractURLSpans(text, entities)
	if len(spans) == 0 {
		return out
	}

	if entity.HasKeywordNoCut(text, spans) {
		out.Ignored = true
		return out
	}

	hasAnonKeyword := entity.HasKeywordAnon(text, spans)
	out.UseAnon = isGroup && (hasAnonKeyword || cfg.AnonDefault)

	cl := p.Cleaner
	if cl == nil {
		cl = cleaner.Default
	}
	maxMedia := p.MaxMediaPerMessage
	if maxMedia <= 0 {
		maxMedia = defaultMaxMediaFetchesPerMsg
	}

	replacements := make(map[int]string, len(spans))
	mediaFetches := 0
	// Per-message child budget: once this message holds RAM it never blocks
	// waiting for more, so concurrent messages cannot deadlock each other.
	out.ram = p.Budget.Child()

	for i, sp := range spans {
		raw := sp.RawURL
		out.OriginalURLs = append(out.OriginalURLs, raw)
		origIdx := len(out.OriginalURLs) - 1

		parsed, err := url.Parse(raw)
		if err != nil {
			replacements[i] = raw
			out.CleanedURLs = append(out.CleanedURLs, raw)
			continue
		}

		cur := parsed
		changed := false

		// 1. Expand allowlisted short URLs (vm.tiktok.com, vt.tiktok.com, amzn.to, reddit /s/, ...).
		if p.HTTP != nil && cleaner.ShouldExpandShortURL(cur) {
			expanded, didExpand, expErr := cleaner.ExpandShortURL(ctx, p.HTTP, cur)
			if expErr != nil {
				if p.Logger != nil {
					p.Logger.Warn("failed to expand short URL", "url", raw, "err", expErr)
				}
			} else if didExpand {
				cur = expanded
				changed = true
			}
		}

		// 2. General cleaning: unwrap redirects, canonicalize Amazon/Instagram, strip tracking params.
		cleaned := cl.Clean(cur)
		if cleaned.Changed {
			cur = cleaned.URL
			changed = true
		}

		// 3. Platform-specific extraction (media download in RAM or embed proxy).
		if p.Registry != nil {
			if plat := p.Registry.Match(cur); plat != nil {
				mode := cfg.ModeFor(plat.Name())
				canFetch := fetchMedia && mode == extractor.ModeMedia && mediaFetches < maxMedia
				req := extractor.Request{
					Mode:       mode,
					FetchMedia: canFetch,
					ProxyHost:  cfg.ProxyFor(plat.Name()),
					Budget:     out.ram,
				}
				if canFetch {
					mediaFetches++
				}
				exRes := plat.Process(ctx, cur, req)
				if p.Metrics != nil && exRes.Outcome != extractor.OutcomeNone {
					p.Metrics.RecordOutcome(exRes.Platform, string(exRes.Outcome))
				}
				if exRes.Err != nil && p.Logger != nil {
					p.Logger.Warn("platform extraction fallback",
						"platform", exRes.Platform,
						"url", cur.String(),
						"err", exRes.Err,
					)
				}
				if exRes.URL != nil {
					cur = exRes.URL
				}
				if exRes.Changed {
					changed = true
				}
				if len(exRes.Media) > 0 {
					for _, m := range exRes.Media {
						if m.IsVideo {
							out.HasVideo = true
						}
					}
					out.Media = append(out.Media, exRes.Media...)
				}
				if exRes.Note != "" && cfg.ShowCaptions {
					out.MediaNotes = append(out.MediaNotes, exRes.Note)
				}
				if exRes.HDVideoURL != "" {
					if out.HDVideoLinks == nil {
						out.HDVideoLinks = make(map[int]string)
					}
					out.HDVideoLinks[origIdx] = exRes.HDVideoURL
				}
			}
		}

		finalStr := cur.String()
		replacements[i] = finalStr
		out.CleanedURLs = append(out.CleanedURLs, finalStr)
		if changed || finalStr != raw {
			out.WasSanitized = true
			if p.Metrics != nil {
				p.Metrics.URLsCleaned.Add(1)
			}
		}
	}

	if len(out.Media) > 0 {
		out.WasSanitized = true
	}

	stripAnon := isGroup && hasAnonKeyword
	out.RenderedHTML = entity.RenderHTML(text, entities, spans, entity.RenderOptions{
		URLReplacements: replacements,
		StripAnon:       stripAnon,
	})
	out.PlainText = entity.RenderPlain(text, spans, replacements, stripAnon)
	return out
}

// ProcessInline builds multiple inline query options (clean link and embed
// proxy link) without downloading media, always returning at least one helpful
// option when a URL is present.
func (p *Processor) ProcessInline(ctx context.Context, query string, baseCfg settings.ChatSettings) []InlineVariant {
	spans := entity.ExtractURLSpans(query, nil)
	if len(spans) == 0 {
		return nil
	}

	// Variant 1: Clean tracking params only (no proxy host rewrite).
	cleanCfg := baseCfg
	cleanCfg.InstagramMode = extractor.ModeCleanOnly
	cleanCfg.TikTokMode = extractor.ModeCleanOnly
	cleanCfg.TwitterMode = extractor.ModeCleanOnly
	cleanCfg.RedditMode = extractor.ModeCleanOnly
	cleanCfg.YTDLPMode = extractor.ModeOff
	cleanRes := p.ProcessMessage(ctx, query, nil, cleanCfg, false, false)

	// Variant 2: Proxy / embed-friendly host rewrite.
	proxyCfg := baseCfg
	if proxyCfg.InstagramProxy != "" {
		proxyCfg.InstagramMode = extractor.ModeProxy
	} else {
		proxyCfg.InstagramMode = extractor.ModeCleanOnly
	}
	proxyCfg.TikTokMode = extractor.ModeProxy
	proxyCfg.TwitterMode = extractor.ModeProxy
	proxyCfg.RedditMode = extractor.ModeProxy
	proxyCfg.YTDLPMode = extractor.ModeOff
	proxyRes := p.ProcessMessage(ctx, query, nil, proxyCfg, false, false)

	var variants []InlineVariant
	if proxyRes.WasSanitized && proxyRes.PlainText != cleanRes.PlainText {
		variants = append(variants, InlineVariant{
			Kind:        "proxy",
			Title:       "✨ Embed-Friendly Link",
			Description: proxyRes.PlainText,
			Text:        proxyRes.PlainText,
		})
	}
	if cleanRes.WasSanitized {
		variants = append(variants, InlineVariant{
			Kind:        "clean",
			Title:       "🧹 Clean Link (No Trackers)",
			Description: cleanRes.PlainText,
			Text:        cleanRes.PlainText,
		})
	}
	if len(variants) == 0 {
		variants = append(variants, InlineVariant{
			Kind:        "already_clean",
			Title:       "✅ Link Already Clean",
			Description: query,
			Text:        query,
		})
	}
	return variants
}
