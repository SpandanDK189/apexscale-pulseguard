package marketplace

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

	"github.com/SpandanDK189/pulseguard/target-store-service/connectors/oms"
)

type roundTripFunc func(req *http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func jsonResp(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(bytes.NewBufferString(body)),
	}
}

func TestAmazonSPAdapter(t *testing.T) {
	if _, err := NewAmazonSPAdapter(AmazonSPConfig{}); err == nil {
		t.Fatal("expected error for missing Amazon credentials")
	}

	var calls atomic.Int32
	var lastToken, lastIdemp, lastQuery, lastPath string
	client := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			attempt := calls.Add(1)
			lastToken = req.Header.Get("x-amz-access-token")
			lastIdemp = req.Header.Get("Idempotency-Key")
			lastQuery = req.URL.RawQuery
			lastPath = req.URL.Path

			switch {
			case req.Method == http.MethodPatch:
				if attempt == 1 {
					return jsonResp(http.StatusServiceUnavailable, `{"errors":[{"code":"Unavailable"}]}`), nil
				}
				return jsonResp(http.StatusOK, `{"sku":"PROD-FLASH-001","status":"ACCEPTED"}`), nil
			case strings.Contains(req.URL.Path, "/fba/inventory/v1/summaries"):
				return jsonResp(http.StatusOK, `{"payload":{"inventorySummaries":[{"sellerSku":"PROD-FLASH-001","totalQuantity":100,"inventoryDetails":{"fulfillableQuantity":80,"reservedQuantity":{"totalReservedQuantity":20}}}]}}`), nil
			default:
				return jsonResp(http.StatusOK, `{"payload":[]}`), nil
			}
		}),
	}

	adapter, err := NewAmazonSPAdapter(AmazonSPConfig{
		AccessToken: "amz-token",
		SellerID:    "SELLER123",
		Timeout:     5 * time.Second,
		HTTPClient:  client,
	})
	if err != nil {
		t.Fatalf("NewAmazonSPAdapter failed: %v", err)
	}
	if adapter.Timeout() != oms.MaxWatchdogTimeout {
		t.Fatalf("timeout = %v, want %v", adapter.Timeout(), oms.MaxWatchdogTimeout)
	}

	ctx := context.Background()
	lockReq := oms.LockRequest{
		IdempotencyKey: "amz-key-1",
		SKU:            "PROD-FLASH-001",
		Units:          15,
		Channels:       []string{"amazon"},
	}
	r1, err := adapter.LockStock(ctx, lockReq)
	if err != nil || r1.Status != "LOCKED" || calls.Load() != 2 {
		t.Fatalf("unexpected r1=%+v err=%v calls=%d", r1, err, calls.Load())
	}
	if lastToken != "amz-token" || lastIdemp != "amz-key-1" || !strings.Contains(lastQuery, defaultAmazonMarketplaceID) {
		t.Fatalf("unexpected Amazon request headers/query token=%q idemp=%q query=%q", lastToken, lastIdemp, lastQuery)
	}

	// Idempotent replay sends zero additional HTTP calls
	r2, err := adapter.LockStock(ctx, lockReq)
	if err != nil || r2.Status != "ALREADY_LOCKED" || calls.Load() != 2 {
		t.Fatalf("expected ALREADY_LOCKED with 0 extra HTTP calls, got r2=%+v calls=%d", r2, calls.Load())
	}

	snap, err := adapter.GetInventory(ctx, "PROD-FLASH-001")
	if err != nil || snap.TotalStock != 100 || snap.AvailableStock != 80 || snap.LockedStock != 20 {
		t.Fatalf("unexpected Amazon snapshot: %+v err=%v", snap, err)
	}

	if err := adapter.HealthCheck(ctx); err != nil || lastPath != "/sellers/v1/marketplaceParticipations" {
		t.Fatalf("HealthCheck failed: err=%v path=%s", err, lastPath)
	}

	qty := 15
	if _, err := adapter.UnlockStock(ctx, oms.UnlockRequest{SKU: "PROD-FLASH-001", Units: &qty}); err != nil {
		t.Fatalf("UnlockStock failed: %v", err)
	}
}

func TestFlipkartAdapter(t *testing.T) {
	if _, err := NewFlipkartAdapter(FlipkartConfig{}); err == nil {
		t.Fatal("expected error for missing Flipkart token")
	}

	var calls atomic.Int32
	var lastAuth, lastIdemp string
	client := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			calls.Add(1)
			lastAuth = req.Header.Get("Authorization")
			lastIdemp = req.Header.Get("X-Idempotency-Key")
			switch req.URL.Path {
			case "/sellers/listings/v3/update/inventory":
				return jsonResp(http.StatusOK, `{"status":"SUCCESS"}`), nil
			case "/sellers/listings/v3/PROD-FLASH-001":
				return jsonResp(http.StatusOK, `{"sku":"PROD-FLASH-001","total":200,"available":170,"reserved":30}`), nil
			default:
				return jsonResp(http.StatusOK, `{"status":"UP"}`), nil
			}
		}),
	}

	adapter, err := NewFlipkartAdapter(FlipkartConfig{
		AccessToken: "fk-token",
		LocationID:  "WH-BLR-2",
		HTTPClient:  client,
	})
	if err != nil {
		t.Fatalf("NewFlipkartAdapter failed: %v", err)
	}

	ctx := context.Background()
	req := oms.LockRequest{IdempotencyKey: "fk-key-1", SKU: "PROD-FLASH-001", Units: 30, Channels: []string{"flipkart"}}
	r1, err := adapter.LockStock(ctx, req)
	if err != nil || r1.Status != "LOCKED" || lastAuth != "Bearer fk-token" || lastIdemp != "fk-key-1" {
		t.Fatalf("unexpected Flipkart lock: r1=%+v err=%v auth=%q idemp=%q", r1, err, lastAuth, lastIdemp)
	}
	r2, err := adapter.LockStock(ctx, req)
	if err != nil || r2.Status != "ALREADY_LOCKED" || calls.Load() != 1 {
		t.Fatalf("expected Flipkart ALREADY_LOCKED with 1 total call, got r2=%+v calls=%d", r2, calls.Load())
	}

	snap, err := adapter.GetInventory(ctx, "PROD-FLASH-001")
	if err != nil || snap.AvailableStock != 170 || snap.LockedStock != 30 {
		t.Fatalf("unexpected Flipkart snapshot: %+v err=%v", snap, err)
	}
	if err := adapter.HealthCheck(ctx); err != nil {
		t.Fatalf("Flipkart HealthCheck failed: %v", err)
	}
	qty := 30
	if _, err := adapter.UnlockStock(ctx, oms.UnlockRequest{SKU: "PROD-FLASH-001", Units: &qty}); err != nil {
		t.Fatalf("Flipkart UnlockStock failed: %v", err)
	}
}

func TestONDCAdapter(t *testing.T) {
	if _, err := NewONDCAdapter(ONDCConfig{}); err == nil {
		t.Fatal("expected error for missing ONDC config")
	}

	var calls atomic.Int32
	var lastEnv becknUpdateEnvelope
	client := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			calls.Add(1)
			switch req.URL.Path {
			case "/on_update":
				b, _ := io.ReadAll(req.Body)
				_ = json.Unmarshal(b, &lastEnv)
				return jsonResp(http.StatusOK, `{"message":{"ack":{"status":"ACK"}}}`), nil
			case "/status":
				return jsonResp(http.StatusOK, `{"message":{"order":{"items":[{"id":"PROD-FLASH-001","quantity":{"available":{"count":45},"maximum":{"count":60},"reserved":{"count":15}}}]}}}`), nil
			default:
				return jsonResp(http.StatusOK, `{"status":"OK"}`), nil
			}
		}),
	}

	adapter, err := NewONDCAdapter(ONDCConfig{
		SubscriberID: "sub.apexscale.in",
		BppID:        "bpp.apexscale.in",
		AuthHeader:   "Signature keyId=\"test\"",
		HTTPClient:   client,
	})
	if err != nil {
		t.Fatalf("NewONDCAdapter failed: %v", err)
	}

	ctx := context.Background()
	req := oms.LockRequest{IdempotencyKey: "ondc-key-1", SKU: "PROD-FLASH-001", Units: 15, Channels: []string{"ondc"}}
	r1, err := adapter.LockStock(ctx, req)
	if err != nil || r1.Status != "LOCKED" {
		t.Fatalf("ONDC LockStock failed: r1=%+v err=%v", r1, err)
	}
	if lastEnv.Context.Domain != defaultONDCDomain || lastEnv.Context.MessageID != "ondc-key-1" {
		t.Fatalf("unexpected Beckn envelope context: %+v", lastEnv.Context)
	}
	r2, err := adapter.LockStock(ctx, req)
	if err != nil || r2.Status != "ALREADY_LOCKED" || calls.Load() != 1 {
		t.Fatalf("expected ONDC ALREADY_LOCKED with 1 total call, got r2=%+v calls=%d", r2, calls.Load())
	}

	snap, err := adapter.GetInventory(ctx, "PROD-FLASH-001")
	if err != nil || snap.TotalStock != 60 || snap.AvailableStock != 45 || snap.LockedStock != 15 {
		t.Fatalf("unexpected ONDC snapshot: %+v err=%v", snap, err)
	}
	if err := adapter.HealthCheck(ctx); err != nil {
		t.Fatalf("ONDC HealthCheck failed: %v", err)
	}
	qty := 15
	if _, err := adapter.UnlockStock(ctx, oms.UnlockRequest{SKU: "PROD-FLASH-001", Units: &qty}); err != nil {
		t.Fatalf("ONDC UnlockStock failed: %v", err)
	}
}

type stubChannelAdapter struct {
	name      string
	lockErr   error
	lockCalls atomic.Int32
}

func (s *stubChannelAdapter) Name() string { return s.name }
func (s *stubChannelAdapter) Mode() string { return "sandbox" }
func (s *stubChannelAdapter) LockStock(_ context.Context, req oms.LockRequest) (oms.LockResult, error) {
	s.lockCalls.Add(1)
	if s.lockErr != nil {
		return oms.LockResult{}, s.lockErr
	}
	return oms.LockResult{Provider: s.name, Status: "LOCKED", SKU: req.SKU, LockedUnits: req.Units, ChannelsLocked: []string{s.name}, IdempotencyKey: req.IdempotencyKey}, nil
}
func (s *stubChannelAdapter) UnlockStock(_ context.Context, req oms.UnlockRequest) (oms.UnlockResult, error) {
	return oms.UnlockResult{Provider: s.name, Status: "UNLOCKED", SKU: req.SKU, ReleasedUnits: 10}, nil
}
func (s *stubChannelAdapter) GetInventory(_ context.Context, sku string) (oms.InventorySnapshot, error) {
	return oms.InventorySnapshot{Provider: s.name, SKU: sku, TotalStock: 100, AvailableStock: 90, LockedStock: 10}, nil
}
func (s *stubChannelAdapter) HealthCheck(_ context.Context) error { return s.lockErr }

func TestMultiMarketplaceRouterAndRegistry(t *testing.T) {
	amz := &stubChannelAdapter{name: ProviderAmazon}
	fk := &stubChannelAdapter{name: ProviderFlipkart}
	ondc := &stubChannelAdapter{name: ProviderONDC, lockErr: errors.New("gateway timeout")}

	router, err := NewMultiMarketplaceRouter(map[string]oms.Connector{
		ProviderAmazon:   amz,
		ProviderFlipkart: fk,
		ProviderONDC:     ondc,
	}, 2*time.Second)
	if err != nil {
		t.Fatalf("NewMultiMarketplaceRouter failed: %v", err)
	}

	// Selective fan-out hits only amazon & flipkart (not ondc)
	res, err := router.LockStock(context.Background(), oms.LockRequest{
		IdempotencyKey: "multi-1",
		SKU:            "PROD-FLASH-001",
		Units:          10,
		Channels:       []string{"amazon", "flipkart"},
	})
	if err != nil || res.Status != "LOCKED" || len(res.ChannelsLocked) != 2 || ondc.lockCalls.Load() != 0 {
		t.Fatalf("unexpected selective fan-out: res=%+v err=%v ondcCalls=%d", res, err, ondc.lockCalls.Load())
	}

	// "all" fan-out isolates ondc error while reporting PARTIAL_LOCK
	resAll, errAll := router.LockStock(context.Background(), oms.LockRequest{
		IdempotencyKey: "multi-2",
		SKU:            "PROD-FLASH-001",
		Units:          10,
		Channels:       []string{"all"},
	})
	if errAll == nil || resAll.Status != "PARTIAL_LOCK" || len(resAll.ChannelsLocked) != 2 || ondc.lockCalls.Load() != 1 {
		t.Fatalf("unexpected partial fan-out: res=%+v err=%v", resAll, errAll)
	}

	// Verify init() registered all direct marketplace adapters in oms registry
	providers := strings.Join(oms.SupportedProviders(), ",")
	for _, want := range []string{"mock", "unicommerce", "amazon", "flipkart", "ondc", "marketplace-multi"} {
		if !strings.Contains(providers, want) {
			t.Errorf("expected provider %q in registry (%s)", want, providers)
		}
	}
}
