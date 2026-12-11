package extractor

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"sanitizetelebot/internal/media"
)

func fakeMP4Bytes() []byte {
	return []byte{0, 0, 0, 0x18, 'f', 't', 'y', 'p', 'i', 's', 'o', 'm', 0, 0, 0, 0}
}

func fakeJPEGBytes() []byte {
	return []byte{0xFF, 0xD8, 0xFF, 0xE0, 0x00, 0x10, 'J', 'F', 'I', 'F', 0x00, 0x01}
}

func TestTikTokVideoAndPhotoInRAM(t *testing.T) {
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/":
			q := r.URL.Query().Get("url")
			if strings.Contains(q, "/photo/") {
				json.NewEncoder(w).Encode(map[string]any{
					"code": 0,
					"data": map[string]any{
						"images": []string{srv.URL + "/img1.jpg", srv.URL + "/img2.jpg"},
						"title":  "Nice slides",
						"author": map[string]any{"unique_id": "alice"},
					},
				})
				return
			}
			json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"play":     srv.URL + "/sd.mp4",
					"hdplay":   srv.URL + "/hd.mp4",
					"hd_size":  1000,
					"duration": 12,
					"title":    "Cool clip",
					"author":   map[string]any{"unique_id": "bob"},
				},
			})
		case "/img1.jpg", "/img2.jpg":
			w.Write(fakeJPEGBytes())
		case "/sd.mp4", "/hd.mp4":
			w.Write(fakeMP4Bytes())
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	tt := NewTikTok(srv.Client(), srv.Client())
	tt.TikwmAPIURL = srv.URL + "/api/"

	// Photo album
	photoURL, _ := url.Parse("https://www.tiktok.com/@alice/photo/12345?_t=abc")
	res := tt.Process(context.Background(), photoURL, Request{Mode: ModeMedia, FetchMedia: true})
	if res.Outcome != OutcomeMedia || len(res.Media) != 2 {
		t.Fatalf("photo outcome=%s media=%d err=%v", res.Outcome, len(res.Media), res.Err)
	}
	if res.URL.RawQuery != "" {
		t.Errorf("expected photo query stripped, got %q", res.URL.String())
	}
	if !strings.Contains(res.Note, "alice") || !strings.Contains(res.Note, "Nice slides") {
		t.Errorf("unexpected note: %q", res.Note)
	}

	// Video download + HD link + proxy rewrite
	vidURL, _ := url.Parse("https://www.tiktok.com/@bob/video/98765")
	res = tt.Process(context.Background(), vidURL, Request{Mode: ModeMedia, FetchMedia: true})
	if res.Outcome != OutcomeMedia || len(res.Media) != 1 || !res.Media[0].IsVideo {
		t.Fatalf("video outcome=%s media=%d err=%v", res.Outcome, len(res.Media), res.Err)
	}
	if !media.IsMP4(res.Media[0].Data) || res.Media[0].Duration != 12 {
		t.Errorf("unexpected video item: len=%d dur=%d", len(res.Media[0].Data), res.Media[0].Duration)
	}
	if res.HDVideoURL != srv.URL+"/hd.mp4" {
		t.Errorf("HDVideoURL = %q", res.HDVideoURL)
	}
	if res.URL.Host != "tnktok.com" {
		t.Errorf("URL host = %q, want tnktok.com", res.URL.Host)
	}
}

func TestTikTokFallsBackToTikmate(t *testing.T) {
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/tikwm":
			w.WriteHeader(http.StatusTooManyRequests)
		case r.URL.Path == "/tikmate":
			json.NewEncoder(w).Encode(map[string]any{
				"success":   true,
				"id":        "999",
				"token":     "tok_sd",
				"hd_token":  "tok_hd",
				"desc":      "From tikmate",
				"author_id": "carol",
			})
		case strings.HasPrefix(r.URL.Path, "/download/"):
			w.Write(fakeMP4Bytes())
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	tt := NewTikTok(srv.Client(), srv.Client())
	tt.TikwmAPIURL = srv.URL + "/tikwm"
	tt.TikmateURL = srv.URL + "/tikmate"
	tt.TikmateBase = srv.URL

	u, _ := url.Parse("https://www.tiktok.com/@carol/video/999")
	res := tt.Process(context.Background(), u, Request{Mode: ModeMedia, FetchMedia: true})
	if res.Outcome != OutcomeMedia || len(res.Media) != 1 {
		t.Fatalf("expected TikMate fallback success, got outcome=%s err=%v", res.Outcome, res.Err)
	}
	if !strings.Contains(res.Note, "carol") {
		t.Errorf("unexpected note: %q", res.Note)
	}
}

func TestTwitterProxyAndMediaModes(t *testing.T) {
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/alice/status/123":
			json.NewEncoder(w).Encode(map[string]any{
				"code": 200,
				"tweet": map[string]any{
					"text":   "Hello X",
					"author": map[string]any{"screen_name": "alice"},
					"media": map[string]any{
						"all": []map[string]any{
							{"type": "photo", "url": srv.URL + "/photo.jpg", "width": 800, "height": 600},
						},
					},
				},
			})
		case "/photo.jpg":
			w.Write(fakeJPEGBytes())
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	tw := NewTwitter(srv.Client(), srv.Client())
	tw.APIBaseURL = srv.URL
	u, _ := url.Parse("https://x.com/alice/status/123")

	// Proxy mode with custom proxy
	proxyRes := tw.Process(context.Background(), u, Request{Mode: ModeProxy, ProxyHost: "vxtwitter.com"})
	if proxyRes.Outcome != OutcomeProxy || proxyRes.URL.Host != "vxtwitter.com" {
		t.Fatalf("proxy mode failed: %+v", proxyRes)
	}

	// Media mode downloads into RAM
	mediaRes := tw.Process(context.Background(), u, Request{Mode: ModeMedia, FetchMedia: true})
	if mediaRes.Outcome != OutcomeMedia || len(mediaRes.Media) != 1 || len(mediaRes.Media[0].Data) == 0 {
		t.Fatalf("media mode failed: %+v", mediaRes)
	}
	if !strings.Contains(mediaRes.Note, "X post by alice: Hello X") {
		t.Errorf("unexpected note: %q", mediaRes.Note)
	}
}

func TestRedditProxyMode(t *testing.T) {
	rd := NewReddit(http.DefaultClient)
	u, _ := url.Parse("https://www.reddit.com/r/golang/comments/abc123/my_post/")
	res := rd.Process(context.Background(), u, Request{Mode: ModeProxy})
	if res.Outcome != OutcomeProxy || res.URL.Host != DefaultRedditProxy {
		t.Fatalf("reddit proxy failed: %+v", res)
	}
}
