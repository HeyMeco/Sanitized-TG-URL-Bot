package extractor

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"

	"sanitizetelebot/internal/media"
	"sanitizetelebot/internal/netutil"
)

const (
	defaultTikTokProxy = "tnktok.com"
	defaultTikwmAPIURL = "https://www.tikwm.com/api/"
	defaultTikmateURL  = "https://api.tikmate.app/api/lookup"
)

type tikwmResponse struct {
	Code int       `json:"code"`
	Msg  string    `json:"msg"`
	Data tikwmData `json:"data"`
}

type tikwmData struct {
	Images   []string `json:"images"`
	Play     string   `json:"play"`
	HDPlay   string   `json:"hdplay"`
	HDSize   int64    `json:"hd_size"`
	Duration int      `json:"duration"`
	Title    string   `json:"title"`
	Author   struct {
		UniqueID string `json:"unique_id"`
		Nickname string `json:"nickname"`
	} `json:"author"`
}

type tikmateResponse struct {
	Success bool   `json:"success"`
	Message string `json:"message"`
	ID      string `json:"id"`
	Token   string `json:"token"`
	HDToken string `json:"hd_token"`
	Desc    string `json:"desc"`
	Author  string `json:"author_id"`
}

// TikTok extracts TikTok photo carousels and videos directly into RAM via
// tikwm (with TikMate fallback) and falls back to tnktok.com embed proxy.
type TikTok struct {
	HTTP         *http.Client
	VideoHTTP    *http.Client
	TikwmAPIURL  string // Overridable for tests
	TikmateURL   string // Overridable for tests
	TikmateBase  string // Overridable for tests (default https://tikmate.app)
	DefaultProxy string
}

// NewTikTok builds a TikTok extractor with default endpoints.
func NewTikTok(httpClient, videoHTTPClient *http.Client) *TikTok {
	return &TikTok{
		HTTP:         httpClient,
		VideoHTTP:    videoHTTPClient,
		TikwmAPIURL:  defaultTikwmAPIURL,
		TikmateURL:   defaultTikmateURL,
		TikmateBase:  "https://tikmate.app",
		DefaultProxy: defaultTikTokProxy,
	}
}

func (tt *TikTok) Name() string { return "tiktok" }

func (tt *TikTok) Match(u *url.URL) bool {
	return u != nil && netutil.HostMatches(u.Host, "tiktok.com")
}

func (tt *TikTok) Process(ctx context.Context, u *url.URL, req Request) Result {
	res := Result{Platform: tt.Name(), URL: u, Outcome: OutcomeNone}
	if req.Mode == ModeOff || !tt.Match(u) {
		return res
	}

	isPhoto := strings.Contains(u.Path, "/photo/")
	isVideo := strings.Contains(u.Path, "/video/")
	isLive := strings.Contains(u.Path, "/live")

	// Strip all query parameters for TikTok photo and live links.
	if (isPhoto || isLive) && u.RawQuery != "" {
		cp := *u
		cp.RawQuery = ""
		res.URL = &cp
		res.Changed = true
		res.Outcome = OutcomeCleaned
	}

	if isPhoto {
		if req.FetchMedia && req.Mode == ModeMedia {
			items, note, err := tt.fetchPhotos(ctx, res.URL.String(), req.Budget)
			if err != nil {
				res.Err = err
				res.Outcome = OutcomeFallback
			} else {
				res.Media = items
				res.Note = note
				res.Changed = true
				res.Outcome = OutcomeMedia
			}
		}
		return res
	}

	if isLive {
		return res
	}

	proxyHost := req.ProxyHost
	if proxyHost == "" {
		proxyHost = tt.DefaultProxy
	}

	if isVideo {
		cleanVideoURL := *res.URL
		cleanVideoURL.RawQuery = ""
		if cleanVideoURL.String() != res.URL.String() {
			res.URL = &cleanVideoURL
			res.Changed = true
		}

		if req.FetchMedia && req.Mode == ModeMedia {
			item, hdURL, note, err := tt.fetchVideo(ctx, cleanVideoURL.String(), req.Budget)
			if err == nil {
				res.Media = []media.Item{item}
				res.HDVideoURL = hdURL
				res.Note = note
				res.Changed = true
				res.Outcome = OutcomeMedia
			} else {
				res.Err = err
				res.Outcome = OutcomeFallback
			}
		}

		if req.Mode == ModeProxy || req.Mode == ModeMedia {
			if rewritten, ok := rewriteHost(res.URL, proxyHost); ok {
				res.URL = rewritten
				res.Changed = true
				if res.Outcome == OutcomeNone || res.Outcome == OutcomeCleaned {
					res.Outcome = OutcomeProxy
				}
			}
		}
	}

	return res
}

func (tt *TikTok) fetchPhotos(ctx context.Context, photoPostURL string, budget *media.MemoryBudget) ([]media.Item, string, error) {
	apiURL := fmt.Sprintf("%s?url=%s&hd=1&cursor=0", tt.tikwmURL(), url.QueryEscape(photoPostURL))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL, nil)
	if err != nil {
		return nil, "", fmt.Errorf("create tikwm request: %w", err)
	}
	req.Header.Set("User-Agent", netutil.BrowserUserAgent)

	resp, err := tt.HTTP.Do(req)
	if err != nil {
		return nil, "", fmt.Errorf("tikwm request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("tikwm returned status %s", resp.Status)
	}

	var tw tikwmResponse
	if err := json.NewDecoder(resp.Body).Decode(&tw); err != nil {
		return nil, "", fmt.Errorf("decode tikwm response: %w", err)
	}
	if tw.Code != 0 {
		return nil, "", fmt.Errorf("tikwm error (code %d): %s", tw.Code, tw.Msg)
	}
	if len(tw.Data.Images) == 0 {
		return nil, "", fmt.Errorf("tikwm returned no images")
	}

	sem := make(chan struct{}, media.MaxMediaPerAlbum)
	var wg sync.WaitGroup
	items := make([]media.Item, len(tw.Data.Images))
	errs := make([]error, len(tw.Data.Images))

	for i, imgURL := range tw.Data.Images {
		wg.Add(1)
		go func(idx int, target string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			data, name, mime, err := media.DownloadToMemory(ctx, target, media.DownloadOptions{
				Client:     tt.HTTP,
				DefaultExt: ".jpg",
				MaxBytes:   media.MaxPhotoUploadBytes,
				Header:     http.Header{"User-Agent": {netutil.BrowserUserAgent}},
				Budget:     budget,
			})
			if err != nil {
				errs[idx] = err
				return
			}
			items[idx] = media.Item{Data: data, FileName: name, MIME: mime}
		}(i, imgURL)
	}
	wg.Wait()

	var okItems []media.Item
	var firstErr error
	for i, err := range errs {
		if err == nil && len(items[i].Data) > 0 {
			okItems = append(okItems, items[i])
		} else if err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if len(okItems) == 0 {
		if firstErr != nil {
			return nil, "", fmt.Errorf("all TikTok photo downloads failed: %w", firstErr)
		}
		return nil, "", fmt.Errorf("no TikTok photos downloaded")
	}
	return okItems, media.PostNote("TikTok", tw.Data.Author.UniqueID, tw.Data.Title), nil
}

func (tt *TikTok) fetchVideo(ctx context.Context, videoPostURL string, budget *media.MemoryBudget) (media.Item, string, string, error) {
	item, hdURL, note, tikwmErr := tt.fetchVideoTikwm(ctx, videoPostURL, budget)
	if tikwmErr == nil {
		return item, hdURL, note, nil
	}
	item, hdURL, note, tikmateErr := tt.fetchVideoTikmate(ctx, videoPostURL, budget)
	if tikmateErr == nil {
		return item, hdURL, note, nil
	}
	return media.Item{}, "", "", fmt.Errorf("tikwm: %v; tikmate: %w", tikwmErr, tikmateErr)
}

func (tt *TikTok) fetchVideoTikwm(ctx context.Context, videoPostURL string, budget *media.MemoryBudget) (media.Item, string, string, error) {
	apiURL := fmt.Sprintf("%s?url=%s&hd=1", tt.tikwmURL(), url.QueryEscape(videoPostURL))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL, nil)
	if err != nil {
		return media.Item{}, "", "", fmt.Errorf("create tikwm request: %w", err)
	}
	req.Header.Set("User-Agent", netutil.BrowserUserAgent)

	resp, err := tt.HTTP.Do(req)
	if err != nil {
		return media.Item{}, "", "", fmt.Errorf("tikwm request failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return media.Item{}, "", "", fmt.Errorf("tikwm returned status %s", resp.Status)
	}

	var tw tikwmResponse
	if err := json.NewDecoder(resp.Body).Decode(&tw); err != nil {
		return media.Item{}, "", "", fmt.Errorf("decode tikwm response: %w", err)
	}
	if tw.Code != 0 {
		return media.Item{}, "", "", fmt.Errorf("tikwm error (code %d): %s", tw.Code, tw.Msg)
	}

	d := tw.Data
	sdURL, hdURL := absTikwmURL(d.Play), absTikwmURL(d.HDPlay)
	hdFallback := ""
	if d.HDSize == 0 || d.HDSize <= media.MaxVideoUploadBytes {
		hdFallback = hdURL
	}
	item, err := tt.downloadFirstVideo(ctx, budget, sdURL, hdFallback)
	if err != nil {
		return media.Item{}, "", "", err
	}
	if item.Duration == 0 && d.Duration > 0 {
		item.Duration = d.Duration
	}
	return item, hdURL, media.PostNote("TikTok", d.Author.UniqueID, d.Title), nil
}

func (tt *TikTok) fetchVideoTikmate(ctx context.Context, videoPostURL string, budget *media.MemoryBudget) (media.Item, string, string, error) {
	form := url.Values{"url": {videoPostURL}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tt.tikmateLookupURL(), strings.NewReader(form.Encode()))
	if err != nil {
		return media.Item{}, "", "", fmt.Errorf("create tikmate request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("User-Agent", netutil.BrowserUserAgent)
	req.Header.Set("Origin", "https://tikmate.app")
	req.Header.Set("Referer", "https://tikmate.app/")

	resp, err := tt.HTTP.Do(req)
	if err != nil {
		return media.Item{}, "", "", fmt.Errorf("tikmate request failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return media.Item{}, "", "", fmt.Errorf("tikmate returned status %s", resp.Status)
	}

	var tm tikmateResponse
	if err := json.NewDecoder(resp.Body).Decode(&tm); err != nil {
		return media.Item{}, "", "", fmt.Errorf("decode tikmate response: %w", err)
	}
	if !tm.Success || tm.ID == "" || (tm.Token == "" && tm.HDToken == "") {
		return media.Item{}, "", "", fmt.Errorf("tikmate error: %s", tm.Message)
	}

	base := strings.TrimRight(tt.TikmateBase, "/")
	if base == "" {
		base = "https://tikmate.app"
	}
	makeURL := func(token string) string {
		if token == "" {
			return ""
		}
		return fmt.Sprintf("%s/download/%s/%s.mp4", base, url.PathEscape(token), url.PathEscape(tm.ID))
	}
	sdURL, hdURL := makeURL(tm.Token), makeURL(tm.HDToken)
	item, err := tt.downloadFirstVideo(ctx, budget, sdURL, hdURL)
	if err != nil {
		return media.Item{}, "", "", err
	}
	return item, hdURL, media.PostNote("TikTok", tm.Author, tm.Desc), nil
}

func (tt *TikTok) downloadFirstVideo(ctx context.Context, budget *media.MemoryBudget, urls ...string) (media.Item, error) {
	lastErr := fmt.Errorf("no video URL available")
	for _, u := range urls {
		if u == "" {
			continue
		}
		data, name, mime, err := media.DownloadToMemory(ctx, u, media.DownloadOptions{
			Client:     tt.VideoHTTP,
			DefaultExt: ".mp4",
			MaxBytes:   media.MaxVideoUploadBytes,
			Header:     http.Header{"User-Agent": {netutil.BrowserUserAgent}},
			Budget:     budget,
		})
		if err != nil {
			lastErr = err
			continue
		}
		if !media.IsMP4(data) {
			budget.Release(int64(len(data)))
			lastErr = fmt.Errorf("download from %s is not a valid MP4", u)
			continue
		}
		meta := media.ParseMP4Meta(data)
		return media.Item{
			Data:     data,
			FileName: name,
			MIME:     mime,
			IsVideo:  true,
			Width:    meta.Width,
			Height:   meta.Height,
			Duration: meta.Duration,
		}, nil
	}
	return media.Item{}, lastErr
}

func (tt *TikTok) tikwmURL() string {
	if tt.TikwmAPIURL != "" {
		return tt.TikwmAPIURL
	}
	return defaultTikwmAPIURL
}

func (tt *TikTok) tikmateLookupURL() string {
	if tt.TikmateURL != "" {
		return tt.TikmateURL
	}
	return defaultTikmateURL
}

func absTikwmURL(u string) string {
	if u == "" || strings.HasPrefix(u, "http://") || strings.HasPrefix(u, "https://") {
		return u
	}
	return "https://www.tikwm.com/" + strings.TrimPrefix(u, "/")
}
