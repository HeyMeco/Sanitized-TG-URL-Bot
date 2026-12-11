[![Build and Upload Artifacts](https://github.com/HeyMeco/Sanitized-TG-URL-Bot/actions/workflows/go.yml/badge.svg)](https://github.com/HeyMeco/Sanitized-TG-URL-Bot/actions/workflows/go.yml)
# Sanitized-TG-URL-Bot

Telegram bot written in Go that strips tracking parameters, unwraps redirect wrappers, preserves message formatting & Forum Topics, and downloads supported social media **purely in RAM** (never writing media files to disk) to repost clean photos, videos, or albums.

Add it to your group chat or use it privately: [@sanitizeurlbot](https://t.me/sanitizeurlbot)

## Usage
- Send, forward, or edit a message with a link (or attach a link in a photo/video caption); the bot cleans it and reposts it with original formatting intact.
- Include `nocut` (as a standalone word) anywhere in the message to make the bot ignore it.
- In groups, include `anon` (as a standalone word) to repost without the `@user said:` prefix.
- Run `/settings` (admins in groups, anyone in private chats) to toggle per-chat behavior:
  - Delete original message, silent reposts, anonymous default, expandable captions, Original Link button, and sender/admin **🗑️ undo** button.
  - Per-platform mode (`media` / `proxy` / `clean` / `off`) and custom X/Twitter proxy (`fixupx.com`, `fxtwitter.com`, `vxtwitter.com`).
- Inline mode: type `@sanitizeurlbot <link>` in any chat to choose between an **Embed-Friendly Link** and a **Clean Link**.

## Run with Docker
```bash
docker run -d \
  -e TELEGRAM_BOT_TOKEN=<your-token> \
  mecoblock/sanitizetelebot
```

Or with `compose.yml`:
```yaml
services:
  sanitizetelebot:
    image: mecoblock/sanitizetelebot
    environment:
      - TELEGRAM_BOT_TOKEN=# Your token here
      - HEALTH_ADDR=:8080
      - RAM_BUDGET_MB=1024
```

## Build & Run Locally
1. Get a Telegram Bot Token from BotFather.
2. Clone the repo and build: `go build .`
3. Set `TELEGRAM_BOT_TOKEN` (or place the token in `token.txt`).
4. Run `./sanitizetelebot`.

All logs use structured `log/slog` with automatic bot-token redaction.

## Configuration

| Environment variable | Default | Effect |
| --- | --- | --- |
| `TELEGRAM_BOT_TOKEN` | _(reads `token.txt`)_ | Telegram Bot API token. |
| `INSTAGRAM_LOCAL_FETCH` | `true` | Set to `false` to default Instagram to link-only/proxy instead of local media downloads. |
| `INSTAGRAM_FALLBACK_HOST` | _(empty)_ | e.g. `eeinstagram.com`: rewrite Instagram post links when local fetching is off or fails. |
| `SETTINGS_FILE` | `settings.json` | Path for persisted per-chat `/settings`. Set to `none` for pure in-memory settings. |
| `BOT_WORKERS` | `8` | Concurrent message worker goroutines (max 2 concurrent jobs per chat). |
| `RAM_BUDGET_MB` | `1024` | Global RAM cap in MiB (default 1 GiB) for concurrent in-flight media downloads (never written to disk). |
| `YTDLP_ENABLED` | `false` | Opt-in RAM-streaming fallback (`yt-dlp -o -`) for YouTube Shorts, Bluesky, Twitch Clips, Facebook Reels, and Threads when `yt-dlp` is on `PATH`. |
| `HEALTH_ADDR` | _(disabled)_ | If set (e.g. `:8080`), serves `/healthz` and Prometheus `/metrics`. |
| `LOG_LEVEL` | `info` | `debug`, `info`, `warn`, or `error`. |

## Platform Specifics

All outbound HTTP requests use an SSRF-protected dialer (blocking loopback, private, and link-local IPs) and strict hostname matching. Media downloads stay strictly in RAM with a pure-Go MP4 box parser extracting accurate video width, height (including 90°/270° rotation), and duration.

### General Link Cleaning
- ClearURLs-style exact, wildcard (`utm_*`, `ga_*`, `pk_*`, `itm_*`), and domain-scoped rules (`internal/cleaner/rules.go`).
- Unwraps redirect wrappers (`google.com/url`, `l.instagram.com`, `l.facebook.com/l.php`, `out.reddit.com`, `youtube.com/redirect`).
- Canonicalizes Amazon product links to `https://www.amazon.<tld>/dp/<ASIN>` and expands allowlisted shortlinks (`vm.tiktok.com`, `vt.tiktok.com`, `pro.tiktok.com`, `tiktok.com/t/`, `amzn.to`, `a.co`, `redd.it`, `reddit.com/r/.../s/...`, `fb.watch`, `pin.it`, `t.co`).

### Instagram
Posts, carousels (including mixed photo/video), reels, and `/tv/` links are parsed directly from public post pages without a third-party proxy and streamed from RAM to Telegram. `/share/` links are resolved to canonical post URLs, and only `img_index` and `q` query parameters are kept.

To inspect Instagram parsing without Telegram:
```bash
go run ./cmd/igprobe https://www.instagram.com/p/<shortcode>/
IG_LIVE_TEST=1 go test -run TestInstagramLive -v .
```

### TikTok
- Short links (`vm.tiktok.com`, `vt.tiktok.com`, `pro.tiktok.com`, `/t/`) are expanded first.
- Photo posts (`/photo/`) and videos (`/video/`) are downloaded directly into RAM via `tikwm.com` (with `TikMate` fallback for videos), with an **HD Video** button when available and `tnktok.com` as the link/fallback host.

### X / Twitter
- Defaults to rewriting `x.com` / `twitter.com` to `fixupx.com` (customizable per chat to `fxtwitter.com` or `vxtwitter.com`).
- Can be switched to `media` mode in `/settings` to download photos/videos into RAM via the FxTwitter API with automatic proxy fallback.

### Reddit
- Resolves `/r/<sub>/s/<share_id>` and `redd.it` links, strips `share_id`/`rdt`, and defaults to `rxddit.com` (or `media` mode in `/settings` for native image/gallery uploads in RAM).
