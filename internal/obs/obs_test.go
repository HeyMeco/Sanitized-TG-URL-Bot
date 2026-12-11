package obs

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
)

func TestLoggerRedactsToken(t *testing.T) {
	const token = "123456:SECRET_TOKEN_XYZ"
	var buf bytes.Buffer
	logger := NewLogger(&buf, token, slog.LevelInfo)
	logger.Error("telegram failed", "url", "https://api.telegram.org/bot"+token+"/sendMessage")

	out := buf.String()
	if strings.Contains(out, token) {
		t.Fatalf("token leaked into slog output: %q", out)
	}
	if !strings.Contains(out, "/bot<redacted>/sendMessage") {
		t.Errorf("expected redacted placeholder in %q", out)
	}
}

func TestMetricsPrometheusOutput(t *testing.T) {
	m := NewMetrics()
	m.MessagesProcessed.Add(5)
	m.MessagesSanitized.Add(3)
	m.RecordOutcome("instagram", "media")
	m.RecordOutcome("tiktok", "fallback")

	var buf bytes.Buffer
	m.RenderPrometheus(&buf, 1024)
	out := buf.String()
	for _, want := range []string{
		"sanitizebot_messages_processed_total 5",
		"sanitizebot_messages_sanitized_total 3",
		"sanitizebot_ram_download_bytes 1024",
		`sanitizebot_extractor_outcomes_total{platform="instagram",outcome="media"} 1`,
		`sanitizebot_extractor_outcomes_total{platform="tiktok",outcome="fallback"} 1`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in prometheus output:\n%s", want, out)
		}
	}
}
