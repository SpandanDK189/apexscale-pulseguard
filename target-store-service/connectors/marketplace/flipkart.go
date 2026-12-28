package marketplace

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/SpandanDK189/pulseguard/target-store-service/connectors/oms"
)

const (
	defaultFlipkartBaseURL    = "https://sandbox-api.flipkart.net"
	defaultFlipkartLocationID = "LOC-DEFAULT"
)

// FlipkartConfig configures the Flipkart Seller API v3 adapter.
type FlipkartConfig struct {
	BaseURL     string
	AccessToken string
	LocationID  string
	Mode        string
	Timeout     time.Duration
	HTTPClient  *http.Client
}

// FlipkartAdapter implements oms.Connector for Flipkart Seller API v3.
type FlipkartAdapter struct {
	baseURL     string
	accessToken string
	locationID  string
	mode        string
	timeout     time.Duration
	http        httpHelper

	mu               sync.Mutex
	idempotencyCache map[string]oms.LockResult
}

// NewFlipkartAdapter validates config and constructs a FlipkartAdapter.
func NewFlipkartAdapter(cfg FlipkartConfig) (*FlipkartAdapter, error) {
	base := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if base == "" {
		base = defaultFlipkartBaseURL
	}
	token := strings.TrimSpace(cfg.AccessToken)
	if token == "" {
		return nil, errors.New("flipkart access token is required")
	}
	loc := strings.TrimSpace(cfg.LocationID)
	if loc == "" {
		loc = defaultFlipkartLocationID
	}
	timeout := normalizeTimeout(cfg.Timeout)
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: timeout}
	}

	return &FlipkartAdapter{
		baseURL:     base,
		accessToken: token,
		locationID:  loc,
		mode:        normalizeMode(cfg.Mode),
		timeout:     timeout,
		http: httpHelper{
			provider: ProviderFlipkart,
			client:   client,
			timeout:  timeout,
		},
		idempotencyCache: make(map[string]oms.LockResult),
	}, nil
}

// Name returns "flipkart".
func (f *FlipkartAdapter) Name() string { return ProviderFlipkart }

// Mode returns "sandbox" or "production".
func (f *FlipkartAdapter) Mode() string { return f.mode }

// Timeout returns the clamped request timeout (<=2000ms).
func (f *FlipkartAdapter) Timeout() time.Duration { return f.timeout }

func (f *FlipkartAdapter) headers(idempotencyKey string) map[string]string {
	h := map[string]string{
		"Authorization": "Bearer " + f.accessToken,
	}
	if idempotencyKey != "" {
		h["X-Idempotency-Key"] = idempotencyKey
	}
	return h
}

type flipkartInventoryUpdate struct {
	Locations []struct {
		ID        string `json:"id"`
		Inventory int    `json:"inventory"`
	} `json:"locations"`
	Action         string `json:"action"` // "HOLD" | "RELEASE"
	IdempotencyKey string `json:"idempotency_key,omitempty"`
	Reason         string `json:"reason,omitempty"`
}

type flipkartUpdateResp struct {
	Status string `json:"status"`
}

type flipkartListingResp struct {
	SKU       string `json:"sku"`
	Available int    `json:"available"`
	Reserved  int    `json:"reserved"`
	Total     int    `json:"total"`
}

// LockStock idempotently holds stock via Flipkart Seller Listings v3 inventory API.
func (f *FlipkartAdapter) LockStock(ctx context.Context, req oms.LockRequest) (oms.LockResult, error) {
	if err := req.Validate(); err != nil {
		return oms.LockResult{}, err
	}

	f.mu.Lock()
	if cached, ok := f.idempotencyCache[req.IdempotencyKey]; ok {
		f.mu.Unlock()
		replay := cached
		replay.Status = "ALREADY_LOCKED"
		replay.Message = fmt.Sprintf("Idempotent replay: Flipkart lock for key '%s' already synced.", req.IdempotencyKey)
		return replay, nil
	}
	f.mu.Unlock()

	payload := map[string]flipkartInventoryUpdate{
		req.SKU: {
			Locations: []struct {
				ID        string `json:"id"`
				Inventory int    `json:"inventory"`
			}{{ID: f.locationID, Inventory: req.Units}},
			Action:         "HOLD",
			IdempotencyKey: req.IdempotencyKey,
			Reason:         req.Reason,
		},
	}

	var apiResp flipkartUpdateResp
	endpoint := f.baseURL + "/sellers/listings/v3/update/inventory"
	if err := f.http.doJSON(ctx, http.MethodPost, endpoint, f.headers(req.IdempotencyKey), payload, &apiResp); err != nil {
		return oms.LockResult{}, err
	}

	res := oms.LockResult{
		Provider:       ProviderFlipkart,
		Status:         "LOCKED",
		SKU:            req.SKU,
		LockedUnits:    req.Units,
		ChannelsLocked: []string{ProviderFlipkart},
		IdempotencyKey: req.IdempotencyKey,
		Timestamp:      utcTimestamp(),
		Message:        fmt.Sprintf("Flipkart v3 inventory update: %s", apiResp.Status),
	}

	f.mu.Lock()
	f.idempotencyCache[req.IdempotencyKey] = res
	f.mu.Unlock()
	return res, nil
}

// UnlockStock releases a safety buffer hold on Flipkart Seller API v3.
func (f *FlipkartAdapter) UnlockStock(ctx context.Context, req oms.UnlockRequest) (oms.UnlockResult, error) {
	sku := strings.TrimSpace(req.SKU)
	if sku == "" {
		sku = "PROD-FLASH-001"
	}
	qty := 0
	if req.Units != nil && *req.Units > 0 {
		qty = *req.Units
	}

	payload := map[string]flipkartInventoryUpdate{
		sku: {
			Locations: []struct {
				ID        string `json:"id"`
				Inventory int    `json:"inventory"`
			}{{ID: f.locationID, Inventory: qty}},
			Action: "RELEASE",
			Reason: "PulseGuard hold released",
		},
	}
	endpoint := f.baseURL + "/sellers/listings/v3/update/inventory"
	if err := f.http.doJSON(ctx, http.MethodPost, endpoint, f.headers(""), payload, nil); err != nil {
		return oms.UnlockResult{}, err
	}

	return oms.UnlockResult{
		Provider:       ProviderFlipkart,
		Status:         "UNLOCKED",
		SKU:            sku,
		ReleasedUnits:  qty,
		ChannelsLocked: []string{},
		Timestamp:      utcTimestamp(),
		Message:        "Flipkart v3 hold released.",
	}, nil
}

// GetInventory fetches live listing inventory from Flipkart Seller API v3.
func (f *FlipkartAdapter) GetInventory(ctx context.Context, sku string) (oms.InventorySnapshot, error) {
	cleanSKU := strings.TrimSpace(sku)
	if cleanSKU == "" {
		return oms.InventorySnapshot{}, errors.New("sku is required")
	}

	endpoint := f.baseURL + "/sellers/listings/v3/" + url.PathEscape(cleanSKU)
	var apiResp flipkartListingResp
	if err := f.http.doJSON(ctx, http.MethodGet, endpoint, f.headers(""), nil, &apiResp); err != nil {
		return oms.InventorySnapshot{}, err
	}
	return oms.InventorySnapshot{
		Provider:       ProviderFlipkart,
		SKU:            apiResp.SKU,
		TotalStock:     apiResp.Total,
		AvailableStock: apiResp.Available,
		LockedStock:    apiResp.Reserved,
		ChannelsLocked: []string{},
		Timestamp:      utcTimestamp(),
	}, nil
}

// HealthCheck probes Flipkart Seller API v3 health.
func (f *FlipkartAdapter) HealthCheck(ctx context.Context) error {
	return f.http.doJSON(ctx, http.MethodGet, f.baseURL+"/sellers/v3/health", f.headers(""), nil, nil)
}
