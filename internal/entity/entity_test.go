package entity

import (
	"testing"
	"unicode/utf16"

	tele "gopkg.in/telebot.v4"
)

func u16Len(s string) int {
	return len(utf16.Encode([]rune(s)))
}

func TestExtractURLSpansWithPunctuationAndEntities(t *testing.T) {
	// Plain text fallback with parens, exclamation mark, and balanced wiki parens.
	raw := "Look (https://x.com/u/status/1?s=20)! Also https://en.wikipedia.org/wiki/Go_(programming_language)."
	spans := ExtractURLSpans(raw, nil)
	if len(spans) != 2 {
		t.Fatalf("got %d spans, want 2: %+v", len(spans), spans)
	}
	if spans[0].RawURL != "https://x.com/u/status/1?s=20" {
		t.Errorf("span[0] = %q", spans[0].RawURL)
	}
	if spans[1].RawURL != "https://en.wikipedia.org/wiki/Go_(programming_language)" {
		t.Errorf("span[1] = %q", spans[1].RawURL)
	}

	// Telegram entities with emoji (UTF-16 surrogate pair!) and a text_link.
	msg := "🔥 Check this link"
	ent := tele.Entities{
		{Type: tele.EntityBold, Offset: u16Len("🔥 "), Length: u16Len("Check")},
		{Type: tele.EntityTextLink, Offset: u16Len("🔥 Check "), Length: u16Len("this link"), URL: "https://example.com/?fbclid=123"},
	}
	spans = ExtractURLSpans(msg, ent)
	if len(spans) != 1 || !spans[0].IsTextLink || spans[0].RawURL != "https://example.com/?fbclid=123" {
		t.Fatalf("unexpected text_link spans: %+v", spans)
	}

	rendered := RenderHTML(msg, ent, spans, RenderOptions{
		URLReplacements: map[int]string{0: "https://example.com/"},
	})
	want := `🔥 <b>Check</b> <a href="https://example.com/">this link</a>`
	if rendered != want {
		t.Errorf("RenderHTML =\n%q\nwant:\n%q", rendered, want)
	}
}

func TestWholeWordAnonAndNoCut(t *testing.T) {
	// Should NOT match substrings in words or URLs.
	text1 := "Read the anonymous canon at https://example.com/anon/nocut?utm_source=x"
	spans1 := ExtractURLSpans(text1, nil)
	if HasKeywordAnon(text1, spans1) {
		t.Error("false positive anon on 'anonymous' / 'canon' / URL")
	}
	if HasKeywordNoCut(text1, spans1) {
		t.Error("false positive nocut inside URL")
	}

	// SHOULD match standalone words (case-insensitive) and cleanly strip anon.
	text2 := "ANON check https://x.com/a/status/1?s=20 please"
	spans2 := ExtractURLSpans(text2, nil)
	if !HasKeywordAnon(text2, spans2) {
		t.Error("expected HasKeywordAnon = true")
	}
	got := RenderHTML(text2, nil, spans2, RenderOptions{
		URLReplacements: map[int]string{0: "https://fixupx.com/a/status/1"},
		StripAnon:       true,
	})
	want := "check https://fixupx.com/a/status/1 please"
	if got != want {
		t.Errorf("RenderHTML with StripAnon = %q, want %q", got, want)
	}

	text3 := "Please NoCut https://x.com/a/status/1"
	spans3 := ExtractURLSpans(text3, nil)
	if !HasKeywordNoCut(text3, spans3) {
		t.Error("expected HasKeywordNoCut = true")
	}
}

func TestRenderHTMLPreservesSpoilerAndEscapesHTML(t *testing.T) {
	msg := "a < b & secret https://x.com/a/status/1?s=20"
	ent := tele.Entities{
		{Type: tele.EntitySpoiler, Offset: u16Len("a < b & "), Length: u16Len("secret")},
		{Type: tele.EntityURL, Offset: u16Len("a < b & secret "), Length: u16Len("https://x.com/a/status/1?s=20")},
	}
	spans := ExtractURLSpans(msg, ent)
	got := RenderHTML(msg, ent, spans, RenderOptions{
		URLReplacements: map[int]string{0: "https://fixupx.com/a/status/1"},
	})
	want := "a &lt; b &amp; <tg-spoiler>secret</tg-spoiler> https://fixupx.com/a/status/1"
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}
