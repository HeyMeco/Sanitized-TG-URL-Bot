package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"sanitizetelebot/instagram"
	"sanitizetelebot/internal/bot"
	"sanitizetelebot/internal/cleaner"
	"sanitizetelebot/internal/extractor"
	"sanitizetelebot/internal/media"
	"sanitizetelebot/internal/obs"
	"sanitizetelebot/internal/settings"
)

// newInstagramTestProcessor wires a full Processor backed by the instagram
// HTML fixtures served from an httptest.Server, downloading strictly into RAM.
func newInstagramTestProcessor(t *testing.T, fallbackHost string) (*bot.Processor, *media.MemoryBudget) {
	t.Helper()

	pages := map[string]string{
		"DfAWBERlz3A": "post_single_image.html",
		"DeAYvsnn4la": "post_photo_carousel.html",
		"De-T1-ZiKeQ": "post_mixed_carousel.html",
		"Chunk8-jurw": "post_reel.html",
		"missing":     "post_missing.html",
		"gated":       "post_gated_synthetic.html",
	}
	fixtures := map[string][]byte{}
	for code, name := range pages {
		b, err := os.ReadFile("instagram/testdata/" + name)
		if err != nil {
			t.Fatal(err)
		}
		fixtures[code] = b
	}

	var srv *httptest.Server
	mux := http.NewServeMux()
	mux.HandleFunc("/p/", func(w http.ResponseWriter, r *http.Request) {
		code := strings.Trim(strings.TrimPrefix(r.URL.Path, "/p/"), "/")
		page, ok := fixtures[code]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Write([]byte(strings.ReplaceAll(string(page), "https://scontent-dus1-1.cdninstagram.com", srv.URL+"/cdn")))
	})
	mux.HandleFunc("/cdn/", func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, ".mp4") {
			w.Write([]byte{0, 0, 0, 0x18, 'f', 't', 'y', 'p', 'i', 's', 'o', 'm'})
			return
		}
		w.Write([]byte{0xFF, 0xD8, 0xFF, 0xE0, 0x00, 0x10, 'J', 'F', 'I', 'F'})
	})
	srv = httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	igExt := extractor.NewInstagram(srv.Client(), srv.Client(), fallbackHost)
	igExt.Client = &instagram.Client{HTTP: srv.Client(), BaseURL: srv.URL}

	budget := media.NewMemoryBudget(64 << 20)
	proc := &bot.Processor{
		Cleaner:  cleaner.Default,
		Registry: extractor.NewRegistry(igExt),
		HTTP:     srv.Client(),
		Budget:   budget,
		Metrics:  obs.NewMetrics(),
	}
	return proc, budget
}

func TestSanitizeURLInstagramMediaInRAM(t *testing.T) {
	tests := []struct {
		name      string
		message   string
		wantText  string
		wantKinds string // p = photo, v = video
		wantNote  string
	}{
		{
			name:      "single image",
			message:   "look https://www.instagram.com/p/DfAWBERlz3A/?igsh=MTc4MmM1YmI2Ng==",
			wantText:  "look https://www.instagram.com/p/DfAWBERlz3A/",
			wantKinds: "p",
			wantNote:  "Instagram post by nasa: Wow, so edgy",
		},
		{
			name:      "photo carousel",
			message:   "https://www.instagram.com/p/DeAYvsnn4la/?img_index=1",
			wantText:  "https://www.instagram.com/p/DeAYvsnn4la/?img_index=1",
			wantKinds: "ppp",
			wantNote:  "Instagram post by nasa: Swipe for countless stars",
		},
		{
			name:      "mixed carousel",
			message:   "https://instagram.com/natgeo/p/De-T1-ZiKeQ/",
			wantText:  "https://instagram.com/natgeo/p/De-T1-ZiKeQ/",
			wantKinds: "pvvpv",
			wantNote:  "Instagram post by natgeo: Over the summer",
		},
		{
			name:      "unknown tracking param",
			message:   "https://www.instagram.com/p/DeAYvsnn4la/?xtok=abc123",
			wantText:  "https://www.instagram.com/p/DeAYvsnn4la/",
			wantKinds: "ppp",
			wantNote:  "Instagram post by nasa: Swipe for countless stars",
		},
		{
			name:      "reel",
			message:   "https://www.instagram.com/reel/Chunk8-jurw/?igsh=abc&utm_source=ig_web_copy_link",
			wantText:  "https://www.instagram.com/reel/Chunk8-jurw/",
			wantKinds: "v",
			wantNote:  "Instagram post by instagram: “Gingerton”",
		},
	}

	cfg := settings.DefaultChatSettings(settings.Defaults{InstagramLocalFetch: true})

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			proc, budget := newInstagramTestProcessor(t, "")
			res := proc.ProcessMessage(context.Background(), tt.message, nil, cfg, true, true)
			defer budget.ReleaseItems(res.Media)

			if !res.WasSanitized || res.PlainText != tt.wantText {
				t.Errorf("got text=%q sanitized=%v, want %q", res.PlainText, res.WasSanitized, tt.wantText)
			}
			var kinds strings.Builder
			for _, m := range res.Media {
				if len(m.Data) == 0 {
					t.Errorf("media item has empty in-RAM data")
				}
				if m.IsVideo {
					kinds.WriteByte('v')
				} else {
					kinds.WriteByte('p')
				}
			}
			if kinds.String() != tt.wantKinds {
				t.Errorf("media kinds = %q, want %q", kinds.String(), tt.wantKinds)
			}
			if len(res.MediaNotes) != 1 || !strings.HasPrefix(res.MediaNotes[0], tt.wantNote) {
				t.Errorf("notes = %q, want prefix %q", res.MediaNotes, tt.wantNote)
			}
			budget.ReleaseItems(res.Media)
			res.Media = nil
			if got := budget.InUse(); got != 0 {
				t.Errorf("RAM budget leaked %d bytes after release", got)
			}
		})
	}
}

func TestSanitizeURLInstagramFallback(t *testing.T) {
	proc, budget := newInstagramTestProcessor(t, "")
	cfg := settings.DefaultChatSettings(settings.Defaults{InstagramLocalFetch: true})

	for _, code := range []string{"missing", "gated", "unknown"} {
		res := proc.ProcessMessage(context.Background(), "https://www.instagram.com/p/"+code+"/?igsh=abc", nil, cfg, true, true)
		if len(res.Media) != 0 || res.PlainText != "https://www.instagram.com/p/"+code+"/" || !res.WasSanitized {
			t.Errorf("%s: got %+v", code, res)
		}
	}

	// Already clean link + failed parsing: nothing to do.
	res := proc.ProcessMessage(context.Background(), "https://www.instagram.com/p/missing/", nil, cfg, true, true)
	if res.WasSanitized {
		t.Errorf("clean link with failed parsing should not be reposted: %+v", res)
	}

	// With fallback host configured, failed parsing rewrites the host.
	cfgWithFallback := settings.DefaultChatSettings(settings.Defaults{
		InstagramLocalFetch:   true,
		InstagramFallbackHost: "eeinstagram.com",
	})
	res = proc.ProcessMessage(context.Background(), "https://www.instagram.com/reel/missing/", nil, cfgWithFallback, true, true)
	if res.PlainText != "https://eeinstagram.com/reel/missing/" || !res.WasSanitized || len(res.Media) != 0 {
		t.Errorf("fallback host: got %+v", res)
	}

	// Successful parsing still sends media with the instagram.com link.
	res = proc.ProcessMessage(context.Background(), "https://www.instagram.com/reel/Chunk8-jurw/", nil, cfgWithFallback, true, true)
	defer budget.ReleaseItems(res.Media)
	if res.PlainText != "https://www.instagram.com/reel/Chunk8-jurw/" || len(res.Media) != 1 {
		t.Errorf("fallback host with success: got %+v", res)
	}
}

func TestSanitizeURLInstagramWithoutFetching(t *testing.T) {
	proc, _ := newInstagramTestProcessor(t, "")
	cfg := settings.DefaultChatSettings(settings.Defaults{InstagramLocalFetch: true})

	tests := []struct {
		in, want  string
		sanitized bool
	}{
		{"https://www.instagram.com/p/DfAWBERlz3A/?igshid=abc", "https://www.instagram.com/p/DfAWBERlz3A/", true},
		{"https://www.instagram.com/reel/Chunk8-jurw/", "https://www.instagram.com/reel/Chunk8-jurw/", false},
		{"https://www.instagram.com/p/DeAYvsnn4la/?img_index=3&xtok=abc#frag", "https://www.instagram.com/p/DeAYvsnn4la/?img_index=3", true},
		{"https://www.instagram.com/reel/Chunk8-jurw/?foo=bar", "https://www.instagram.com/reel/Chunk8-jurw/", true},
		{"https://www.instagram.com/stories/natgeo/1234567890?utm_source=ig_story_item_share&srtk=abc", "https://www.instagram.com/stories/natgeo/1234567890", true},
		{"https://www.instagram.com/natgeo/?hl=de&srtk=abc", "https://www.instagram.com/natgeo/", true},
		{"https://www.instagram.com/explore/search/keyword/?q=wolves", "https://www.instagram.com/explore/search/keyword/?q=wolves", false},
		{"https://www.instagram.com/natgeo/profilecard/?igsh=abc", "https://www.instagram.com/natgeo", true},
		{"https://eeinstagram.com/p/DfAWBERlz3A/", "https://eeinstagram.com/p/DfAWBERlz3A/", false},
	}
	for _, tt := range tests {
		res := proc.ProcessMessage(context.Background(), tt.in, nil, cfg, false, false)
		if res.PlainText != tt.want || res.WasSanitized != tt.sanitized || len(res.Media) != 0 {
			t.Errorf("ProcessMessage(%q) = %q sanitized=%v media=%d, want %q sanitized=%v",
				tt.in, res.PlainText, res.WasSanitized, len(res.Media), tt.want, tt.sanitized)
		}
	}

	// Local fetching disabled via settings.
	cfgOff := settings.DefaultChatSettings(settings.Defaults{InstagramLocalFetch: false})
	res := proc.ProcessMessage(context.Background(), "https://www.instagram.com/reel/Chunk8-jurw/?igsh=x", nil, cfgOff, true, true)
	if len(res.Media) != 0 || res.PlainText != "https://www.instagram.com/reel/Chunk8-jurw/" {
		t.Errorf("INSTAGRAM_LOCAL_FETCH=false: got %+v", res)
	}
}
