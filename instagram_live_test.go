package main

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"sanitizetelebot/internal/bot"
	"sanitizetelebot/internal/cleaner"
	"sanitizetelebot/internal/extractor"
	"sanitizetelebot/internal/media"
	"sanitizetelebot/internal/netutil"
	"sanitizetelebot/internal/settings"
)

// TestInstagramLive runs the full fetch + in-RAM download path against
// instagram.com. It is skipped unless IG_LIVE_TEST=1, so `go test ./...` never
// needs network. It never talks to Telegram and never writes media to disk.
//
//	IG_LIVE_TEST=1 go test -run TestInstagramLive -v .
func TestInstagramLive(t *testing.T) {
	if os.Getenv("IG_LIVE_TEST") != "1" {
		t.Skip("set IG_LIVE_TEST=1 to run against instagram.com")
	}

	httpClient := netutil.NewSafeClient(20 * time.Second)
	videoClient := netutil.NewSafeClient(90 * time.Second)
	budget := media.NewMemoryBudget(256 << 20)
	proc := &bot.Processor{
		Cleaner:  cleaner.Default,
		Registry: extractor.NewRegistry(extractor.NewInstagram(httpClient, videoClient, "")),
		HTTP:     httpClient,
		Budget:   budget,
	}
	cfg := settings.DefaultChatSettings(settings.Defaults{InstagramLocalFetch: true})

	tests := []struct {
		name, url, kinds string
	}{
		{"single image", "https://www.instagram.com/p/DfAWBERlz3A/", "p"},
		{"photo carousel", "https://www.instagram.com/p/DeAYvsnn4la/", "ppp"},
		{"mixed carousel", "https://www.instagram.com/p/De-T1-ZiKeQ/", "pvvpv"},
		{"video carousel", "https://www.instagram.com/p/BQ0eAlwhDrw/", "vvv"},
		{"reel", "https://www.instagram.com/reel/Chunk8-jurw/?igsh=test", "v"},
		{"reels path", "https://www.instagram.com/reels/DfAOoAXRg3L/", "v"},
		{"username reel path", "https://www.instagram.com/natgeo/reel/DehZj9wggt0/", "v"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res := proc.ProcessMessage(context.Background(), tt.url, nil, cfg, true, true)
			defer budget.ReleaseItems(res.Media)

			var kinds strings.Builder
			for _, m := range res.Media {
				if len(m.Data) == 0 {
					t.Fatal("empty in-RAM media payload")
				}
				kind := "photo"
				if m.IsVideo {
					kinds.WriteByte('v')
					kind = "video"
				} else {
					kinds.WriteByte('p')
				}
				t.Logf("%s %dx%d %d bytes (RAM)", kind, m.Width, m.Height, len(m.Data))
			}
			t.Logf("text=%q notes=%q", res.PlainText, res.MediaNotes)
			if strings.Contains(res.PlainText, "?") && !strings.Contains(res.PlainText, "img_index") {
				t.Errorf("tracking params left in %q", res.PlainText)
			}
			if kinds.String() != tt.kinds {
				t.Errorf("media kinds = %q, want %q", kinds.String(), tt.kinds)
			}
		})
	}
}
