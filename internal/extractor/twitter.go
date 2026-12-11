package extractor

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"

	"sanitizetelebot/internal/media"
	"sanitizetelebot/internal/netutil"
)

const (
	DefaultTwitterProxy = "fixupx.com"
	defaultFxTwitterAPI = "https://api.fxtwitter.com"
)

var tweetPathRe = regexp.MustCompile(`^/([^/]+)/status/(\d+)`)

type fxTwitterResp struct {
	Code  int `json:"code"`
	Tweet *struct {
		Text   string `json:"text"`
		Author struct {
			ScreenName string `json:"screen_name"`
			Name       string `json:"name"`
		} `json:"author"`
		Media *struct {
			All []fxMedia `json:"all"`
		} `json:"media"`
	} `json:"tweet"`
}

type fxMedia struct {
	Type     string  `json:"type"` // "photo", "video", "gif"
	URL      string  `json:"url"`
	Width    int     `json:"width"`
	Height   int     `json:"height"`
	Duration float64 `json:"duration"`
}

// Twitter handles x.com and twitter.com links. In proxy mode it rewrites the
// host to fixupx.com (or a group-configured proxy). In media mode it fetches
// tweet media into RAM via the public FxTwitter JSON API and falls back to the
// proxy host for text-only tweets or on error.
type Twitter struct {
	HTTP         *http.Client
	VideoHTTP    *http.Client
	APIBaseURL   string // Overridable for tests
	DefaultProxy string
}

// NewTwitter creates a Twitter/X extractor.
func NewTwitter(httpClient, videoHTTPClient *http.Client) *Twitter {
	return &Twitter{
		HTTP:         httpClient,
		VideoHTTP:    videoHTTPClient,
		APIBaseURL:   defaultFxTwitterAPI,
		DefaultProxy: DefaultTwitterProxy,
	}
}

func (tw *Twitter) Name() string { return "twitter" }

func (tw *Twitter) Match(u *url.URL) bool {
	if u == nil {
		return false
	}
	return netutil.HostMatches(u.Host, "x.com") || netutil.HostMatches(u.Host, "twitter.com")
}

func (tw *Twitter) Process(ctx context.Context, u *url.URL, req Request) Result {
	res := Result{Platform: tw.Name(), URL: u, Outcome: OutcomeNone}
	if req.Mode == ModeOff || !tw.Match(u) {
		return res
	}

	proxyHost := req.ProxyHost
	if proxyHost == "" {
		proxyHost = tw.DefaultProxy
	}

	m := tweetPathRe.FindStringSubmatch(u.Path)
	if m != nil && req.FetchMedia && req.Mode == ModeMedia {
		items, note, err := tw.fetchTweetMedia(ctx, m[1], m[2], req.Budget)
		if err == nil && len(items) > 0 {
			res.Media = items
			res.Note = note
			res.Changed = true
			res.Outcome = OutcomeMedia
			return res
		}
		if err != nil {
			res.Err = err
			res.Outcome = OutcomeFallback
		}
	}

	if req.Mode == ModeProxy || req.Mode == ModeMedia {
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

func (tw *Twitter) fetchTweetMedia(ctx context.Context, user, statusID string, budget *media.MemoryBudget) ([]media.Item, string, error) {
	base := strings.TrimRight(tw.APIBaseURL, "/")
	if base == "" {
		base = defaultFxTwitterAPI
	}
	apiURL := fmt.Sprintf("%s/%s/status/%s", base, url.PathEscape(user), url.PathEscape(statusID))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL, nil)
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("User-Agent", netutil.BrowserUserAgent)
	req.Header.Set("Accept", "application/json")

	resp, err := tw.HTTP.Do(req)
	if err != nil {
		return nil, "", fmt.Errorf("fxtwitter API request failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("fxtwitter API returned status %s", resp.Status)
	}

	var parsed fxTwitterResp
	if err := json.NewDecoder(resp.Body).Decode(&parsed); err != nil {
		return nil, "", fmt.Errorf("decode fxtwitter JSON: %w", err)
	}
	if parsed.Tweet == nil || parsed.Tweet.Media == nil || len(parsed.Tweet.Media.All) == 0 {
		return nil, "", nil // Text-only tweet; not an error, caller uses proxy.
	}

	all := parsed.Tweet.Media.All
	items := make([]media.Item, len(all))
	errs := make([]error, len(all))
	sem := make(chan struct{}, media.MaxMediaPerAlbum)
	var wg sync.WaitGroup

	for i, fm := range all {
		if fm.URL == "" {
			continue
		}
		wg.Add(1)
		go func(idx int, fm fxMedia) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			isVid := fm.Type == "video" || fm.Type == "gif"
			opts := media.DownloadOptions{
				Client:     tw.HTTP,
				DefaultExt: ".jpg",
				MaxBytes:   media.MaxPhotoUploadBytes,
				Header:     http.Header{"User-Agent": {netutil.BrowserUserAgent}},
				Budget:     budget,
			}
			if isVid {
				opts = media.DownloadOptions{
					Client:     tw.VideoHTTP,
					DefaultExt: ".mp4",
					MaxBytes:   media.MaxVideoUploadBytes,
					Header:     http.Header{"User-Agent": {netutil.BrowserUserAgent}},
					Budget:     budget,
				}
			}
			data, name, mime, err := media.DownloadToMemory(ctx, fm.URL, opts)
			if err != nil {
				errs[idx] = err
				return
			}
			m := media.Item{
				Data:     data,
				FileName: name,
				MIME:     mime,
				IsVideo:  isVid,
				Width:    fm.Width,
				Height:   fm.Height,
				Duration: int(fm.Duration + 0.5),
			}
			if isVid {
				meta := media.ParseMP4Meta(data)
				if m.Width == 0 || m.Height == 0 {
					m.Width, m.Height = meta.Width, meta.Height
				}
				if m.Duration == 0 && meta.Duration > 0 {
					m.Duration = meta.Duration
				}
			}
			items[idx] = m
		}(i, fm)
	}
	wg.Wait()

	var okItems []media.Item
	for i, err := range errs {
		if err != nil {
			budget.ReleaseItems(items)
			return nil, "", err
		}
		if len(items[i].Data) > 0 {
			okItems = append(okItems, items[i])
		}
	}
	if len(okItems) == 0 {
		return nil, "", nil
	}
	return okItems, media.PostNote("X", parsed.Tweet.Author.ScreenName, parsed.Tweet.Text), nil
}
