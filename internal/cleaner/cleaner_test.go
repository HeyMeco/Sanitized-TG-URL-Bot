package cleaner

import (
	"net/url"
	"testing"
)

func TestCleanRulesAccuracy(t *testing.T) {
	tests := []struct {
		name        string
		in          string
		want        string
		wantChanged bool
	}{
		{
			name:        "universal wildcard utm and ga",
			in:          "https://example.com/article?id=42&utm_source=tg&utm_medium=social&ga_session=999&fbclid=abc",
			want:        "https://example.com/article?id=42",
			wantChanged: true,
		},
		{
			name:        "x.com exact match keeps search and tab params",
			in:          "https://x.com/search?q=golang&src=typed_query&tab=live&s=20&t=xyz123&ref_src=twsrc",
			want:        "https://x.com/search?q=golang&src=typed_query&tab=live",
			wantChanged: true,
		},
		{
			name:        "youtube keeps timestamp and video id strips si and pp",
			in:          "https://www.youtube.com/watch?v=dQw4w9WgXcQ&t=42s&si=trackme&pp=ygU&feature=shared",
			want:        "https://www.youtube.com/watch?t=42s&v=dQw4w9WgXcQ",
			wantChanged: true,
		},
		{
			name:        "youtu.be strips si keeps t",
			in:          "https://youtu.be/dQw4w9WgXcQ?si=secret&t=12",
			want:        "https://youtu.be/dQw4w9WgXcQ?t=12",
			wantChanged: true,
		},
		{
			name:        "amazon canonicalizes to /dp/ASIN",
			in:          "https://www.amazon.de/Some-Long-Product-Name/dp/B09V3KXJPB/ref=sr_1_3?crid=123&keywords=headphones&qid=1700000&sprefix=head&sr=8-3",
			want:        "https://www.amazon.de/dp/B09V3KXJPB",
			wantChanged: true,
		},
		{
			name:        "google redirect unwrap and clean",
			in:          "https://www.google.com/url?q=https://example.com/page?utm_source=google%26keep=1&sa=D&ved=2ahUKEwi",
			want:        "https://example.com/page?keep=1",
			wantChanged: true,
		},
		{
			name:        "instagram redirect unwrap",
			in:          "https://l.instagram.com/?u=https%3A%2F%2Fexample.org%2Fpost%3Ffbclid%3D123%26ok%3Dyes&e=AT123",
			want:        "https://example.org/post?ok=yes",
			wantChanged: true,
		},
		{
			name:        "instagram keeps img_index drops unknown tokens and fragment",
			in:          "https://www.instagram.com/p/ABC123/?img_index=2&igsh=abc&xtok=def#frag",
			want:        "https://www.instagram.com/p/ABC123/?img_index=2",
			wantChanged: true,
		},
		{
			name:        "instagram profilecard canonicalized",
			in:          "https://www.instagram.com/alice/profilecard/?igsh=xyz",
			want:        "https://www.instagram.com/alice",
			wantChanged: true,
		},
		{
			name:        "spoofed domain does not trigger amazon or tiktok rules",
			in:          "https://evil-amazon.org/shop?tag=keepme&sr=1",
			want:        "https://evil-amazon.org/shop?tag=keepme&sr=1",
			wantChanged: false,
		},
		{
			name:        "clean URL unchanged",
			in:          "https://golang.org/doc/effective_go?cid=123",
			want:        "https://golang.org/doc/effective_go?cid=123",
			wantChanged: false,
		},
		{
			name:        "google search strips ved and ei keeps q",
			in:          "https://www.google.co.uk/search?q=go+generics&ved=123&ei=456&oq=go+gen",
			want:        "https://www.google.co.uk/search?q=go+generics",
			wantChanged: true,
		},
		{
			name:        "reddit strips share_id and rdt",
			in:          "https://www.reddit.com/r/golang/comments/abc123/post/?share_id=xyz&rdt=55555",
			want:        "https://www.reddit.com/r/golang/comments/abc123/post/",
			wantChanged: true,
		},
		{
			name:        "spotify strips si",
			in:          "https://open.spotify.com/track/4cOdK2wGLETKBW3PvgPWqT?si=deadbeef",
			want:        "https://open.spotify.com/track/4cOdK2wGLETKBW3PvgPWqT",
			wantChanged: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			u, err := url.Parse(tc.in)
			if err != nil {
				t.Fatalf("url.Parse(%q): %v", tc.in, err)
			}
			got := Default.Clean(u)
			if got.Changed != tc.wantChanged {
				t.Errorf("Changed = %v, want %v (url=%q)", got.Changed, tc.wantChanged, got.URL)
			}
			if got.URL.String() != tc.want {
				t.Errorf("URL = %q, want %q", got.URL.String(), tc.want)
			}
		})
	}
}

func TestShouldExpandShortURL(t *testing.T) {
	should := []string{
		"https://vm.tiktok.com/ZM8abc/",
		"https://vt.tiktok.com/ZS8xyz/",
		"https://pro.tiktok.com/abc",
		"https://www.tiktok.com/t/ZTR123/",
		"https://www.reddit.com/r/golang/s/abc123XYZ",
		"https://redd.it/abc123",
		"https://amzn.to/3xyz",
		"https://a.co/d/12345",
	}
	for _, raw := range should {
		u, _ := url.Parse(raw)
		if !ShouldExpandShortURL(u) {
			t.Errorf("ShouldExpandShortURL(%q) = false, want true", raw)
		}
	}

	shouldNot := []string{
		"https://example.com/t/123",
		"https://evil-tiktok.com/t/123",
		"https://www.tiktok.com/@user/video/123",
		"https://www.reddit.com/r/golang/comments/abc/title/",
	}
	for _, raw := range shouldNot {
		u, _ := url.Parse(raw)
		if ShouldExpandShortURL(u) {
			t.Errorf("ShouldExpandShortURL(%q) = true, want false", raw)
		}
	}
}
