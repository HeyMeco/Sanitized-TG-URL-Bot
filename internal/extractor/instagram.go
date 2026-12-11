package extractor

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"sanitizetelebot/instagram"
	"sanitizetelebot/internal/cleaner"
	"sanitizetelebot/internal/media"
)

// Instagram downloads public Instagram posts, reels, and carousels directly
// into RAM using the local HTML parser in package instagram.
type Instagram struct {
	Client       *instagram.Client
	HTTP         *http.Client
	VideoHTTP    *http.Client
	DefaultProxy string
	FetchTimeout time.Duration
}

// NewInstagram builds an Instagram extractor with sensible defaults.
func NewInstagram(httpClient, videoHTTPClient *http.Client, defaultProxy string) *Instagram {
	return &Instagram{
		Client:       &instagram.Client{HTTP: httpClient},
		HTTP:         httpClient,
		VideoHTTP:    videoHTTPClient,
		DefaultProxy: strings.TrimSpace(defaultProxy),
		FetchTimeout: 30 * time.Second,
	}
}

func (ig *Instagram) Name() string { return "instagram" }

func (ig *Instagram) Match(u *url.URL) bool {
	return u != nil && instagram.IsInstagramHost(u.Host)
}

func (ig *Instagram) Process(ctx context.Context, u *url.URL, req Request) Result {
	res := Result{Platform: ig.Name(), URL: u, Outcome: OutcomeNone}
	if req.Mode == ModeOff || !ig.Match(u) {
		return res
	}

	timeout := ig.FetchTimeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}

	link := instagram.ParseLink(u)
	if link.Kind == instagram.KindShare {
		rctx, cancel := context.WithTimeout(ctx, timeout)
		resolved, err := ig.Client.ResolveShare(rctx, u.String())
		cancel()
		if err != nil {
			res.Err = err
			return res
		}
		canonical, err := url.Parse(instagram.PostURL(resolved.Shortcode, resolved.IsReel))
		if err != nil {
			res.Err = err
			return res
		}
		res.URL, res.Changed, link = canonical, true, resolved
		res.Outcome = OutcomeCleaned
	}

	if cleaned := cleaner.Default.Clean(res.URL); cleaned.Changed {
		res.URL = cleaned.URL
		res.Changed = true
		res.Outcome = OutcomeCleaned
	}

	if link.Kind != instagram.KindPost {
		return res
	}

	proxyHost := req.ProxyHost
	if proxyHost == "" {
		proxyHost = ig.DefaultProxy
	}

	if req.FetchMedia && req.Mode == ModeMedia {
		fctx, cancel := context.WithTimeout(ctx, timeout)
		post, err := ig.Client.FetchPost(fctx, link.Shortcode)
		cancel()
		if err == nil {
			items, dlErr := ig.downloadItems(ctx, post.Items, req.Budget)
			if dlErr == nil {
				res.Media = items
				res.Note = instagramNote(post)
				res.Changed = true
				res.Outcome = OutcomeMedia
				return res
			}
			err = dlErr
		}
		res.Err = err
		res.Outcome = OutcomeFallback
	}

	if req.Mode == ModeProxy || (req.Mode == ModeMedia && proxyHost != "") {
		if rewritten, ok := rewriteHost(res.URL, proxyHost); ok {
			res.URL = rewritten
			res.Changed = true
			if res.Outcome != OutcomeFallback {
				res.Outcome = OutcomeProxy
			}
		}
	}
	return res
}

func (ig *Instagram) downloadItems(ctx context.Context, items []instagram.MediaItem, budget *media.MemoryBudget) ([]media.Item, error) {
	header := http.Header{}
	header.Set("User-Agent", instagram.UserAgent)
	header.Set("Referer", "https://www.instagram.com/")

	sem := make(chan struct{}, media.MaxMediaPerAlbum)
	var wg sync.WaitGroup
	out := make([]media.Item, len(items))
	errs := make([]error, len(items))

	for i, item := range items {
		wg.Add(1)
		go func(idx int, item instagram.MediaItem) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			opts := media.DownloadOptions{
				Client:     ig.HTTP,
				DefaultExt: ".jpg",
				MaxBytes:   media.MaxPhotoUploadBytes,
				Header:     header,
				Budget:     budget,
			}
			if item.Type == instagram.Video {
				opts = media.DownloadOptions{
					Client:     ig.VideoHTTP,
					DefaultExt: ".mp4",
					MaxBytes:   media.MaxVideoUploadBytes,
					Header:     header,
					Budget:     budget,
				}
			}

			data, name, mime, err := media.DownloadToMemory(ctx, item.URL, opts)
			if err != nil {
				errs[idx] = err
				return
			}
			m := media.Item{
				Data:     data,
				FileName: name,
				MIME:     mime,
				IsVideo:  item.Type == instagram.Video,
				Width:    item.Width,
				Height:   item.Height,
			}
			if m.IsVideo {
				meta := media.ParseMP4Meta(data)
				if m.Width == 0 || m.Height == 0 {
					m.Width, m.Height = meta.Width, meta.Height
				}
				if meta.Duration > 0 {
					m.Duration = meta.Duration
				}
			}
			out[idx] = m
		}(i, item)
	}
	wg.Wait()

	for _, err := range errs {
		if err != nil {
			budget.ReleaseItems(out)
			return nil, err
		}
	}
	return out, nil
}

func instagramNote(post *instagram.Post) string {
	// Instagram captions often use U+2063 (invisible separator) for spacing.
	return media.PostNote("Instagram", post.Username, strings.ReplaceAll(post.Caption, "\u2063", ""))
}
