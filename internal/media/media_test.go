package media

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	tele "gopkg.in/telebot.v4"
)

func TestDownloadToMemorySizeLimits(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok.mp4":
			w.Write([]byte{0, 0, 0, 0x18, 'f', 't', 'y', 'p', 'i', 's', 'o', 'm'})
		case "/big":
			w.Write(bytes.Repeat([]byte("a"), 200))
		case "/chunked-big":
			flusher := w.(http.Flusher)
			w.WriteHeader(http.StatusOK)
			flusher.Flush()
			w.Write(bytes.Repeat([]byte("b"), 200))
		}
	}))
	defer srv.Close()

	data, name, mime, err := DownloadToMemory(context.Background(), srv.URL+"/ok.mp4", DownloadOptions{
		Client:     srv.Client(),
		DefaultExt: ".mp4",
		MaxBytes:   100,
	})
	if err != nil {
		t.Fatalf("expected ok download, got %v", err)
	}
	if !IsMP4(data) || name != "video.mp4" || mime != "video/mp4" {
		t.Fatalf("unexpected download metadata: isMP4=%v name=%q mime=%q", IsMP4(data), name, mime)
	}

	if _, _, _, err := DownloadToMemory(context.Background(), srv.URL+"/big", DownloadOptions{
		Client:   srv.Client(),
		MaxBytes: 100,
	}); err == nil {
		t.Error("expected Content-Length rejection for /big")
	}

	if _, _, _, err := DownloadToMemory(context.Background(), srv.URL+"/chunked-big", DownloadOptions{
		Client:   srv.Client(),
		MaxBytes: 100,
	}); err == nil {
		t.Error("expected streamed size rejection for /chunked-big")
	}
}

func TestItemInputMediaUsesReaderNotDisk(t *testing.T) {
	p := Item{Data: []byte{0xFF, 0xD8, 0xFF, 0xE0}, FileName: "pic.jpg"}.InputMedia("cap")
	photo, ok := p.(*tele.Photo)
	if !ok {
		t.Fatalf("expected *tele.Photo, got %T", p)
	}
	if photo.File.FileLocal != "" || photo.File.FileReader == nil {
		t.Errorf("expected in-memory FileReader without disk path: %+v", photo.File)
	}

	v := Item{Data: []byte("0000ftypisom"), FileName: "clip.mp4", IsVideo: true, Width: 720, Height: 1280, Duration: 15}.InputMedia("vid")
	vid, ok := v.(*tele.Video)
	if !ok {
		t.Fatalf("expected *tele.Video, got %T", v)
	}
	if vid.File.FileLocal != "" || vid.File.FileReader == nil {
		t.Errorf("expected in-memory FileReader without disk path: %+v", vid.File)
	}
	if vid.FileName != "clip.mp4" || !vid.Streaming || vid.Width != 720 || vid.Height != 1280 || vid.Duration != 15 {
		t.Errorf("unexpected video fields: %+v", vid)
	}
}

func makeBox(boxType string, payload []byte) []byte {
	out := make([]byte, 8+len(payload))
	binary.BigEndian.PutUint32(out[0:4], uint32(len(out)))
	copy(out[4:8], boxType)
	copy(out[8:], payload)
	return out
}

func TestParseMP4MetaWithRotation(t *testing.T) {
	// Build a minimal valid MP4 with mvhd (15s) and a 90°-rotated 1920x1080 video trak.
	mvhd := make([]byte, 20)
	binary.BigEndian.PutUint32(mvhd[12:16], 1000)  // timescale
	binary.BigEndian.PutUint32(mvhd[16:20], 15000) // duration = 15s

	tkhd := make([]byte, 84)
	// 90° rotation matrix: a=0, b=0x00010000, c=-0x00010000, d=0
	binary.BigEndian.PutUint32(tkhd[40:44], 0)
	binary.BigEndian.PutUint32(tkhd[44:48], 0x00010000)
	binary.BigEndian.PutUint32(tkhd[52:56], 0xFFFF0000)
	binary.BigEndian.PutUint32(tkhd[56:60], 0)
	binary.BigEndian.PutUint32(tkhd[76:80], 1920<<16)
	binary.BigEndian.PutUint32(tkhd[80:84], 1080<<16)

	hdlr := make([]byte, 12)
	copy(hdlr[8:12], "vide")

	mdia := makeBox("mdia", makeBox("hdlr", hdlr))
	trak := makeBox("trak", append(makeBox("tkhd", tkhd), mdia...))
	moov := makeBox("moov", append(makeBox("mvhd", mvhd), trak...))
	ftyp := makeBox("ftyp", []byte("isom"))
	mp4 := append(ftyp, moov...)

	meta := ParseMP4Meta(mp4)
	if meta.Duration != 15 {
		t.Errorf("Duration = %d, want 15", meta.Duration)
	}
	if meta.Width != 1080 || meta.Height != 1920 {
		t.Errorf("Dimensions = %dx%d, want 1080x1920 (rotated)", meta.Width, meta.Height)
	}
}

func TestBuildMediaCaption(t *testing.T) {
	got := BuildMediaCaption("<b>@alice</b> said: https://example.com", []string{"Instagram post by bob: hi <3"})
	if !strings.Contains(got, "<blockquote expandable>Instagram post by bob: hi &lt;3</blockquote>") {
		t.Errorf("unexpected caption: %q", got)
	}
	if visibleRuneLen(got) > MaxCaptionRunes {
		t.Errorf("caption exceeded limit: %d", visibleRuneLen(got))
	}

	// Long notes are trimmed to stay within MaxCaptionRunes.
	got = BuildMediaCaption("base", []string{strings.Repeat("x", 2000)})
	if visibleRuneLen(got) > MaxCaptionRunes {
		t.Errorf("long caption exceeded limit: %d", visibleRuneLen(got))
	}
}

// Two messages each holding part of the budget and wanting more must not wait
// on each other forever: a child that already holds RAM fails fast.
func TestChildBudgetNoHoldAndWaitDeadlock(t *testing.T) {
	parent := NewMemoryBudget(100)
	a, b := parent.Child(), parent.Child()
	ctx := context.Background()

	if err := a.Acquire(ctx, 60); err != nil {
		t.Fatal(err)
	}
	if err := b.Acquire(ctx, 40); err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 2)
	go func() { done <- a.Acquire(ctx, 30) }()
	go func() { done <- b.Acquire(ctx, 30) }()
	for i := 0; i < 2; i++ {
		select {
		case err := <-done:
			if !errors.Is(err, ErrBudgetBusy) {
				t.Fatalf("got %v, want ErrBudgetBusy", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("children deadlocked waiting on each other")
		}
	}

	a.ReleaseAll()
	b.ReleaseAll()
	if got := parent.InUse(); got != 0 {
		t.Fatalf("parent leaked %d bytes", got)
	}
}

// A child holding nothing still waits for RAM like before.
func TestChildBudgetWaitsWhenHoldingNothing(t *testing.T) {
	parent := NewMemoryBudget(100)
	hog := parent.Child()
	if err := hog.Acquire(context.Background(), 100); err != nil {
		t.Fatal(err)
	}
	waiter := parent.Child()
	got := make(chan error, 1)
	go func() { got <- waiter.Acquire(context.Background(), 50) }()

	select {
	case err := <-got:
		t.Fatalf("acquire returned early: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	hog.ReleaseAll()
	select {
	case err := <-got:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("waiter never woke after release")
	}
	// A child never releases more than it holds, even if asked to.
	waiter.Release(1000)
	if got := parent.InUse(); got != 0 {
		t.Fatalf("parent in use = %d, want 0", got)
	}
}
