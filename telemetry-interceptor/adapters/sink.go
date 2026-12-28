// Package adapters provides non-proxy telemetry ingestion adapters for PulseGuard:
// OpenTelemetry (OTLP/HTTP JSON traces & metrics), GCP Cloud Monitoring timeSeries,
// Load Balancer / Cloud Logging / Envoy / NGINX access logs, and Prometheus metrics.
package adapters

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/SpandanDK189/pulseguard/telemetry-interceptor/interceptor"
)

const (
	// MaxSyntheticPerSeries caps expanded records per metric datapoint to protect memory.
	MaxSyntheticPerSeries = 200
	defaultIngestChannel  = "d2c"
	defaultIngestEndpoint = "/"
	defaultIngestMethod   = "GET"
)

// TelemetrySink receives normalized TelemetryRecord batches from any ingestion adapter.
type TelemetrySink interface {
	Ingest(source string, records []interceptor.TelemetryRecord) int
	Stats() map[string]int64
}

// InterceptorSink writes ingested records into SlidingWindow and optional BigQueryStreamer.
type InterceptorSink struct {
	window   *interceptor.SlidingWindow
	streamer *interceptor.BigQueryStreamer
	mu       sync.RWMutex
	counts   map[string]int64
}

// NewInterceptorSink constructs a sink wrapping SlidingWindow and optional BigQueryStreamer (nil-safe).
func NewInterceptorSink(window *interceptor.SlidingWindow, streamer *interceptor.BigQueryStreamer) *InterceptorSink {
	return &InterceptorSink{
		window:   window,
		streamer: streamer,
		counts: map[string]int64{
			"direct":           0,
			"otel_traces":      0,
			"otel_metrics":     0,
			"lb_logs":          0,
			"prometheus":       0,
			"cloud_monitoring": 0,
		},
	}
}

// GenerateUUIDv4 returns an RFC 4122 version 4 UUID using crypto/rand.
func GenerateUUIDv4() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("00000000-0000-4000-8000-%012x", time.Now().UnixNano()&0xffffffffffff)
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
		b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// NormalizeRecord fills safe defaults on incoming telemetry records.
func NormalizeRecord(rec interceptor.TelemetryRecord, now time.Time) interceptor.TelemetryRecord {
	if rec.EventID == "" {
		rec.EventID = GenerateUUIDv4()
	}
	if rec.Timestamp.IsZero() {
		rec.Timestamp = now.UTC()
	}
	if rec.Endpoint == "" {
		rec.Endpoint = defaultIngestEndpoint
	}
	if rec.HTTPMethod == "" {
		rec.HTTPMethod = defaultIngestMethod
	}
	if rec.Channel == "" {
		rec.Channel = defaultIngestChannel
	}
	if rec.StatusCode == 0 {
		rec.StatusCode = http.StatusOK
	}
	return rec
}

// Ingest normalizes and records each TelemetryRecord into the sliding window and BigQuery queue.
func (s *InterceptorSink) Ingest(source string, records []interceptor.TelemetryRecord) int {
	if len(records) == 0 {
		return 0
	}
	now := time.Now().UTC()
	accepted := 0
	for _, rec := range records {
		norm := NormalizeRecord(rec, now)
		if s.window != nil {
			s.window.Record(norm)
		}
		if s.streamer != nil {
			s.streamer.Enqueue(norm)
		}
		accepted++
	}
	s.mu.Lock()
	s.counts[source] += int64(accepted)
	s.mu.Unlock()
	return accepted
}

// Stats returns a snapshot of ingested record counts keyed by adapter source name.
func (s *InterceptorSink) Stats() map[string]int64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make(map[string]int64, len(s.counts))
	for k, v := range s.counts {
		out[k] = v
	}
	return out
}

func writeJSON(w http.ResponseWriter, status int, payload interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func capCount(n int) int {
	if n < 0 {
		return 0
	}
	if n > MaxSyntheticPerSeries {
		return MaxSyntheticPerSeries
	}
	return n
}
