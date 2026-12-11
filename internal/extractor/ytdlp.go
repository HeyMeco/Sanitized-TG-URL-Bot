package extractor

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/url"
	"os/exec"
	"strings"
	"time"

	"sanitizetelebot/internal/media"
	"sanitizetelebot/internal/netutil"
)

// YTDLP is an optional, opt-in extractor (enabled via YTDLP_ENABLED=true when
// yt-dlp is installed on PATH) that streams short videos directly into RAM via
// stdout (`-o -`), never writing media to disk.
type YTDLP struct {
	Enabled bool
	BinPath string
	Timeout time.Duration
}

// NewYTDLP creates an optional yt-dlp RAM-streaming extractor. If enabled is
// false or yt-dlp is not found in PATH, Match always returns false.
func NewYTDLP(enabled bool) *YTDLP {
	if !enabled {
		return &YTDLP{Enabled: false}
	}
	bin, err := exec.LookPath("yt-dlp")
	if err != nil {
		return &YTDLP{Enabled: false}
	}
	return &YTDLP{
		Enabled: true,
		BinPath: bin,
		Timeout: 45 * time.Second,
	}
}

func (y *YTDLP) Name() string { return "ytdlp" }

func (y *YTDLP) Match(u *url.URL) bool {
	if !y.Enabled || y.BinPath == "" || u == nil {
		return false
	}
	host := netutil.StripPort(u.Host)
	switch {
	case netutil.HostMatches(host, "youtube.com") && strings.HasPrefix(u.Path, "/shorts/"):
		return true
	case netutil.HostMatches(host, "bsky.app") && strings.Contains(u.Path, "/post/"):
		return true
	case netutil.HostMatches(host, "clips.twitch.tv"):
		return true
	case netutil.HostMatches(host, "facebook.com") && strings.Contains(u.Path, "/reel/"):
		return true
	case netutil.HostMatches(host, "threads.net") || netutil.HostMatches(host, "threads.com"):
		return strings.Contains(u.Path, "/post/")
	}
	return false
}

func (y *YTDLP) Process(ctx context.Context, u *url.URL, req Request) Result {
	res := Result{Platform: y.Name(), URL: u, Outcome: OutcomeNone}
	if !req.FetchMedia || req.Mode != ModeMedia || !y.Match(u) {
		return res
	}

	timeout := y.Timeout
	if timeout <= 0 {
		timeout = 45 * time.Second
	}
	rctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	if req.Budget != nil {
		if err := req.Budget.Acquire(rctx, media.MaxVideoUploadBytes); err != nil {
			res.Err = err
			res.Outcome = OutcomeFallback
			return res
		}
	}
	releaseBudget := func(n int64) {
		if req.Budget != nil && n > 0 {
			req.Budget.Release(n)
		}
	}

	// Stream directly to stdout ("-o -") capped at Telegram's 50 MiB limit — zero disk writes.
	cmd := exec.CommandContext(rctx, y.BinPath,
		"--no-playlist",
		"--no-part",
		"--no-cache-dir",
		"--quiet",
		"--max-filesize", fmt.Sprintf("%d", media.MaxVideoUploadBytes),
		"-f", "best[ext=mp4][filesize<=50M]/best[ext=mp4]/best",
		"-o", "-",
		u.String(),
	)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		releaseBudget(media.MaxVideoUploadBytes)
		res.Err = err
		return res
	}
	if err := cmd.Start(); err != nil {
		releaseBudget(media.MaxVideoUploadBytes)
		res.Err = err
		return res
	}

	var buf bytes.Buffer
	_, readErr := io.Copy(&buf, io.LimitReader(stdout, media.MaxVideoUploadBytes+1))
	waitErr := cmd.Wait()
	if readErr != nil || waitErr != nil {
		releaseBudget(media.MaxVideoUploadBytes)
		if waitErr != nil {
			res.Err = waitErr
		} else {
			res.Err = readErr
		}
		res.Outcome = OutcomeFallback
		return res
	}
	data := buf.Bytes()
	if len(data) == 0 || int64(len(data)) > media.MaxVideoUploadBytes || !media.IsMP4(data) {
		releaseBudget(media.MaxVideoUploadBytes)
		res.Err = fmt.Errorf("yt-dlp output invalid or exceeds 50 MiB")
		res.Outcome = OutcomeFallback
		return res
	}
	if diff := media.MaxVideoUploadBytes - int64(len(data)); diff > 0 {
		releaseBudget(diff)
	}
	meta := media.ParseMP4Meta(data)
	res.Media = []media.Item{{
		Data:     data,
		FileName: "video.mp4",
		MIME:     "video/mp4",
		IsVideo:  true,
		Width:    meta.Width,
		Height:   meta.Height,
		Duration: meta.Duration,
	}}
	res.Changed = true
	res.Outcome = OutcomeMedia
	return res
}
