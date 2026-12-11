// Package settings provides thread-safe, per-chat configuration with optional
// atomic JSON persistence (zero external dependencies, CGO_ENABLED=0 safe).
package settings

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"time"

	"sanitizetelebot/internal/extractor"
)

// ChatSettings configures how the bot behaves in one Telegram chat or group.
type ChatSettings struct {
	DeleteOriginal   bool `json:"delete_original"`
	Silent           bool `json:"silent"`
	AnonDefault      bool `json:"anon_default"`
	ShowCaptions     bool `json:"show_captions"`
	ShowOrigButton   bool `json:"show_orig_button"`
	ShowDeleteButton bool `json:"show_delete_button"`

	InstagramMode  extractor.PlatformMode `json:"instagram_mode"`
	TikTokMode     extractor.PlatformMode `json:"tiktok_mode"`
	TwitterMode    extractor.PlatformMode `json:"twitter_mode"`
	RedditMode     extractor.PlatformMode `json:"reddit_mode"`
	YTDLPMode      extractor.PlatformMode `json:"ytdlp_mode"`
	TwitterProxy   string                 `json:"twitter_proxy"`
	RedditProxy    string                 `json:"reddit_proxy"`
	InstagramProxy string                 `json:"instagram_proxy"`
}

// Defaults carries process-wide defaults (populated from environment variables).
type Defaults struct {
	InstagramLocalFetch   bool
	InstagramFallbackHost string
	YTDLPEnabled          bool
}

// DefaultChatSettings returns the default ChatSettings derived from Defaults.
func DefaultChatSettings(d Defaults) ChatSettings {
	igMode := extractor.ModeMedia
	if !d.InstagramLocalFetch {
		if d.InstagramFallbackHost != "" {
			igMode = extractor.ModeProxy
		} else {
			igMode = extractor.ModeCleanOnly
		}
	}
	ytMode := extractor.ModeOff
	if d.YTDLPEnabled {
		ytMode = extractor.ModeMedia
	}
	return ChatSettings{
		DeleteOriginal:   true,
		Silent:           false,
		AnonDefault:      false,
		ShowCaptions:     true,
		ShowOrigButton:   true,
		ShowDeleteButton: true,
		InstagramMode:    igMode,
		TikTokMode:       extractor.ModeMedia,
		TwitterMode:      extractor.ModeProxy,
		RedditMode:       extractor.ModeProxy,
		YTDLPMode:        ytMode,
		TwitterProxy:     extractor.DefaultTwitterProxy,
		RedditProxy:      extractor.DefaultRedditProxy,
		InstagramProxy:   d.InstagramFallbackHost,
	}
}

// ModeFor returns the configured PlatformMode for platform name.
func (c ChatSettings) ModeFor(platform string) extractor.PlatformMode {
	switch platform {
	case "instagram":
		return c.InstagramMode
	case "tiktok":
		return c.TikTokMode
	case "twitter":
		return c.TwitterMode
	case "reddit":
		return c.RedditMode
	case "ytdlp":
		return c.YTDLPMode
	default:
		return extractor.ModeCleanOnly
	}
}

// ProxyFor returns the configured embed proxy host for platform name.
func (c ChatSettings) ProxyFor(platform string) string {
	switch platform {
	case "instagram":
		return c.InstagramProxy
	case "twitter":
		return c.TwitterProxy
	case "reddit":
		return c.RedditProxy
	default:
		return ""
	}
}

// CycleMode rotates a platform mode through media -> proxy -> clean -> off.
func CycleMode(m extractor.PlatformMode) extractor.PlatformMode {
	switch m {
	case extractor.ModeMedia:
		return extractor.ModeProxy
	case extractor.ModeProxy:
		return extractor.ModeCleanOnly
	case extractor.ModeCleanOnly:
		return extractor.ModeOff
	default:
		return extractor.ModeMedia
	}
}

// CycleTwitterProxy rotates popular X/Twitter embed proxies.
func CycleTwitterProxy(cur string) string {
	switch cur {
	case "fixupx.com":
		return "fxtwitter.com"
	case "fxtwitter.com":
		return "vxtwitter.com"
	default:
		return "fixupx.com"
	}
}

// Store holds per-chat settings in memory and optionally persists them to disk
// via atomic rename. It also tracks chats where message deletion failed due to
// missing admin permissions so the bot avoids spamming failed delete calls.
type Store struct {
	mu           sync.RWMutex
	path         string
	defaults     Defaults
	chats        map[int64]ChatSettings
	noDeleteTill map[int64]time.Time
}

// NewStore opens or initializes a settings Store. Pass path == "" or "none"
// for pure in-memory settings.
func NewStore(path string, defaults Defaults) (*Store, error) {
	if path == "none" {
		path = ""
	}
	s := &Store{
		path:         path,
		defaults:     defaults,
		chats:        make(map[int64]ChatSettings),
		noDeleteTill: make(map[int64]time.Time),
	}
	if path != "" {
		if err := s.load(); err != nil && !errors.Is(err, os.ErrNotExist) {
			return s, err
		}
	}
	return s, nil
}

// Get returns the effective settings for chatID.
func (s *Store) Get(chatID int64) ChatSettings {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if cfg, ok := s.chats[chatID]; ok {
		return cfg
	}
	return DefaultChatSettings(s.defaults)
}

// Update atomically modifies chatID's settings and persists to disk if enabled.
func (s *Store) Update(chatID int64, fn func(*ChatSettings)) (ChatSettings, error) {
	s.mu.Lock()
	cfg, ok := s.chats[chatID]
	if !ok {
		cfg = DefaultChatSettings(s.defaults)
	}
	fn(&cfg)
	s.chats[chatID] = cfg
	err := s.saveLocked()
	s.mu.Unlock()
	return cfg, err
}

// MarkCannotDelete suppresses delete attempts in chatID for ttl (e.g. 15m)
// when Telegram reports missing admin rights.
func (s *Store) MarkCannotDelete(chatID int64, ttl time.Duration) {
	s.mu.Lock()
	s.noDeleteTill[chatID] = time.Now().Add(ttl)
	s.mu.Unlock()
}

// CanAttemptDelete reports whether the bot should try deleting messages in chatID.
func (s *Store) CanAttemptDelete(chatID int64) bool {
	s.mu.RLock()
	until, ok := s.noDeleteTill[chatID]
	s.mu.RUnlock()
	if !ok {
		return true
	}
	return time.Now().After(until)
}

func (s *Store) load() error {
	data, err := os.ReadFile(s.path)
	if err != nil {
		return err
	}
	if len(data) == 0 {
		return nil
	}
	var loaded map[int64]ChatSettings
	if err := json.Unmarshal(data, &loaded); err != nil {
		return err
	}
	if loaded != nil {
		s.chats = loaded
	}
	return nil
}

func (s *Store) saveLocked() error {
	if s.path == "" {
		return nil
	}
	dir := filepath.Dir(s.path)
	if dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0755); err != nil {
			return err
		}
	}
	data, err := json.MarshalIndent(s.chats, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0600); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}
