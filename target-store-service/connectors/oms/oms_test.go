package oms

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type roundTripFunc func(req *http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func jsonResponse(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(bytes.NewBufferString(body)),
	}
}

func TestMockAdapterLifecycleAndIdempotency(t *testing.T) {
	m := NewMockAdapter()
	ctx := context.Background()

	if m.Name() != ProviderMock || m.Mode() != "mock" {
		t.Fatalf("unexpected identity: %s/%s", m.Name(), m.Mode())
	}
	if err := m.HealthCheck(ctx); err != nil {
		t.Fatalf("HealthCheck failed: %v", err)
	}

	// Invalid request validation
	if _, err := m.LockStock(ctx, LockRequest{SKU: "PROD-FLASH-001", Units: 10, Channels: []string{"amazon"}}); err == nil {
		t.Fatal("expected error for missing idempotency_key")
	}
	if _, err := m.LockStock(ctx, LockRequest{IdempotencyKey: "k1", SKU: "PROD-FLASH-001", Units: 10, Channels: []string{"ebay"}}); err == nil {
		t.Fatal("expected error for unsupported channel")
	}

	req := LockRequest{
		IdempotencyKey: "uuid-lock-1",
		SKU:            "PROD-FLASH-001",
		Units:          25,
		Channels:       []string{"amazon", "flipkart"},
		Reason:         "spike guard",
	}
	r1, err := m.LockStock(ctx, req)
	if err != nil {
		t.Fatalf("first LockStock failed: %v", err)
	}
	if r1.Status != "LOCKED" || r1.LockedUnits != 25 || r1.AvailableUnits != 475 {
		t.Fatalf("unexpected r1: %+v", r1)
	}

	// Idempotent replay must NOT double-lock
	r2, err := m.LockStock(ctx, req)
	if err != nil {
		t.Fatalf("replay LockStock failed: %v", err)
	}
	if r2.Status != "ALREADY_LOCKED" || r2.AvailableUnits != 475 {
		t.Fatalf("unexpected replay: %+v", r2)
	}

	snap, err := m.GetInventory(ctx, "PROD-FLASH-001")
	if err != nil {
		t.Fatalf("GetInventory failed: %v", err)
	}
	if snap.AvailableStock != 475 || snap.LockedStock != 25 {
		t.Fatalf("unexpected snapshot: %+v", snap)
	}

	// Partial unlock
	five := 5
	u1, err := m.UnlockStock(ctx, UnlockRequest{SKU: "PROD-FLASH-001", Units: &five, Channels: []string{"amazon"}})
	if err != nil {
		t.Fatalf("partial unlock failed: %v", err)
	}
	if u1.ReleasedUnits != 5 || u1.AvailableUnits != 480 || len(u1.ChannelsLocked) != 1 || u1.ChannelsLocked[0] != "flipkart" {
		t.Fatalf("unexpected u1: %+v", u1)
	}

	// Full unlock
	u2, err := m.UnlockStock(ctx, UnlockRequest{SKU: "PROD-FLASH-001"})
	if err != nil {
		t.Fatalf("full unlock failed: %v", err)
	}
	if u2.ReleasedUnits != 20 || u2.AvailableUnits != 500 || len(u2.ChannelsLocked) != 0 {
		t.Fatalf("unexpected u2: %+v", u2)
	}
}

func TestUnicommerceAdapterContractsRetryAndTimeoutClamp(t *testing.T) {
	// Missing credentials rejected
	if _, err := NewUnicommerceAdapter(UnicommerceConfig{}); err == nil {
		t.Fatal("expected error for empty config")
	}

	var calls atomic.Int32
	var lastAuth, lastFacility, lastIdemp, lastPath string
	var lastPayload unicommerceAdjustPayload

	client := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			attempt := calls.Add(1)
			lastAuth = req.Header.Get("Authorization")
			lastFacility = req.Header.Get("Facility")
			lastIdemp = req.Header.Get("Idempotency-Key")
			lastPath = req.URL.Path

			switch req.URL.Path {
			case "/services/rest/v1/inventory/adjust":
				b, _ := io.ReadAll(req.Body)
				_ = json.Unmarshal(b, &lastPayload)
				// Fail first attempt with transient 503 to verify single retry recovery
				if attempt == 1 {
					return jsonResponse(http.StatusServiceUnavailable, `{"message":"temporary"}`), nil
				}
				return jsonResponse(http.StatusOK, `{"successful":true,"openSale":480,"message":"ok"}`), nil
			case "/services/rest/v1/inventory/inventorySnapshot/get":
				return jsonResponse(http.StatusOK, `{"successful":true,"inventorySnapshots":[{"itemTypeSKU":"PROD-FLASH-001","inventory":500,"inventoryBlocked":20,"openSale":480}]}`), nil
			case "/services/rest/v1/health":
				return jsonResponse(http.StatusOK, `{"status":"UP"}`), nil
			default:
				return jsonResponse(http.StatusNotFound, `{}`), nil
			}
		}),
	}

	adapter, err := NewUnicommerceAdapter(UnicommerceConfig{
		BaseURL:      "https://sandbox.unicommerce.example/",
		APIToken:     "tok-secret",
		FacilityCode: "BLR-WH-01",
		Timeout:      9 * time.Second, // must clamp to 2000ms
		HTTPClient:   client,
	})
	if err != nil {
		t.Fatalf("NewUnicommerceAdapter failed: %v", err)
	}
	if adapter.Timeout() != MaxWatchdogTimeout {
		t.Fatalf("timeout = %v, want clamped %v", adapter.Timeout(), MaxWatchdogTimeout)
	}
	if adapter.Name() != ProviderUnicommerce || adapter.Mode() != "sandbox" {
		t.Fatalf("unexpected identity: %s/%s", adapter.Name(), adapter.Mode())
	}

	ctx := context.Background()
	lockReq := LockRequest{
		IdempotencyKey: "uni-idemp-1",
		SKU:            "PROD-FLASH-001",
		Units:          20,
		Channels:       []string{"amazon", "flipkart"},
		Reason:         "surge detected",
	}

	res1, err := adapter.LockStock(ctx, lockReq)
	if err != nil {
		t.Fatalf("LockStock failed: %v", err)
	}
	if res1.Status != "LOCKED" || res1.AvailableUnits != 480 {
		t.Fatalf("unexpected res1: %+v", res1)
	}
	if calls.Load() != 2 {
		t.Fatalf("expected 2 calls (1 retry on 503), got %d", calls.Load())
	}
	if lastAuth != "Bearer tok-secret" || lastFacility != "BLR-WH-01" || lastIdemp != "uni-idemp-1" {
		t.Fatalf("unexpected headers auth=%q fac=%q idemp=%q", lastAuth, lastFacility, lastIdemp)
	}
	if lastPayload.AdjustmentType != "HOLD" || lastPayload.ItemSKU != "PROD-FLASH-001" || lastPayload.Quantity != 20 {
		t.Fatalf("unexpected adjust payload: %+v", lastPayload)
	}

	// Idempotent replay must NOT issue any additional HTTP call
	res2, err := adapter.LockStock(ctx, lockReq)
	if err != nil {
		t.Fatalf("replay LockStock failed: %v", err)
	}
	if res2.Status != "ALREADY_LOCKED" || calls.Load() != 2 {
		t.Fatalf("expected ALREADY_LOCKED with 0 extra HTTP calls, got status=%s calls=%d", res2.Status, calls.Load())
	}

	// Unlock sends RELEASE
	qty := 20
	uRes, err := adapter.UnlockStock(ctx, UnlockRequest{SKU: "PROD-FLASH-001", Units: &qty, Channels: []string{"amazon"}})
	if err != nil {
		t.Fatalf("UnlockStock failed: %v", err)
	}
	if uRes.Status != "UNLOCKED" || lastPayload.AdjustmentType != "RELEASE" {
		t.Fatalf("unexpected unlock: %+v payload=%+v", uRes, lastPayload)
	}

	// GetInventory parses snapshot
	snap, err := adapter.GetInventory(ctx, "PROD-FLASH-001")
	if err != nil {
		t.Fatalf("GetInventory failed: %v", err)
	}
	if snap.TotalStock != 500 || snap.LockedStock != 20 || snap.AvailableStock != 480 {
		t.Fatalf("unexpected snapshot: %+v", snap)
	}

	// HealthCheck hits /health
	if err := adapter.HealthCheck(ctx); err != nil {
		t.Fatalf("HealthCheck failed: %v", err)
	}
	if lastPath != "/services/rest/v1/health" {
		t.Fatalf("expected health path, got %s", lastPath)
	}
}

func TestFactoryRegistryAndEnv(t *testing.T) {
	t.Setenv("OMS_PROVIDER", "")
	conn, err := NewFromEnv()
	if err != nil || conn.Name() != ProviderMock {
		t.Fatalf("expected default mock adapter, got conn=%v err=%v", conn, err)
	}

	// Unicommerce without creds fails cleanly
	t.Setenv("OMS_PROVIDER", ProviderUnicommerce)
	t.Setenv("UNICOMMERCE_BASE_URL", "")
	t.Setenv("UNICOMMERCE_API_TOKEN", "")
	if _, err := NewFromEnv(); err == nil {
		t.Fatal("expected error for unicommerce without credentials")
	}

	// Unicommerce with creds succeeds
	t.Setenv("UNICOMMERCE_BASE_URL", "https://sandbox.unicommerce.example")
	t.Setenv("UNICOMMERCE_API_TOKEN", "tok-123")
	conn, err = NewFromEnv()
	if err != nil || conn.Name() != ProviderUnicommerce {
		t.Fatalf("expected unicommerce adapter, got conn=%v err=%v", conn, err)
	}

	// Unknown provider returns ErrNotImplemented
	if _, err := NewByName("unknown-oms"); !errors.Is(err, ErrNotImplemented) {
		t.Fatalf("expected ErrNotImplemented, got %v", err)
	}

	// Extensible registration works for future EasyEcom/Vinculum adapters
	Register("test-custom", func() (Connector, error) {
		return NewMockAdapter(), nil
	})
	if c, err := NewByName("test-custom"); err != nil || c == nil {
		t.Fatalf("expected custom registered provider to work, got err=%v", err)
	}
	providers := strings.Join(SupportedProviders(), ",")
	if !strings.Contains(providers, "mock") || !strings.Contains(providers, "unicommerce") {
		t.Fatalf("unexpected providers list: %s", providers)
	}
}
