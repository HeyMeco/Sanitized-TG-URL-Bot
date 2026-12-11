// Package extractor provides pluggable, pure-RAM media and embed extractors
// for social platforms (Instagram, TikTok, X/Twitter, Reddit, and optional
// yt-dlp streaming fallback).
package extractor

import (
	"context"
	"net/url"
	"strings"

	"sanitizetelebot/internal/media"
)

// PlatformMode controls how a platform extractor handles matching URLs.
type PlatformMode string

const (
	ModeMedia     PlatformMode = "media" // Download media into RAM and upload to Telegram (fallback to proxy/clean link)
	ModeProxy     PlatformMode = "proxy" // Rewrite host to an embed proxy (e.g. fixupx.com, tnktok.com, rxddit.com)
	ModeCleanOnly PlatformMode = "clean" // Strip tracking parameters only; no download or proxy rewrite
	ModeOff       PlatformMode = "off"   // Do not touch platform-specific behavior
)

// Outcome classifies what an extractor did, for logging and Prometheus metrics.
type Outcome string

const (
	OutcomeNone     Outcome = "none"
	OutcomeCleaned  Outcome = "cleaned"
	OutcomeProxy    Outcome = "proxy"
	OutcomeMedia    Outcome = "media"
	OutcomeFallback Outcome = "fallback"
)

// Request configures one extraction attempt.
type Request struct {
	Mode       PlatformMode
	FetchMedia bool
	ProxyHost  string
	Budget     *media.MemoryBudget
}

// Result is the output of processing one URL with a Platform extractor.
type Result struct {
	Platform   string
	URL        *url.URL
	Changed    bool
	Media      []media.Item // Pure RAM; never stored on disk.
	Note       string
	HDVideoURL string
	Outcome    Outcome
	Err        error
}

// Platform handles a specific social media service.
type Platform interface {
	Name() string
	Match(u *url.URL) bool
	Process(ctx context.Context, u *url.URL, req Request) Result
}

// Registry holds ordered platform extractors.
type Registry struct {
	platforms []Platform
}

// NewRegistry creates a Registry from the given platforms.
func NewRegistry(platforms ...Platform) *Registry {
	return &Registry{platforms: platforms}
}

// Match returns the first Platform that handles u, or nil.
func (r *Registry) Match(u *url.URL) Platform {
	if r == nil || u == nil {
		return nil
	}
	for _, p := range r.platforms {
		if p.Match(u) {
			return p
		}
	}
	return nil
}

func rewriteHost(u *url.URL, newHost string) (*url.URL, bool) {
	newHost = strings.TrimSpace(newHost)
	if newHost == "" || strings.EqualFold(u.Host, newHost) {
		return u, false
	}
	cp := *u
	cp.Host = newHost
	return &cp, true
}
