package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/SpandanDK189/pulseguard/target-store-service/connectors/oms"
	"github.com/SpandanDK189/pulseguard/target-store-service/models"
	"github.com/SpandanDK189/pulseguard/target-store-service/store"
)

func newTestServer(t *testing.T, telemetryURL string) (*store.InventoryStore, http.Handler) {
	t.Helper()
	t.Setenv("CHECKOUT_DELAY_MS", "0")
	t.Setenv("MAX_CONCURRENCY", "10")
	t.Setenv("INITIAL_STOCK", "50")
	s := store.New()
	return s, NewServer(s, telemetryURL)
}

func doJSON(t *testing.T, h http.Handler, method, path string, body any, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	var reader *bytes.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		reader = bytes.NewReader(b)
	} else {
		reader = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, path, reader)
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	return rr
}

func TestHealthCORSAndTelemetryHeaders(t *testing.T) {
	_, h := newTestServer(t, "")

	opt := doJSON(t, h, http.MethodOptions, "/api/checkout", nil, nil)
	if opt.Code != http.StatusNoContent {
		t.Fatalf("OPTIONS status = %d, want 204", opt.Code)
	}
	if opt.Header().Get("Access-Control-Allow-Origin") != "*" {
		t.Fatalf("missing CORS allow-origin header")
	}

	rr := doJSON(t, h, http.MethodGet, "/health", nil, nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("GET /health status = %d, want 200", rr.Code)
	}
	for _, hdr := range []string{
		"X-PulseGuard-Instance",
		"X-PulseGuard-Concurrency",
		"X-PulseGuard-Queue-Depth",
		"X-PulseGuard-Latency-Ms",
	} {
		if rr.Header().Get(hdr) == "" {
			t.Errorf("missing required header %s", hdr)
		}
	}

	var resp models.HealthResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode health: %v", err)
	}
	if resp.Status != "healthy" || resp.MaxConcurrencyLimit != 10 {
		t.Fatalf("unexpected health response: %+v", resp)
	}
}

func TestProductsAndCheckoutFlow(t *testing.T) {
	_, h := newTestServer(t, "")

	prodRR := doJSON(t, h, http.MethodGet, "/api/products", nil, nil)
	if prodRR.Code != http.StatusOK {
		t.Fatalf("GET /api/products status = %d, want 200", prodRR.Code)
	}
	var prodResp struct {
		Products []models.Product `json:"products"`
	}
	if err := json.Unmarshal(prodRR.Body.Bytes(), &prodResp); err != nil {
		t.Fatalf("decode products: %v", err)
	}
	if len(prodResp.Products) != 1 || prodResp.Products[0].SKU != "PROD-FLASH-001" || prodResp.Products[0].AvailableStock != 50 {
		t.Fatalf("unexpected products payload: %+v", prodResp)
	}

	// Canonical SKU checkout
	c1 := doJSON(t, h, http.MethodPost, "/api/checkout", map[string]any{
		"sku":      "PROD-FLASH-001",
		"quantity": 2,
		"channel":  "d2c",
	}, nil)
	if c1.Code != http.StatusOK {
		t.Fatalf("checkout status = %d, body=%s", c1.Code, c1.Body.String())
	}
	var out models.CheckoutResponse
	if err := json.Unmarshal(c1.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode checkout: %v", err)
	}
	if !out.Success || out.RemainingAvailable != 48 {
		t.Fatalf("unexpected checkout response: %+v", out)
	}

	// Legacy product_id alias checkout
	c2 := doJSON(t, h, http.MethodPost, "/api/checkout", map[string]any{
		"product_id": "apex-phone-1",
		"quantity":   1,
	}, nil)
	if c2.Code != http.StatusOK {
		t.Fatalf("legacy checkout status = %d, body=%s", c2.Code, c2.Body.String())
	}

	// Unknown SKU -> 404
	c404 := doJSON(t, h, http.MethodPost, "/api/checkout", map[string]any{"sku": "NO-SUCH-SKU"}, nil)
	if c404.Code != http.StatusNotFound {
		t.Fatalf("unknown SKU status = %d, want 404", c404.Code)
	}

	// Invalid quantity -> 422
	for _, badQty := range []int{0, 6} {
		cBad := doJSON(t, h, http.MethodPost, "/api/checkout", map[string]any{"quantity": badQty}, nil)
		if cBad.Code != http.StatusUnprocessableEntity {
			t.Fatalf("qty=%d status = %d, want 422", badQty, cBad.Code)
		}
	}

	// Exhaust remaining 47 units then verify 400 Out of Stock
	for i := 0; i < 9; i++ {
		if rr := doJSON(t, h, http.MethodPost, "/api/checkout", map[string]any{"quantity": 5}, nil); rr.Code != http.StatusOK {
			t.Fatalf("exhaust batch %d failed: %d %s", i, rr.Code, rr.Body.String())
		}
	}
	if rr := doJSON(t, h, http.MethodPost, "/api/checkout", map[string]any{"quantity": 2}, nil); rr.Code != http.StatusOK {
		t.Fatalf("final checkout failed: %d %s", rr.Code, rr.Body.String())
	}
	c400 := doJSON(t, h, http.MethodPost, "/api/checkout", map[string]any{"quantity": 1}, nil)
	if c400.Code != http.StatusBadRequest {
		t.Fatalf("out of stock status = %d, want 400 (body=%s)", c400.Code, c400.Body.String())
	}
}

func TestIdempotentLockUnlockAndConflict(t *testing.T) {
	_, h := newTestServer(t, "")

	lockPayload := map[string]any{
		"idempotency_key":         "e4b1c872-9b93-4a18-b2ef-3701a2b9e601",
		"sku":                     "PROD-FLASH-001",
		"safety_stock_lock_units": 15,
		"channels":                []string{"amazon", "flipkart"},
	}

	l1 := doJSON(t, h, http.MethodPost, "/api/inventory/lock", lockPayload, nil)
	if l1.Code != http.StatusOK {
		t.Fatalf("lock1 status = %d, body=%s", l1.Code, l1.Body.String())
	}
	var resp1 models.InventoryLockResponse
	if err := json.Unmarshal(l1.Body.Bytes(), &resp1); err != nil {
		t.Fatalf("decode lock1: %v", err)
	}
	if resp1.Status != "LOCKED" || resp1.LockedUnits != 15 || resp1.AvailableUnits != 35 {
		t.Fatalf("unexpected lock1 response: %+v", resp1)
	}

	// Replay on legacy alias endpoint with same idempotency_key must NOT double-lock
	l2 := doJSON(t, h, http.MethodPost, "/mock-marketplace/lock-stock", lockPayload, nil)
	if l2.Code != http.StatusOK {
		t.Fatalf("lock2 status = %d, body=%s", l2.Code, l2.Body.String())
	}
	var resp2 models.InventoryLockResponse
	if err := json.Unmarshal(l2.Body.Bytes(), &resp2); err != nil {
		t.Fatalf("decode lock2: %v", err)
	}
	if resp2.Status != "ALREADY_LOCKED" || resp2.TotalLockedStock != 15 || resp2.AvailableUnits != 35 {
		t.Fatalf("unexpected idempotent replay: %+v", resp2)
	}

	// Locked channel checkout -> 409 Conflict
	cConflict := doJSON(t, h, http.MethodPost, "/api/checkout", map[string]any{"channel": "amazon"}, nil)
	if cConflict.Code != http.StatusConflict {
		t.Fatalf("locked channel checkout status = %d, want 409", cConflict.Code)
	}

	// Unlocked channel checkout still succeeds
	cD2C := doJSON(t, h, http.MethodPost, "/api/checkout", map[string]any{"channel": "d2c"}, nil)
	if cD2C.Code != http.StatusOK {
		t.Fatalf("unlocked d2c checkout status = %d, want 200", cD2C.Code)
	}

	// Targeted unlock (only amazon and 5 units)
	uPartial := doJSON(t, h, http.MethodPost, "/api/inventory/unlock", map[string]any{
		"unlock_units": 5,
		"channels":     []string{"amazon"},
	}, nil)
	if uPartial.Code != http.StatusOK {
		t.Fatalf("partial unlock status = %d", uPartial.Code)
	}
	var uResp models.InventoryUnlockResponse
	if err := json.Unmarshal(uPartial.Body.Bytes(), &uResp); err != nil {
		t.Fatalf("decode partial unlock: %v", err)
	}
	if uResp.ReleasedUnits != 5 || uResp.TotalLockedStock != 10 || len(uResp.ChannelsLocked) != 1 || uResp.ChannelsLocked[0] != "flipkart" {
		t.Fatalf("unexpected partial unlock response: %+v", uResp)
	}

	// Empty body unlock releases remaining stock & clears all channels
	uAll := doJSON(t, h, http.MethodPost, "/mock-marketplace/unlock-stock", nil, nil)
	if uAll.Code != http.StatusOK {
		t.Fatalf("full unlock status = %d, body=%s", uAll.Code, uAll.Body.String())
	}
	var uAllResp models.InventoryUnlockResponse
	if err := json.Unmarshal(uAll.Body.Bytes(), &uAllResp); err != nil {
		t.Fatalf("decode full unlock: %v", err)
	}
	if uAllResp.TotalLockedStock != 0 || len(uAllResp.ChannelsLocked) != 0 {
		t.Fatalf("unexpected full unlock response: %+v", uAllResp)
	}
}

func TestConcurrencySaturation503(t *testing.T) {
	_, h := newTestServer(t, "")

	cfg := doJSON(t, h, http.MethodPost, "/api/config", map[string]any{
		"delay_ms":        150,
		"max_concurrency": 2,
	}, nil)
	if cfg.Code != http.StatusOK {
		t.Fatalf("config update failed: %d %s", cfg.Code, cfg.Body.String())
	}

	var okCount, err503Count atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rr := doJSON(t, h, http.MethodPost, "/api/checkout", map[string]any{"channel": "d2c"}, nil)
			switch rr.Code {
			case http.StatusOK:
				okCount.Add(1)
			case http.StatusServiceUnavailable:
				err503Count.Add(1)
			default:
				t.Errorf("unexpected status code: %d %s", rr.Code, rr.Body.String())
			}
		}()
	}
	wg.Wait()

	if okCount.Load() == 0 || err503Count.Load() == 0 {
		t.Fatalf("expected both 200 and 503 responses, got ok=%d 503=%d", okCount.Load(), err503Count.Load())
	}

	stRR := doJSON(t, h, http.MethodGet, "/api/inventory/status", nil, nil)
	var st models.InventoryStatus
	if err := json.Unmarshal(stRR.Body.Bytes(), &st); err != nil {
		t.Fatalf("decode status: %v", err)
	}
	if st.FailedCheckouts503 != int(err503Count.Load()) {
		t.Fatalf("status failed_checkouts_503=%d, want %d", st.FailedCheckouts503, err503Count.Load())
	}
}

func TestConfigScaleAndReset(t *testing.T) {
	_, h := newTestServer(t, "")

	badCfg := doJSON(t, h, http.MethodPost, "/api/config", map[string]any{"delay_ms": 9999}, nil)
	if badCfg.Code != http.StatusUnprocessableEntity {
		t.Fatalf("bad delay_ms status = %d, want 422", badCfg.Code)
	}
	badConc := doJSON(t, h, http.MethodPost, "/api/config", map[string]any{"max_concurrency": 0}, nil)
	if badConc.Code != http.StatusUnprocessableEntity {
		t.Fatalf("bad max_concurrency status = %d, want 422", badConc.Code)
	}

	// Scale clamping: < 1 -> 1, > 15 -> 15, valid -> exact * 10
	tests := []struct {
		body        map[string]any
		wantInst    int
		wantMaxConc int
	}{
		{map[string]any{"min_instances": 0}, 1, 10},
		{map[string]any{"min_instances": 42}, 15, 150},
		{map[string]any{"recommended_min_instances": 6}, 6, 60},
	}
	for _, tc := range tests {
		rr := doJSON(t, h, http.MethodPost, "/api/scale", tc.body, nil)
		if rr.Code != http.StatusOK {
			t.Fatalf("scale %v failed: %d", tc.body, rr.Code)
		}
		var sc models.ScaleResponse
		if err := json.Unmarshal(rr.Body.Bytes(), &sc); err != nil {
			t.Fatalf("decode scale: %v", err)
		}
		if sc.AllocatedInstances != tc.wantInst || sc.MaxConcurrency != tc.wantMaxConc {
			t.Fatalf("scale %v => %+v, want instances=%d max_conc=%d", tc.body, sc, tc.wantInst, tc.wantMaxConc)
		}
	}

	// Mutate then reset
	_ = doJSON(t, h, http.MethodPost, "/api/checkout", map[string]any{"quantity": 3}, nil)
	rRR := doJSON(t, h, http.MethodPost, "/api/reset", nil, nil)
	if rRR.Code != http.StatusOK {
		t.Fatalf("reset status = %d, want 200", rRR.Code)
	}
	stRR := doJSON(t, h, http.MethodGet, "/api/inventory/status", nil, nil)
	var st models.InventoryStatus
	if err := json.Unmarshal(stRR.Body.Bytes(), &st); err != nil {
		t.Fatalf("decode status: %v", err)
	}
	if st.AvailableStock != 50 || st.SoldStock != 0 || st.SuccessfulCheckouts != 0 || len(st.ChannelsLocked) != 0 {
		t.Fatalf("unexpected state after reset: %+v", st)
	}
}

func TestAsyncTelemetryForwarding(t *testing.T) {
	received := make(chan models.TelemetryEvent, 4)
	collector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var ev models.TelemetryEvent
		if err := json.NewDecoder(r.Body).Decode(&ev); err == nil {
			received <- ev
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	defer collector.Close()

	_, h := newTestServer(t, collector.URL)

	// /health must NOT emit telemetry
	if rr := doJSON(t, h, http.MethodGet, "/health", nil, nil); rr.Code != http.StatusOK {
		t.Fatalf("health failed: %d", rr.Code)
	}

	// /api/checkout MUST emit telemetry with X-Client-Channel
	if rr := doJSON(t, h, http.MethodPost, "/api/checkout", map[string]any{"channel": "amazon"}, map[string]string{
		"X-Client-Channel": "amazon",
	}); rr.Code != http.StatusOK {
		t.Fatalf("checkout failed: %d", rr.Code)
	}

	select {
	case ev := <-received:
		if ev.Endpoint != "/api/checkout" || ev.HTTPMethod != http.MethodPost || ev.StatusCode != http.StatusOK || ev.Channel != "amazon" || ev.ActiveInstances != 1 {
			t.Fatalf("unexpected telemetry event: %+v", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for async telemetry event")
	}

	// Ensure no stray /health event arrived
	select {
	case extra := <-received:
		t.Fatalf("unexpected extra telemetry event: %+v", extra)
	case <-time.After(100 * time.Millisecond):
	}
}

type recordingOMS struct {
	oms.MockAdapter
	lastLockKey string
	lockCalls   int
}

func (r *recordingOMS) Name() string { return "recording-oms" }
func (r *recordingOMS) Mode() string { return "sandbox" }
func (r *recordingOMS) LockStock(ctx context.Context, req oms.LockRequest) (oms.LockResult, error) {
	r.lastLockKey = req.IdempotencyKey
	r.lockCalls++
	return r.MockAdapter.LockStock(ctx, req)
}

func TestOMSStatusAndLockDispatch(t *testing.T) {
	t.Setenv("CHECKOUT_DELAY_MS", "0")
	t.Setenv("MAX_CONCURRENCY", "10")
	t.Setenv("INITIAL_STOCK", "50")

	rec := &recordingOMS{MockAdapter: *oms.NewMockAdapter()}
	h := NewServerWithOMS(store.New(), "", rec)

	stRR := doJSON(t, h, http.MethodGet, "/api/oms/status", nil, nil)
	if stRR.Code != http.StatusOK {
		t.Fatalf("GET /api/oms/status = %d, want 200", stRR.Code)
	}
	var st models.OMSStatusResponse
	if err := json.Unmarshal(stRR.Body.Bytes(), &st); err != nil {
		t.Fatalf("decode oms status: %v", err)
	}
	if st.Provider != "recording-oms" || st.Mode != "sandbox" || !st.Healthy {
		t.Fatalf("unexpected oms status: %+v", st)
	}

	lRR := doJSON(t, h, http.MethodPost, "/api/inventory/lock", map[string]any{
		"idempotency_key":         "oms-sync-key-1",
		"sku":                     "PROD-FLASH-001",
		"safety_stock_lock_units": 10,
		"channels":                []string{"amazon"},
	}, nil)
	if lRR.Code != http.StatusOK {
		t.Fatalf("lock failed: %d %s", lRR.Code, lRR.Body.String())
	}
	var resp models.InventoryLockResponse
	if err := json.Unmarshal(lRR.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode lock resp: %v", err)
	}
	if resp.OMSProvider != "recording-oms" || resp.OMSSyncStatus != "SYNCED" {
		t.Fatalf("unexpected OMS sync fields: %+v", resp)
	}
	if rec.lockCalls != 1 || rec.lastLockKey != "oms-sync-key-1" {
		t.Fatalf("expected OMS lock dispatch with key oms-sync-key-1, got calls=%d key=%q", rec.lockCalls, rec.lastLockKey)
	}
}
