// Package media downloads remote photos and videos purely into RAM (never to
// disk), extracts video metadata directly from in-memory bytes, and converts
// them into Telegram uploadable media items and HTML captions.
package media

import (
	"bytes"
	"context"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"path"
	"strings"
	"sync"

	tele "gopkg.in/telebot.v4"
)

const (
	// Telegram Bot API multipart upload limits.
	MaxPhotoUploadBytes = 10 << 20 // 10 MiB
	MaxVideoUploadBytes = 50 << 20 // 50 MiB

	// Telegram caption and media group limits.
	MaxCaptionRunes     = 1024
	MaxMediaPerAlbum    = 10
	MaxNoteCaptionRunes = 300
)

// Item is a photo or video held purely in RAM, ready to be streamed to Telegram.
type Item struct {
	Data     []byte
	FileName string
	MIME     string
	IsVideo  bool
	Width    int
	Height   int
	Duration int // Seconds; 0 if unknown.
}

// InputMedia turns an in-memory media item into a Telegram Inputtable using
// tele.FromReader so nothing is ever written to disk.
func (m Item) InputMedia(caption string) tele.Inputtable {
	reader := bytes.NewReader(m.Data)
	if m.IsVideo {
		name := m.FileName
		if name == "" {
			name = "video.mp4"
		}
		return &tele.Video{
			File:      tele.FromReader(reader),
			FileName:  name,
			MIME:      m.MIME,
			Width:     m.Width,
			Height:    m.Height,
			Duration:  m.Duration,
			Streaming: true,
			Caption:   caption,
		}
	}
	return &tele.Photo{
		File:    tele.FromReader(reader),
		Width:   m.Width,
		Height:  m.Height,
		Caption: caption,
	}
}

// DownloadOptions configures DownloadToMemory.
type DownloadOptions struct {
	Client     *http.Client
	DefaultExt string
	MaxBytes   int64       // 0 means unlimited (not recommended).
	Header     http.Header // Optional extra headers.
	Budget     *MemoryBudget
}

// MemoryBudget caps total concurrent in-flight RAM held by downloaded media
// across all workers so spikes cannot OOM small containers.
type MemoryBudget struct {
	mu    sync.Mutex
	cond  *sync.Cond
	max   int64
	inUse int64
}

// NewMemoryBudget creates a RAM budget with a maximum byte capacity.
func NewMemoryBudget(maxBytes int64) *MemoryBudget {
	b := &MemoryBudget{max: maxBytes}
	b.cond = sync.NewCond(&b.mu)
	return b
}

// Acquire reserves n bytes (or waits until available or ctx cancels).
// A request larger than max is rejected immediately.
func (b *MemoryBudget) Acquire(ctx context.Context, n int64) error {
	if b == nil || b.max <= 0 || n <= 0 {
		return nil
	}
	if n > b.max {
		return fmt.Errorf("requested %d bytes exceeds total RAM budget %d", n, b.max)
	}
	done := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			b.mu.Lock()
			b.cond.Broadcast()
			b.mu.Unlock()
		case <-done:
		}
	}()
	defer close(done)

	b.mu.Lock()
	defer b.mu.Unlock()
	for b.inUse+n > b.max {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		b.cond.Wait()
	}
	b.inUse += n
	return nil
}

// Release returns n reserved bytes to the RAM budget.
func (b *MemoryBudget) Release(n int64) {
	if b == nil || n <= 0 {
		return
	}
	b.mu.Lock()
	b.inUse -= n
	if b.inUse < 0 {
		b.inUse = 0
	}
	b.cond.Broadcast()
	b.mu.Unlock()
}

// ReleaseItems returns the RAM accounted for by items back to the budget.
func (b *MemoryBudget) ReleaseItems(items []Item) {
	if b == nil {
		return
	}
	var total int64
	for _, it := range items {
		total += int64(len(it.Data))
	}
	b.Release(total)
}

// InUse returns the currently reserved RAM bytes.
func (b *MemoryBudget) InUse() int64 {
	if b == nil {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.inUse
}

// DownloadToMemory fetches mediaURL directly into RAM, enforcing opts.MaxBytes
// and reserving/adjusting opts.Budget when non-nil. On success, the caller owns
// len(data) reserved bytes in opts.Budget and must release them once uploaded.
// Nothing is ever written to disk.
func DownloadToMemory(ctx context.Context, mediaURL string, opts DownloadOptions) ([]byte, string, string, error) {
	client := opts.Client
	if client == nil {
		client = http.DefaultClient
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, mediaURL, nil)
	if err != nil {
		return nil, "", "", fmt.Errorf("failed to create GET request for %s: %w", mediaURL, err)
	}
	for k, v := range opts.Header {
		req.Header[k] = append([]string(nil), v...)
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, "", "", fmt.Errorf("failed to download %s: %w", mediaURL, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, "", "", fmt.Errorf("failed to download %s: status %s", mediaURL, resp.Status)
	}
	if opts.MaxBytes > 0 && resp.ContentLength > opts.MaxBytes {
		return nil, "", "", fmt.Errorf("%s is too large (%d bytes, limit %d)", mediaURL, resp.ContentLength, opts.MaxBytes)
	}

	var reserved int64
	if opts.Budget != nil {
		reserved = resp.ContentLength
		if reserved <= 0 {
			reserved = opts.MaxBytes
		}
		if reserved > 0 {
			if err := opts.Budget.Acquire(ctx, reserved); err != nil {
				return nil, "", "", fmt.Errorf("RAM budget unavailable for %s: %w", mediaURL, err)
			}
		}
	}
	releaseAll := func() {
		if opts.Budget != nil && reserved > 0 {
			opts.Budget.Release(reserved)
			reserved = 0
		}
	}

	var reader io.Reader = resp.Body
	if opts.MaxBytes > 0 {
		reader = io.LimitReader(resp.Body, opts.MaxBytes+1)
	}

	var buf bytes.Buffer
	if resp.ContentLength > 0 && (opts.MaxBytes <= 0 || resp.ContentLength <= opts.MaxBytes) {
		buf.Grow(int(resp.ContentLength))
	}
	if _, err := io.Copy(&buf, reader); err != nil {
		releaseAll()
		return nil, "", "", fmt.Errorf("failed to read response body for %s: %w", mediaURL, err)
	}
	data := buf.Bytes()
	if opts.MaxBytes > 0 && int64(len(data)) > opts.MaxBytes {
		releaseAll()
		return nil, "", "", fmt.Errorf("%s is larger than the %d byte limit", mediaURL, opts.MaxBytes)
	}
	if len(data) == 0 {
		releaseAll()
		return nil, "", "", fmt.Errorf("%s returned empty body", mediaURL)
	}

	if opts.Budget != nil && reserved > 0 {
		actual := int64(len(data))
		if diff := reserved - actual; diff > 0 {
			opts.Budget.Release(diff)
		} else if diff < 0 {
			_ = opts.Budget.Acquire(ctx, -diff)
		}
	}

	mimeType := detectMIME(data, resp.Header.Get("Content-Type"))
	fileName := inferFileName(mediaURL, opts.DefaultExt, mimeType)
	return data, fileName, mimeType, nil
}

// IsMP4 reports whether data begins with an ISO base media "ftyp" box.
func IsMP4(data []byte) bool {
	return len(data) >= 8 && string(data[4:8]) == "ftyp"
}

// IsImage reports whether data looks like a JPEG, PNG, GIF, or WebP image.
func IsImage(data []byte) bool {
	if len(data) < 12 {
		return false
	}
	switch {
	case data[0] == 0xFF && data[1] == 0xD8 && data[2] == 0xFF: // JPEG
		return true
	case bytes.HasPrefix(data, []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1A, '\n'}): // PNG
		return true
	case bytes.HasPrefix(data, []byte("GIF87a")) || bytes.HasPrefix(data, []byte("GIF89a")): // GIF
		return true
	case bytes.HasPrefix(data, []byte("RIFF")) && string(data[8:12]) == "WEBP": // WebP
		return true
	default:
		return false
	}
}

func detectMIME(data []byte, headerCT string) string {
	if IsMP4(data) {
		return "video/mp4"
	}
	detected := http.DetectContentType(data)
	if detected != "application/octet-stream" {
		return detected
	}
	if headerCT != "" {
		if semi := strings.IndexByte(headerCT, ';'); semi >= 0 {
			headerCT = headerCT[:semi]
		}
		return strings.TrimSpace(headerCT)
	}
	return detected
}

func inferFileName(mediaURL, defaultExt, mimeType string) string {
	ext := ""
	if u, err := url.Parse(mediaURL); err == nil {
		if e := strings.ToLower(path.Ext(u.Path)); e != "" && len(e) <= 6 {
			ext = e
		}
	}
	if ext == "" {
		switch mimeType {
		case "video/mp4":
			ext = ".mp4"
		case "image/jpeg":
			ext = ".jpg"
		case "image/png":
			ext = ".png"
		case "image/webp":
			ext = ".webp"
		case "image/gif":
			ext = ".gif"
		default:
			ext = defaultExt
		}
	}
	if ext == ".mp4" || mimeType == "video/mp4" {
		return "video" + ext
	}
	return "media" + ext
}

// BuildMediaCaption returns an HTML caption: baseHTML (already valid Telegram
// HTML) followed by notes (plain text post descriptions) in an expandable
// blockquote. The visible text length is kept within Telegram's 1024-rune limit,
// trimming notes first.
func BuildMediaCaption(baseHTML string, notes []string) string {
	const sep = "\n"
	baseVisible := visibleRuneLen(baseHTML)
	avail := MaxCaptionRunes - baseVisible - len(sep)
	if len(notes) == 0 || avail < 16 {
		if baseVisible <= MaxCaptionRunes {
			return baseHTML
		}
		// Fallback to safely truncated plain text if HTML itself exceeded 1024 visible runes.
		return html.EscapeString(TruncateRunes(stripHTMLTags(baseHTML), MaxCaptionRunes))
	}
	quote := TruncateRunes(strings.Join(notes, "\n\n"), avail)
	return baseHTML + sep + "<blockquote expandable>" + html.EscapeString(quote) + "</blockquote>"
}

// PostNote describes a post as "<Platform> post by <author>: <caption>".
// The author is written without "@" so Telegram doesn't link it to an
// unrelated Telegram user.
func PostNote(platform, author, caption string) string {
	note := platform + " post"
	if author != "" {
		note += " by " + author
	}
	if caption = strings.TrimSpace(caption); caption != "" {
		note += ": " + TruncateRunes(caption, MaxNoteCaptionRunes)
	}
	return note
}

// TruncateRunes shortens s to at most n runes, marking the cut with an ellipsis.
func TruncateRunes(s string, n int) string {
	if n <= 0 {
		return ""
	}
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	if n <= 1 {
		return string(r[:n])
	}
	return strings.TrimRight(string(r[:n-1]), " \n") + "…"
}

func visibleRuneLen(s string) int {
	return len([]rune(stripHTMLTags(s)))
}

func stripHTMLTags(s string) string {
	var out strings.Builder
	out.Grow(len(s))
	inTag := false
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '<':
			inTag = true
		case '>':
			inTag = false
		default:
			if !inTag {
				out.WriteByte(s[i])
			}
		}
	}
	return html.UnescapeString(out.String())
}
