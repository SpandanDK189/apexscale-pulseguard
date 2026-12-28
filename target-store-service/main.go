// PulseGuard Target Store Service (Go net/http).
//
// Flash-sale checkout and inventory simulation API with:
//   - Per-instance concurrency cap (default 10) and simulated delay (default 200ms)
//   - Idempotent multi-channel safety stock locking (UUIDv4 idempotency_key)
//   - Deterministic scaling bounds via POST /api/scale (clamped 1..15)
//   - X-PulseGuard-* telemetry headers & async forwarding to telemetry-interceptor
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	_ "github.com/SpandanDK189/pulseguard/target-store-service/connectors/marketplace"
	"github.com/SpandanDK189/pulseguard/target-store-service/connectors/oms"
	"github.com/SpandanDK189/pulseguard/target-store-service/models"
	"github.com/SpandanDK189/pulseguard/target-store-service/store"
)

const defaultTelemetryURL = "http://127.0.0.1:8080/telemetry/record"

type server struct {
	store           *store.InventoryStore
	oms             oms.Connector
	telemetryURL    string
	telemetryClient *http.Client
}

// resolveTelemetryURL checks TELEMETRY_INGEST_URL first, then TELEMETRY_INTERCEPTOR_URL
// (used by docker-compose.yml), and finally falls back to localhost:8080.
func resolveTelemetryURL() string {
	if raw, ok := os.LookupEnv("TELEMETRY_INGEST_URL"); ok {
		return strings.TrimSpace(raw)
	}
	if base := strings.TrimSpace(os.Getenv("TELEMETRY_INTERCEPTOR_URL")); base != "" {
		return strings.TrimRight(base, "/") + "/telemetry/record"
	}
	return defaultTelemetryURL
}

// NewServer builds the HTTP handler using the default in-memory Mock OMS connector.
func NewServer(s *store.InventoryStore, telemetryURL string) http.Handler {
	return NewServerWithOMS(s, telemetryURL, oms.NewMockAdapter())
}

// NewServerWithOMS builds the HTTP handler wired to the supplied OMS connector.
func NewServerWithOMS(s *store.InventoryStore, telemetryURL string, connector oms.Connector) http.Handler {
	if connector == nil {
		connector = oms.NewMockAdapter()
	}
	srv := &server{
		store:           s,
		oms:             connector,
		telemetryURL:    telemetryURL,
		telemetryClient: &http.Client{Timeout: 500 * time.Millisecond},
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", srv.handleHealth)
	mux.HandleFunc("GET /api/products", srv.handleProducts)
	mux.HandleFunc("POST /api/checkout", srv.handleCheckout)
	mux.HandleFunc("POST /api/inventory/lock", srv.handleLockStock)
	mux.HandleFunc("POST /mock-marketplace/lock-stock", srv.handleLockStock)
	mux.HandleFunc("POST /api/inventory/unlock", srv.handleUnlockStock)
	mux.HandleFunc("POST /mock-marketplace/unlock-stock", srv.handleUnlockStock)
	mux.HandleFunc("GET /api/inventory/status", srv.handleInventoryStatus)
	mux.HandleFunc("GET /api/oms/status", srv.handleOMSStatus)
	mux.HandleFunc("POST /api/reset", srv.handleReset)
	mux.HandleFunc("POST /api/config", srv.handleConfig)
	mux.HandleFunc("POST /api/scale", srv.handleScale)

	return corsMiddleware(srv.telemetryMiddleware(mux))
}

func main() {
	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}

	s := store.New()
	telemetryURL := resolveTelemetryURL()

	connector, err := oms.NewFromEnv()
	if err != nil {
		if strings.EqualFold(os.Getenv("OMS_STRICT_INIT"), "true") {
			log.Fatalf("OMS connector initialization failed (OMS_STRICT_INIT=true): %v", err)
		}
		log.Printf("WARN: OMS connector init failed (%v); falling back to mock OMS adapter", err)
		connector = oms.NewMockAdapter()
	}

	handler := NewServerWithOMS(s, telemetryURL, connector)

	httpServer := &http.Server{
		Addr:              "0.0.0.0:" + port,
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
	}

	log.Printf(
		"PulseGuard Target Store Service (Go) listening on 0.0.0.0:%s | instance=%s | max_concurrency=%d | delay_ms=%d | oms=%s(%s) | telemetry=%s",
		port,
		s.InstanceID(),
		s.MaxConcurrency(),
		s.ProcessingDelayMs(),
		connector.Name(),
		connector.Mode(),
		telemetryURL,
	)
	log.Fatal(httpServer.ListenAndServe())
}

// --- Middleware ---

func corsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Access-Control-Allow-Origin", "*")
		h.Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, PATCH, OPTIONS")
		h.Set("Access-Control-Allow-Headers", "*")
		h.Set("Access-Control-Expose-Headers", "*")

		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

type telemetryResponseWriter struct {
	http.ResponseWriter
	store       *store.InventoryStore
	start       time.Time
	statusCode  int
	wroteHeader bool
}

func (w *telemetryResponseWriter) injectTelemetryHeaders() {
	instanceID, active, maxConc, _ := w.store.TelemetrySnapshot()
	queueDepth := active - maxConc
	if queueDepth < 0 {
		queueDepth = 0
	}
	durationMs := round2(float64(time.Since(w.start).Microseconds()) / 1000.0)

	h := w.Header()
	h.Set("X-PulseGuard-Instance", instanceID)
	h.Set("X-PulseGuard-Concurrency", strconv.Itoa(active))
	h.Set("X-PulseGuard-Queue-Depth", strconv.Itoa(queueDepth))
	h.Set("X-PulseGuard-Latency-Ms", strconv.FormatFloat(durationMs, 'f', -1, 64))
}

func (w *telemetryResponseWriter) WriteHeader(code int) {
	if w.wroteHeader {
		return
	}
	w.statusCode = code
	w.wroteHeader = true
	w.injectTelemetryHeaders()
	w.ResponseWriter.WriteHeader(code)
}

func (w *telemetryResponseWriter) Write(p []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(p)
}

func (srv *server) telemetryMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		tw := &telemetryResponseWriter{
			ResponseWriter: w,
			store:          srv.store,
			start:          start,
			statusCode:     http.StatusOK,
		}

		next.ServeHTTP(tw, r)

		if srv.telemetryURL == "" || r.Method == http.MethodOptions || strings.HasPrefix(r.URL.Path, "/health") {
			return
		}

		_, active, maxConc, allocated := srv.store.TelemetrySnapshot()
		queueDepth := active - maxConc
		if queueDepth < 0 {
			queueDepth = 0
		}
		channel := r.Header.Get("X-Client-Channel")
		if channel == "" {
			channel = "d2c"
		}

		event := models.TelemetryEvent{
			Endpoint:        r.URL.Path,
			HTTPMethod:      r.Method,
			StatusCode:      tw.statusCode,
			LatencyMs:       round2(float64(time.Since(start).Microseconds()) / 1000.0),
			QueueDepth:      queueDepth,
			ActiveInstances: allocated,
			Channel:         channel,
		}
		go srv.dispatchTelemetry(event)
	})
}

func (srv *server) dispatchTelemetry(event models.TelemetryEvent) {
	body, err := json.Marshal(event)
	if err != nil {
		return
	}
	req, err := http.NewRequest(http.MethodPost, srv.telemetryURL, bytes.NewReader(body))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := srv.telemetryClient.Do(req)
	if err != nil {
		return // Never block or fail checkout traffic if collector is unavailable.
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
}

// --- JSON Helpers ---

func round2(v float64) float64 {
	return math.Round(v*100) / 100
}

func writeJSON(w http.ResponseWriter, statusCode int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(statusCode)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeError(w http.ResponseWriter, statusCode int, detail any) {
	writeJSON(w, statusCode, models.ErrorEnvelope{Detail: detail})
}

// decodeJSON reads JSON into dst. When allowEmpty is true, an empty body (io.EOF)
// succeeds and leaves dst unchanged.
func decodeJSON(r *http.Request, dst any, allowEmpty bool) error {
	if r.Body == nil {
		if allowEmpty {
			return nil
		}
		return models.ErrInvalidBody
	}
	defer r.Body.Close()

	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(dst); err != nil {
		if errors.Is(err, io.EOF) && allowEmpty {
			return nil
		}
		return fmt.Errorf("%w: %v", models.ErrInvalidBody, err)
	}
	return nil
}

// --- HTTP Handlers ---

func (srv *server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, srv.store.Health())
}

func (srv *server) handleProducts(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"products": []models.Product{srv.store.Product()},
	})
}

func (srv *server) handleCheckout(w http.ResponseWriter, r *http.Request) {
	var req models.CheckoutRequest
	if err := decodeJSON(r, &req, false); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	qty, err := req.NormalizeAndValidate()
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}

	resp, statusCode, errDetail := srv.store.Checkout(req, qty)
	if errDetail != nil {
		writeError(w, statusCode, errDetail)
		return
	}
	writeJSON(w, statusCode, resp)
}

func (srv *server) handleLockStock(w http.ResponseWriter, r *http.Request) {
	var req models.InventoryLockRequest
	if err := decodeJSON(r, &req, false); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	units, err := req.NormalizeAndValidate(store.NewUUIDv4())
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}

	res := srv.store.LockStock(units, req.Channels, req.IdempotencyKey, req.Reason)
	res.OMSProvider = srv.oms.Name()

	omsCtx, cancel := context.WithTimeout(r.Context(), oms.MaxWatchdogTimeout)
	defer cancel()
	_, err = srv.oms.LockStock(omsCtx, oms.LockRequest{
		IdempotencyKey: req.IdempotencyKey,
		SKU:            res.SKU,
		Units:          units,
		Channels:       req.Channels,
		Reason:         req.Reason,
	})
	if err != nil {
		log.Printf("WARN: OMS (%s) lock sync failed for key=%s: %v", srv.oms.Name(), req.IdempotencyKey, err)
		res.OMSSyncStatus = "DEGRADED_FALLBACK"
	} else if srv.oms.Name() == oms.ProviderMock {
		res.OMSSyncStatus = "LOCAL_MOCK"
	} else {
		res.OMSSyncStatus = "SYNCED"
	}

	writeJSON(w, http.StatusOK, res)
}

func (srv *server) handleUnlockStock(w http.ResponseWriter, r *http.Request) {
	var req models.InventoryUnlockRequest
	if err := decodeJSON(r, &req, true); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	res := srv.store.UnlockStock(req.UnlockUnits, req.Channels)

	omsCtx, cancel := context.WithTimeout(r.Context(), oms.MaxWatchdogTimeout)
	defer cancel()
	if _, err := srv.oms.UnlockStock(omsCtx, oms.UnlockRequest{
		SKU:      res.SKU,
		Units:    req.UnlockUnits,
		Channels: req.Channels,
	}); err != nil {
		log.Printf("WARN: OMS (%s) unlock sync failed for sku=%s: %v", srv.oms.Name(), res.SKU, err)
	}

	writeJSON(w, http.StatusOK, res)
}

func (srv *server) handleOMSStatus(w http.ResponseWriter, r *http.Request) {
	omsCtx, cancel := context.WithTimeout(r.Context(), oms.MaxWatchdogTimeout)
	defer cancel()
	err := srv.oms.HealthCheck(omsCtx)
	errMsg := ""
	if err != nil {
		errMsg = err.Error()
	}
	writeJSON(w, http.StatusOK, models.OMSStatusResponse{
		Provider:           srv.oms.Name(),
		Mode:               srv.oms.Mode(),
		Healthy:            err == nil,
		Error:              errMsg,
		SupportedProviders: oms.SupportedProviders(),
		Timestamp:          time.Now().UTC().Format("2006-01-02T15:04:05.000000Z"),
	})
}

func (srv *server) handleInventoryStatus(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, srv.store.Status())
}

func (srv *server) handleReset(w http.ResponseWriter, _ *http.Request) {
	srv.store.Reset()
	writeJSON(w, http.StatusOK, map[string]any{
		"message": "Store state successfully reset to initial defaults",
		"status":  srv.store.Status(),
	})
}

func (srv *server) handleConfig(w http.ResponseWriter, r *http.Request) {
	var req models.ConfigUpdateRequest
	if err := decodeJSON(r, &req, false); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := req.Validate(); err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}

	delayMs, maxConc := srv.store.UpdateConfig(req.DelayMs, req.MaxConcurrency)
	writeJSON(w, http.StatusOK, map[string]any{
		"message":             "Configuration updated",
		"processing_delay_ms": delayMs,
		"max_concurrency":     maxConc,
	})
}

func (srv *server) handleScale(w http.ResponseWriter, r *http.Request) {
	var req models.ScaleRequest
	if err := decodeJSON(r, &req, false); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	res := srv.store.Scale(req.TargetInstances())
	writeJSON(w, http.StatusOK, res)
}
