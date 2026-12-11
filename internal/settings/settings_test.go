package settings

import (
	"path/filepath"
	"testing"
	"time"

	"sanitizetelebot/internal/extractor"
)

func TestStorePersistenceAndDefaults(t *testing.T) {
	p := filepath.Join(t.TempDir(), "settings.json")
	defs := Defaults{InstagramLocalFetch: true, InstagramFallbackHost: "eeinstagram.com"}

	st, err := NewStore(p, defs)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}

	got := st.Get(42)
	if !got.DeleteOriginal || got.InstagramMode != extractor.ModeMedia || got.TwitterProxy != "fixupx.com" {
		t.Fatalf("unexpected defaults: %+v", got)
	}

	updated, err := st.Update(42, func(c *ChatSettings) {
		c.Silent = true
		c.TwitterMode = extractor.ModeMedia
		c.TwitterProxy = CycleTwitterProxy(c.TwitterProxy)
	})
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	if !updated.Silent || updated.TwitterMode != extractor.ModeMedia || updated.TwitterProxy != "fxtwitter.com" {
		t.Fatalf("unexpected updated settings: %+v", updated)
	}

	// Reload from disk.
	st2, err := NewStore(p, defs)
	if err != nil {
		t.Fatalf("reload NewStore: %v", err)
	}
	reloaded := st2.Get(42)
	if !reloaded.Silent || reloaded.TwitterMode != extractor.ModeMedia || reloaded.TwitterProxy != "fxtwitter.com" {
		t.Fatalf("reloaded mismatch: %+v", reloaded)
	}
}

func TestDeletePermissionBackoff(t *testing.T) {
	st, _ := NewStore("", Defaults{})
	if !st.CanAttemptDelete(99) {
		t.Fatal("expected CanAttemptDelete = true initially")
	}
	st.MarkCannotDelete(99, 50*time.Millisecond)
	if st.CanAttemptDelete(99) {
		t.Fatal("expected CanAttemptDelete = false during backoff")
	}
	time.Sleep(60 * time.Millisecond)
	if !st.CanAttemptDelete(99) {
		t.Fatal("expected CanAttemptDelete = true after backoff expires")
	}
}
