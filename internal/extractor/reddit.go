package extractor

import (
	"context"
	"encoding/json"
	"fmt"
	"html"
	"net/http"
	"net/url"
	"strings"
	"sync"

	"sanitizetelebot/internal/media"
	"sanitizetelebot/internal/netutil"
	"sanitizetelebot/internal/version"
)

const DefaultRedditProxy = "rxddit.com"

// Reddit handles reddit.com links. In proxy mode it rewrites the host to
// rxddit.com (or a custom proxy). In media mode it fetches Reddit post JSON
// and downloads images/galleries directly into RAM, falling back to rxddit.com
// for DASH-only videos or text posts.
type Reddit struct {
	HTTP         *http.Client
	DefaultProxy string
}

// NewReddit creates a Reddit extractor.
func NewReddit(httpClient *http.Client) *Reddit {
	return &Reddit{
		HTTP:         httpClient,
		DefaultProxy: DefaultRedditProxy,
	}
}

func (rd *Reddit) Name() string { return "reddit" }

func (rd *Reddit) Match(u *url.URL) bool {
	if u == nil {
		return false
	}
	return netutil.HostMatches(u.Host, "reddit.com")
}

func (rd *Reddit) Process(ctx context.Context, u *url.URL, req Request) Result {
	res := Result{Platform: rd.Name(), URL: u, Outcome: OutcomeNone}
	if req.Mode == ModeOff || !rd.Match(u) {
		return res
	}

	proxyHost := req.ProxyHost
	if proxyHost == "" {
		proxyHost = rd.DefaultProxy
	}

	isPost := strings.Contains(u.Path, "/comments/")
	if isPost && req.FetchMedia && req.Mode == ModeMedia {
		items, note, err := rd.fetchPostMedia(ctx, u, req.Budget)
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

	if isPost && (req.Mode == ModeProxy || req.Mode == ModeMedia) {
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

type redditListing struct {
	Data struct {
		Children []struct {
			Data redditPost `json:"data"`
		} `json:"children"`
	} `json:"data"`
}

type redditPost struct {
	Title         string `json:"title"`
	Author        string `json:"author"`
	Subreddit     string `json:"subreddit_name_prefixed"`
	URL           string `json:"url_overridden_by_dest"`
	IsGallery     bool   `json:"is_gallery"`
	PostHint      string `json:"post_hint"`
	GalleryData   *struct {
		Items []struct {
			MediaID string `json:"media_id"`
		} `json:"items"`
	} `json:"gallery_data"`
	MediaMetadata map[string]struct {
		Status string `json:"status"`
		Source struct {
			U string `json:"u"`
			X int    `json:"x"`
			Y int    `json:"y"`
		} `json:"s"`
	} `json:"media_metadata"`
}

func (rd *Reddit) fetchPostMedia(ctx context.Context, u *url.URL, budget *media.MemoryBudget) ([]media.Item, string, error) {
	jsonURL := *u
	jsonURL.RawQuery = "raw_json=1"
	jsonURL.Fragment = ""
	if !strings.HasSuffix(jsonURL.Path, ".json") {
		jsonURL.Path = strings.TrimRight(jsonURL.Path, "/") + ".json"
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, jsonURL.String(), nil)
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("User-Agent", "SanitizedTGURLBot/"+version.Version+" (by /u/sanitizeurlbot)")
	req.Header.Set("Accept", "application/json")

	resp, err := rd.HTTP.Do(req)
	if err != nil {
		return nil, "", fmt.Errorf("reddit JSON request failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("reddit JSON returned status %s", resp.Status)
	}

	var listings []redditListing
	if err := json.NewDecoder(resp.Body).Decode(&listings); err != nil {
		return nil, "", fmt.Errorf("decode reddit JSON: %w", err)
	}
	if len(listings) == 0 || len(listings[0].Data.Children) == 0 {
		return nil, "", nil
	}
	post := listings[0].Data.Children[0].Data

	type imgTarget struct {
		url    string
		width  int
		height int
	}
	var targets []imgTarget

	if post.IsGallery && post.GalleryData != nil && len(post.MediaMetadata) > 0 {
		for _, gi := range post.GalleryData.Items {
			meta, ok := post.MediaMetadata[gi.MediaID]
			if !ok || meta.Source.U == "" {
				continue
			}
			targets = append(targets, imgTarget{
				url:    html.UnescapeString(meta.Source.U),
				width:  meta.Source.X,
				height: meta.Source.Y,
			})
		}
	} else if post.PostHint == "image" && post.URL != "" {
		targets = append(targets, imgTarget{url: html.UnescapeString(post.URL)})
	}

	if len(targets) == 0 {
		return nil, "", nil // Text post or DASH video -> let proxy handle.
	}

	items := make([]media.Item, len(targets))
	errs := make([]error, len(targets))
	sem := make(chan struct{}, media.MaxMediaPerAlbum)
	var wg sync.WaitGroup

	for i, t := range targets {
		wg.Add(1)
		go func(idx int, t imgTarget) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			data, name, mime, err := media.DownloadToMemory(ctx, t.url, media.DownloadOptions{
				Client:     rd.HTTP,
				DefaultExt: ".jpg",
				MaxBytes:   media.MaxPhotoUploadBytes,
				Header:     http.Header{"User-Agent": {netutil.BrowserUserAgent}},
				Budget:     budget,
			})
			if err != nil {
				errs[idx] = err
				return
			}
			items[idx] = media.Item{
				Data:     data,
				FileName: name,
				MIME:     mime,
				Width:    t.width,
				Height:   t.height,
			}
		}(i, t)
	}
	wg.Wait()

	for _, err := range errs {
		if err != nil {
			budget.ReleaseItems(items)
			return nil, "", err
		}
	}
	author := post.Author
	if post.Subreddit != "" && author != "" {
		author = post.Subreddit + " · u/" + author
	}
	return items, media.PostNote("Reddit", author, post.Title), nil
}
