// Package obs provides token-redacting structured logging, atomic Prometheus
// metrics, and an optional /healthz + /metrics HTTP server with zero external
// dependencies.
package obs

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sort"
	"sync"
	"sync/atomic"
	"time"
)

// RedactingWriter replaces every occurrence of Secret before writing to W.
// Both log and log/slog emit each log record in a single Write call, so the
// token is never split across writes.
type RedactingWriter struct {
	W      io.Writer
	Secret string
}

func (r *RedactingWriter) Write(p []byte) (int, error) {
	if r.Secret == "" || !bytes.Contains(p, []byte(r.Secret)) {
		return r.W.Write(p)
	}
	if _, err := r.W.Write(bytes.ReplaceAll(p, []byte(r.Secret), []byte("<redacted>"))); err != nil {
		return 0, err
	}
	return len(p), nil
}

// NewLogger creates a structured slog.Logger writing through RedactingWriter.
func NewLogger(w io.Writer, secret string, level slog.Level) *slog.Logger {
	rw := &RedactingWriter{W: w, Secret: secret}
	h := slog.NewTextHandler(rw, &slog.HandlerOptions{Level: level})
	return slog.New(h)
}

// Metrics tracks bot throughput, extraction outcomes, and worker utilization.
type Metrics struct {
	MessagesProcessed atomic.Int64
	MessagesSanitized atomic.Int64
	InlineQueries     atomic.Int64
	URLsCleaned       atomic.Int64
	MediaItemsSent    atomic.Int64
	ErrorsTotal       atomic.Int64
	ActiveWorkers     atomic.Int64
	DroppedUpdates    atomic.Int64 // Messages rejected because their chat's or the global queue was full
	WorkerPanics      atomic.Int64

	mu       sync.RWMutex
	outcomes map[string]*atomic.Int64 // key: "platform|outcome"
}

// NewMetrics constructs an initialized Metrics registry.
func NewMetrics() *Metrics {
	return &Metrics{
		outcomes: make(map[string]*atomic.Int64),
	}
}

// RecordOutcome increments the per-platform extraction outcome counter.
func (m *Metrics) RecordOutcome(platform, outcome string) {
	if m == nil || platform == "" || outcome == "" {
		return
	}
	key := platform + "|" + outcome
	m.mu.RLock()
	c, ok := m.outcomes[key]
	m.mu.RUnlock()
	if ok {
		c.Add(1)
		return
	}
	m.mu.Lock()
	c, ok = m.outcomes[key]
	if !ok {
		c = &atomic.Int64{}
		m.outcomes[key] = c
	}
	m.mu.Unlock()
	c.Add(1)
}

// RenderPrometheus writes metrics in Prometheus text exposition format.
func (m *Metrics) RenderPrometheus(w io.Writer, ramInUseBytes int64) {
	fmt.Fprintf(w, "# TYPE sanitizebot_messages_processed_total counter\n")
	fmt.Fprintf(w, "sanitizebot_messages_processed_total %d\n", m.MessagesProcessed.Load())
	fmt.Fprintf(w, "# TYPE sanitizebot_messages_sanitized_total counter\n")
	fmt.Fprintf(w, "sanitizebot_messages_sanitized_total %d\n", m.MessagesSanitized.Load())
	fmt.Fprintf(w, "# TYPE sanitizebot_inline_queries_total counter\n")
	fmt.Fprintf(w, "sanitizebot_inline_queries_total %d\n", m.InlineQueries.Load())
	fmt.Fprintf(w, "# TYPE sanitizebot_urls_cleaned_total counter\n")
	fmt.Fprintf(w, "sanitizebot_urls_cleaned_total %d\n", m.URLsCleaned.Load())
	fmt.Fprintf(w, "# TYPE sanitizebot_media_items_sent_total counter\n")
	fmt.Fprintf(w, "sanitizebot_media_items_sent_total %d\n", m.MediaItemsSent.Load())
	fmt.Fprintf(w, "# TYPE sanitizebot_errors_total counter\n")
	fmt.Fprintf(w, "sanitizebot_errors_total %d\n", m.ErrorsTotal.Load())
	fmt.Fprintf(w, "# TYPE sanitizebot_dropped_updates_total counter\n")
	fmt.Fprintf(w, "sanitizebot_dropped_updates_total %d\n", m.DroppedUpdates.Load())
	fmt.Fprintf(w, "# TYPE sanitizebot_worker_panics_total counter\n")
	fmt.Fprintf(w, "sanitizebot_worker_panics_total %d\n", m.WorkerPanics.Load())
	fmt.Fprintf(w, "# TYPE sanitizebot_active_workers gauge\n")
	fmt.Fprintf(w, "sanitizebot_active_workers %d\n", m.ActiveWorkers.Load())
	fmt.Fprintf(w, "# TYPE sanitizebot_ram_download_bytes gauge\n")
	fmt.Fprintf(w, "sanitizebot_ram_download_bytes %d\n", ramInUseBytes)

	m.mu.RLock()
	keys := make([]string, 0, len(m.outcomes))
	for k := range m.outcomes {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	if len(keys) > 0 {
		fmt.Fprintf(w, "# TYPE sanitizebot_extractor_outcomes_total counter\n")
		for _, k := range keys {
			var plat, out string
			for i := 0; i < len(k); i++ {
				if k[i] == '|' {
					plat, out = k[:i], k[i+1:]
					break
				}
			}
			fmt.Fprintf(w, "sanitizebot_extractor_outcomes_total{platform=%q,outcome=%q} %d\n",
				plat, out, m.outcomes[k].Load())
		}
	}
	m.mu.RUnlock()
}

// StartHealthServer starts a lightweight HTTP server serving /healthz and /metrics.
// Call the returned shutdown function during graceful shutdown.
func StartHealthServer(addr string, metrics *Metrics, ramInUse func() int64, logger *slog.Logger) func(context.Context) {
	if addr == "" {
		return func(context.Context) {}
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok\n"))
	})
	mux.HandleFunc("/metrics", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		var ram int64
		if ramInUse != nil {
			ram = ramInUse()
		}
		metrics.RenderPrometheus(w, ram)
	})

	srv := &http.Server{
		Addr:              addr,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}
	go func() {
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			logger.Error("health server failed", "addr", addr, "err", err)
		}
	}()
	logger.Info("health and metrics server listening", "addr", addr)
	return func(ctx context.Context) {
		_ = srv.Shutdown(ctx)
	}
}
