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
	defaultAmazonBaseURL       = "https://sandbox.sellingpartnerapi-eu.amazon.com"
	defaultAmazonMarketplaceID = "A21TJRUUN4KGV" // Amazon India
)

// AmazonSPConfig configures the Amazon Selling Partner API (SP-API) adapter.
type AmazonSPConfig struct {
	BaseURL       string
	AccessToken   string
	SellerID      string
	MarketplaceID string
	Mode          string
	Timeout       time.Duration
	HTTPClient    *http.Client
}

// AmazonSPAdapter implements oms.Connector for Amazon SP-API.
type AmazonSPAdapter struct {
	baseURL       string
	accessToken   string
	sellerID      string
	marketplaceID string
	mode          string
	timeout       time.Duration
	http          httpHelper

	mu               sync.Mutex
	idempotencyCache map[string]oms.LockResult
}

// NewAmazonSPAdapter validates configuration and builds an AmazonSPAdapter.
func NewAmazonSPAdapter(cfg AmazonSPConfig) (*AmazonSPAdapter, error) {
	base := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if base == "" {
		base = defaultAmazonBaseURL
	}
	token := strings.TrimSpace(cfg.AccessToken)
	if token == "" {
		return nil, errors.New("amazon SP-API access token is required")
	}
	sellerID := strings.TrimSpace(cfg.SellerID)
	if sellerID == "" {
		return nil, errors.New("amazon seller ID is required")
	}
	mpID := strings.TrimSpace(cfg.MarketplaceID)
	if mpID == "" {
		mpID = defaultAmazonMarketplaceID
	}
	timeout := normalizeTimeout(cfg.Timeout)
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: timeout}
	}

	return &AmazonSPAdapter{
		baseURL:       base,
		accessToken:   token,
		sellerID:      sellerID,
		marketplaceID: mpID,
		mode:          normalizeMode(cfg.Mode),
		timeout:       timeout,
		http: httpHelper{
			provider: ProviderAmazon,
			client:   client,
			timeout:  timeout,
		},
		idempotencyCache: make(map[string]oms.LockResult),
	}, nil
}

// Name returns "amazon".
func (a *AmazonSPAdapter) Name() string { return ProviderAmazon }

// Mode returns "sandbox" or "production".
func (a *AmazonSPAdapter) Mode() string { return a.mode }

// Timeout returns the clamped request timeout (<=2000ms).
func (a *AmazonSPAdapter) Timeout() time.Duration { return a.timeout }

func (a *AmazonSPAdapter) headers(idempotencyKey string) map[string]string {
	h := map[string]string{
		"x-amz-access-token": a.accessToken,
	}
	if idempotencyKey != "" {
		h["Idempotency-Key"] = idempotencyKey
	}
	return h
}

type amazonPatchPayload struct {
	ProductType string `json:"productType"`
	Patches     []struct {
		Op    string `json:"op"`
		Path  string `json:"path"`
		Value []any  `json:"value"`
	} `json:"patches"`
}

func buildAmazonInventoryPatch(op, status string, qty int, reason string) amazonPatchPayload {
	var p amazonPatchPayload
	p.ProductType = "PRODUCT"
	p.Patches = []struct {
		Op    string `json:"op"`
		Path  string `json:"path"`
		Value []any  `json:"value"`
	}{
		{
			Op:   op,
			Path: "/attributes/fulfillment_availability",
			Value: []any{
				map[string]any{
					"fulfillment_channel_code": "DEFAULT",
					"quantity":                 qty,
					"pulseguard_hold_status":   status,
					"remarks":                  reason,
				},
			},
		},
	}
	return p
}

type amazonPatchResp struct {
	SKU    string `json:"sku"`
	Status string `json:"status"`
}

type amazonInventoryResp struct {
	Payload struct {
		InventorySummaries []struct {
			SellerSKU        string `json:"sellerSku"`
			TotalQuantity    int    `json:"totalQuantity"`
			InventoryDetails struct {
				FulfillableQuantity int `json:"fulfillableQuantity"`
				ReservedQuantity    struct {
					TotalReservedQuantity int `json:"totalReservedQuantity"`
				} `json:"reservedQuantity"`
			} `json:"inventoryDetails"`
		} `json:"inventorySummaries"`
	} `json:"payload"`
}

// LockStock idempotently holds inventory on Amazon SP-API via Listings Items PATCH.
func (a *AmazonSPAdapter) LockStock(ctx context.Context, req oms.LockRequest) (oms.LockResult, error) {
	if err := req.Validate(); err != nil {
		return oms.LockResult{}, err
	}

	a.mu.Lock()
	if cached, ok := a.idempotencyCache[req.IdempotencyKey]; ok {
		a.mu.Unlock()
		replay := cached
		replay.Status = "ALREADY_LOCKED"
		replay.Message = fmt.Sprintf("Idempotent replay: Amazon lock for key '%s' already synced.", req.IdempotencyKey)
		return replay, nil
	}
	a.mu.Unlock()

	endpoint := fmt.Sprintf(
		"%s/listings/2021-08-01/items/%s/%s?marketplaceIds=%s",
		a.baseURL,
		url.PathEscape(a.sellerID),
		url.PathEscape(req.SKU),
		url.QueryEscape(a.marketplaceID),
	)
	body := buildAmazonInventoryPatch("replace", "HOLD", req.Units, req.Reason)
	var apiResp amazonPatchResp
	if err := a.http.doJSON(ctx, http.MethodPatch, endpoint, a.headers(req.IdempotencyKey), body, &apiResp); err != nil {
		return oms.LockResult{}, err
	}

	res := oms.LockResult{
		Provider:       ProviderAmazon,
		Status:         "LOCKED",
		SKU:            req.SKU,
		LockedUnits:    req.Units,
		AvailableUnits: 0,
		ChannelsLocked: []string{ProviderAmazon},
		IdempotencyKey: req.IdempotencyKey,
		Timestamp:      utcTimestamp(),
		Message:        fmt.Sprintf("Amazon SP-API PATCH status: %s", apiResp.Status),
	}

	a.mu.Lock()
	a.idempotencyCache[req.IdempotencyKey] = res
	a.mu.Unlock()
	return res, nil
}

// UnlockStock releases a safety stock hold on Amazon SP-API.
func (a *AmazonSPAdapter) UnlockStock(ctx context.Context, req oms.UnlockRequest) (oms.UnlockResult, error) {
	sku := strings.TrimSpace(req.SKU)
	if sku == "" {
		sku = "PROD-FLASH-001"
	}
	qty := 0
	if req.Units != nil && *req.Units > 0 {
		qty = *req.Units
	}

	endpoint := fmt.Sprintf(
		"%s/listings/2021-08-01/items/%s/%s?marketplaceIds=%s",
		a.baseURL,
		url.PathEscape(a.sellerID),
		url.PathEscape(sku),
		url.QueryEscape(a.marketplaceID),
	)
	body := buildAmazonInventoryPatch("replace", "RELEASE", qty, "PulseGuard hold released")
	if err := a.http.doJSON(ctx, http.MethodPatch, endpoint, a.headers(""), body, nil); err != nil {
		return oms.UnlockResult{}, err
	}

	return oms.UnlockResult{
		Provider:       ProviderAmazon,
		Status:         "UNLOCKED",
		SKU:            sku,
		ReleasedUnits:  qty,
		ChannelsLocked: []string{},
		Timestamp:      utcTimestamp(),
		Message:        "Amazon SP-API hold released.",
	}, nil
}

// GetInventory fetches FBA inventory summaries from Amazon SP-API.
func (a *AmazonSPAdapter) GetInventory(ctx context.Context, sku string) (oms.InventorySnapshot, error) {
	cleanSKU := strings.TrimSpace(sku)
	if cleanSKU == "" {
		return oms.InventorySnapshot{}, errors.New("sku is required")
	}

	endpoint := fmt.Sprintf(
		"%s/fba/inventory/v1/summaries?granularityType=Marketplace&marketplaceIds=%s&sellerSkus=%s",
		a.baseURL,
		url.QueryEscape(a.marketplaceID),
		url.QueryEscape(cleanSKU),
	)
	var apiResp amazonInventoryResp
	if err := a.http.doJSON(ctx, http.MethodGet, endpoint, a.headers(""), nil, &apiResp); err != nil {
		return oms.InventorySnapshot{}, err
	}
	if len(apiResp.Payload.InventorySummaries) == 0 {
		return oms.InventorySnapshot{}, fmt.Errorf("amazon returned no inventory summary for SKU %s", cleanSKU)
	}
	sum := apiResp.Payload.InventorySummaries[0]
	return oms.InventorySnapshot{
		Provider:       ProviderAmazon,
		SKU:            sum.SellerSKU,
		TotalStock:     sum.TotalQuantity,
		AvailableStock: sum.InventoryDetails.FulfillableQuantity,
		LockedStock:    sum.InventoryDetails.ReservedQuantity.TotalReservedQuantity,
		ChannelsLocked: []string{},
		Timestamp:      utcTimestamp(),
	}, nil
}

// HealthCheck probes Amazon SP-API marketplace participations.
func (a *AmazonSPAdapter) HealthCheck(ctx context.Context) error {
	endpoint := a.baseURL + "/sellers/v1/marketplaceParticipations"
	return a.http.doJSON(ctx, http.MethodGet, endpoint, a.headers(""), nil, nil)
}
