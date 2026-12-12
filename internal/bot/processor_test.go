package bot

import (
	"context"
	"strings"
	"testing"
	"unicode/utf16"

	tele "gopkg.in/telebot.v4"

	"sanitizetelebot/internal/cleaner"
	"sanitizetelebot/internal/extractor"
	"sanitizetelebot/internal/obs"
	"sanitizetelebot/internal/settings"
)

func u16(s string) int { return len(utf16.Encode([]rune(s))) }

func newTestProcessor() *Processor {
	reg := extractor.NewRegistry(
		extractor.NewTwitter(nil, nil),
		extractor.NewReddit(nil),
	)
	return &Processor{
		Cleaner:  cleaner.Default,
		Registry: reg,
		Metrics:  obs.NewMetrics(),
	}
}

func TestProcessorPreservesEntitiesAndCleansURLs(t *testing.T) {
	proc := newTestProcessor()
	cfg := settings.DefaultChatSettings(settings.Defaults{})

	text := "Look at this post: https://x.com/alice/status/12345?s=20&t=abc!"
	ent := tele.Entities{
		{Type: tele.EntityBold, Offset: 0, Length: u16("Look at this post:")},
		{Type: tele.EntityURL, Offset: u16("Look at this post: "), Length: u16("https://x.com/alice/status/12345?s=20&t=abc")},
	}

	res := proc.ProcessMessage(context.Background(), text, ent, cfg, false, true)
	if !res.WasSanitized || res.Ignored {
		t.Fatalf("expected sanitized, got %+v", res)
	}
	wantHTML := "<b>Look at this post:</b> https://fixupx.com/alice/status/12345!"
	if res.RenderedHTML != wantHTML {
		t.Errorf("RenderedHTML = %q, want %q", res.RenderedHTML, wantHTML)
	}
}

func TestProcessorNoCutAndAnonWholeWord(t *testing.T) {
	proc := newTestProcessor()
	cfg := settings.DefaultChatSettings(settings.Defaults{})

	// nocut ignores message
	res := proc.ProcessMessage(context.Background(), "nocut https://x.com/a/status/1?s=20", nil, cfg, false, true)
	if !res.Ignored || res.WasSanitized {
		t.Fatalf("expected ignored message, got %+v", res)
	}

	// "anonymous" does NOT trigger anon
	res = proc.ProcessMessage(context.Background(), "anonymous shared https://x.com/a/status/1?s=20", nil, cfg, false, true)
	if res.UseAnon {
		t.Error("expected UseAnon = false for word 'anonymous'")
	}
	if !strings.HasPrefix(res.RenderedHTML, "anonymous shared ") {
		t.Errorf("unexpected RenderedHTML: %q", res.RenderedHTML)
	}

	// standalone "anon" triggers anon in group and strips cleanly
	res = proc.ProcessMessage(context.Background(), "anon https://x.com/a/status/1?s=20", nil, cfg, false, true)
	if !res.UseAnon {
		t.Error("expected UseAnon = true for standalone 'anon'")
	}
	if res.RenderedHTML != "https://fixupx.com/a/status/1" {
		t.Errorf("RenderedHTML = %q", res.RenderedHTML)
	}
}

func TestProcessInlineReturnsMultipleOptions(t *testing.T) {
	proc := newTestProcessor()
	cfg := settings.DefaultChatSettings(settings.Defaults{})

	variants := proc.ProcessInline(context.Background(), "https://x.com/alice/status/99?s=20&t=xyz", cfg)
	if len(variants) != 2 {
		t.Fatalf("expected 2 inline variants (proxy + clean), got %d: %+v", len(variants), variants)
	}
	if variants[0].Kind != "proxy" || variants[0].Text != "https://fixupx.com/alice/status/99" {
		t.Errorf("variant[0] = %+v", variants[0])
	}
	if variants[1].Kind != "clean" || variants[1].Text != "https://x.com/alice/status/99" {
		t.Errorf("variant[1] = %+v", variants[1])
	}

	// Already-clean URL still returns a result so Telegram never spins forever.
	alreadyClean := proc.ProcessInline(context.Background(), "https://golang.org/doc/", cfg)
	if len(alreadyClean) != 1 || alreadyClean[0].Kind != "already_clean" {
		t.Fatalf("expected already_clean variant, got %+v", alreadyClean)
	}
}

func TestBuildActionButtonsIncludesUndoButton(t *testing.T) {
	cfg := settings.DefaultChatSettings(settings.Defaults{})
	rows := buildActionButtons(
		[]string{"https://www.tiktok.com/@a/video/1"},
		map[int]string{0: "https://cdn.example.com/hd.mp4"},
		4242,
		cfg,
	)
	if len(rows) != 1 || len(rows[0]) != 3 {
		t.Fatalf("expected 1 row with 3 buttons (Original, HD, Undo), got %+v", rows)
	}
	if rows[0][2].Data != "del:4242" {
		t.Errorf("delete button data = %q, want del:4242", rows[0][2].Data)
	}
}

func TestBuildAlbumLinkFooterUsesOriginalLink(t *testing.T) {
	single := buildAlbumLinkFooter([]string{"https://example.com/a"}, nil)
	if want := `<a href="https://example.com/a">Original Link</a>`; single != want {
		t.Errorf("single footer = %q, want %q", single, want)
	}
	multi := buildAlbumLinkFooter([]string{"https://example.com/a", "https://example.com/b"}, nil)
	if !strings.Contains(multi, ">Original Link #1</a>") || !strings.Contains(multi, ">Original Link #2</a>") {
		t.Errorf("multi footer = %q", multi)
	}
}

func TestMayProcessOnlyForActionableLinks(t *testing.T) {
	proc := newTestProcessor()
	cfg := settings.DefaultChatSettings(settings.Defaults{})

	urlEnt := func(prefix, u string) tele.Entities {
		return tele.Entities{{Type: tele.EntityURL, Offset: u16(prefix), Length: u16(u)}}
	}

	cases := []struct {
		name string
		text string
		ent  tele.Entities
		want bool
	}{
		{"plain text", "hello there, how are you?", nil, false},
		{"clean link", "see https://example.com/page", urlEnt("see ", "https://example.com/page"), false},
		{"tracking params", "see https://example.com/page?utm_source=x", urlEnt("see ", "https://example.com/page?utm_source=x"), true},
		{"platform link", "https://x.com/alice/status/12345", urlEnt("", "https://x.com/alice/status/12345"), true},
		{"nocut", "nocut https://x.com/alice/status/12345", urlEnt("nocut ", "https://x.com/alice/status/12345"), false},
	}
	for _, tc := range cases {
		if got := proc.MayProcess(tc.text, tc.ent, cfg); got != tc.want {
			t.Errorf("%s: MayProcess = %v, want %v", tc.name, got, tc.want)
		}
	}
}
