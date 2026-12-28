package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/SpandanDK189/pulseguard/telemetry-interceptor/adapters"
	"github.com/SpandanDK189/pulseguard/telemetry-interceptor/interceptor"
)

func corsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusOK)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// NewServer builds the HTTP handler with both direct telemetry endpoints and
// SP-07 non-proxy ingestion adapters (OTel, LB logs, Prometheus, Cloud Monitoring).
func NewServer(window *interceptor.SlidingWindow, streamer *interceptor.BigQueryStreamer) (http.Handler, *adapters.InterceptorSink) {
	sink := adapters.NewInterceptorSink(window, streamer)
	promParser := adapters.NewPrometheusParser()
	mux := http.NewServeMux()

	// 1. Health check
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"OK","service":"telemetry-interceptor"}`))
	})

	// 2. Direct single-event ingestion
	mux.HandleFunc("/telemetry/record", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}

		var rec interceptor.TelemetryRecord
		if err := json.NewDecoder(r.Body).Decode(&rec); err != nil {
			http.Error(w, fmt.Sprintf("Invalid JSON: %v", err), http.StatusBadRequest)
			return
		}

		rec = adapters.NormalizeRecord(rec, time.Now().UTC())
		sink.Ingest("direct", []interceptor.TelemetryRecord{rec})

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"status":   "RECORDED",
			"event_id": rec.EventID,
		})
	})

	// 3. Update marketplace webhook lag
	mux.HandleFunc("/telemetry/webhook-lag", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var payload struct {
			LagMs float64 `json:"lag_ms"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			http.Error(w, "Invalid JSON", http.StatusBadRequest)
			return
		}
		window.UpdateWebhookLag(payload.LagMs)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"UPDATED"}`))
	})

	// 4. Sliding window telemetry contract (GEMINI.md Section 4.1)
	mux.HandleFunc("/telemetry/window", func(w http.ResponseWriter, _ *http.Request) {
		summary := window.ComputeSummary(time.Now().UTC())
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		if err := json.NewEncoder(w).Encode(summary); err != nil {
			log.Printf("Error encoding summary: %v", err)
		}
	})

	// 5. SP-07 non-proxy telemetry ingestion adapters
	mux.HandleFunc("/ingest/otlp/v1/traces", adapters.OTLPTracesHandler(sink))
	mux.HandleFunc("/ingest/otlp/v1/metrics", adapters.OTLPMetricsHandler(sink))
	mux.HandleFunc("/ingest/lb-logs", adapters.LBLogsHandler(sink))
	mux.HandleFunc("/ingest/prometheus", adapters.PrometheusPushHandler(sink, promParser))
	mux.HandleFunc("/ingest/cloud-monitoring", adapters.CloudMonitoringPushHandler(sink))

	// 6. Per-source ingestion counters
	mux.HandleFunc("/ingest/status", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"status":  "OK",
			"sources": sink.Stats(),
		})
	})

	return corsMiddleware(mux), sink
}

func envIntOrDefault(key string, fallback int) int {
	if raw := strings.TrimSpace(os.Getenv(key)); raw != "" {
		if v, err := strconv.Atoi(raw); err == nil && v > 0 {
			return v
		}
	}
	return fallback
}

func main() {
	port := strings.TrimSpace(os.Getenv("PORT"))
	if port == "" {
		port = "8080"
	}
	windowSec := envIntOrDefault("WINDOW_SECONDS", 15)

	log.Printf("[PulseGuard] Starting Telemetry Interceptor (Window: %ds, Port: %s)", windowSec, port)

	window := interceptor.NewSlidingWindow(windowSec)
	streamer := interceptor.NewBigQueryStreamer(50000, 100, 1*time.Second)
	defer streamer.Stop()

	handler, sink := NewServer(window, streamer)
	bgCtx, bgCancel := context.WithCancel(context.Background())
	defer bgCancel()

	// Optional background Prometheus scraper
	if scrapeURL := strings.TrimSpace(os.Getenv("PROMETHEUS_SCRAPE_URL")); scrapeURL != "" {
		intervalSec := envIntOrDefault("PROMETHEUS_SCRAPE_INTERVAL_SEC", 5)
		scraper := adapters.NewPrometheusScraper(
			scrapeURL,
			time.Duration(intervalSec)*time.Second,
			sink,
			adapters.NewPrometheusParser(),
			nil,
		)
		scraper.Start(bgCtx)
		defer scraper.Stop()
		log.Printf("[PulseGuard] Prometheus scraper enabled (%s every %ds)", scrapeURL, intervalSec)
	}

	// Optional background Cloud Monitoring API v3 poller (keyless ADC/Workload Identity)
	if strings.EqualFold(strings.TrimSpace(os.Getenv("CLOUD_MONITORING_POLL_ENABLED")), "true") {
		intervalSec := envIntOrDefault("CLOUD_MONITORING_INTERVAL_SEC", 15)
		serviceName := strings.TrimSpace(os.Getenv("CLOUD_MONITORING_SERVICE"))
		provider := interceptor.NewADCTokenProvider(bgCtx, interceptor.ADCConfig{
			Scope: "https://www.googleapis.com/auth/monitoring.read",
		})
		projectID := strings.TrimSpace(os.Getenv("GCP_PROJECT_ID"))
		if projectID == "" {
			projectID = provider.ProjectID()
		}
		if projectID != "" && provider.AuthMode() != "none" {
			poller := adapters.NewCloudMonitoringPoller(
				projectID,
				serviceName,
				time.Duration(intervalSec)*time.Second,
				provider,
				sink,
				"",
				nil,
			)
			poller.Start(bgCtx)
			defer poller.Stop()
			log.Printf("[PulseGuard] Cloud Monitoring poller enabled (%s/%s every %ds, auth=%s)",
				projectID, serviceName, intervalSec, provider.AuthMode())
		} else {
			log.Printf("[PulseGuard] Cloud Monitoring poller skipped (project=%q, auth=%s)", projectID, provider.AuthMode())
		}
	}

	server := &http.Server{
		Addr:         ":" + port,
		Handler:      handler,
		ReadTimeout:  5 * time.Second,
		WriteTimeout: 5 * time.Second,
	}

	log.Printf("[PulseGuard] Telemetry Interceptor listening on http://localhost:%s", port)
	if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Fatalf("Server failed: %v", err)
	}
}
