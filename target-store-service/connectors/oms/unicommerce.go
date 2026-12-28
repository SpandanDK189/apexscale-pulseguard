package oms

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	defaultUnicommerceTimeout  = 1500 * time.Millisecond
	defaultUnicommerceFacility = "DEFAULT"
)

// UnicommerceConfig configures the Unicommerce Uniware REST API adapter.
type UnicommerceConfig struct {
	BaseURL      string
	APIToken     string
	FacilityCode string
	Mode         string // "sandbox" (default) | "production"
	Timeout      time.Duration
	HTTPClient   *http.Client
}

// UnicommerceAdapter implements Connector against Unicommerce Uniware REST APIs
// with strict <=2000ms watchdog timeout clamping, idempotency caching, and a
// single fast retry on transient 5xx responses.
type UnicommerceAdapter struct {
	baseURL      string
	apiToken     string
	facilityCode string
	mode         string
	timeout      time.Duration
	client       *http.Client

	mu               sync.Mutex
	idempotencyCache map[string]LockResult
}

// NewUnicommerceAdapter validates config and constructs a UnicommerceAdapter.
func NewUnicommerceAdapter(cfg UnicommerceConfig) (*UnicommerceAdapter, error) {
	baseURL := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if baseURL == "" {
		return nil, errors.New("unicommerce base URL is required")
	}
	apiToken := strings.TrimSpace(cfg.APIToken)
	if apiToken == "" {
		return nil, errors.New("unicommerce API token is required")
	}
	facility := strings.TrimSpace(cfg.FacilityCode)
	if facility == "" {
		facility = defaultUnicommerceFacility
	}
	mode := strings.ToLower(strings.TrimSpace(cfg.Mode))
	if mode != "production" {
		mode = "sandbox"
	}

	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = defaultUnicommerceTimeout
	}
	if timeout > MaxWatchdogTimeout {
		timeout = MaxWatchdogTimeout
	}

	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: timeout}
	}

	return &UnicommerceAdapter{
		baseURL:          baseURL,
		apiToken:         apiToken,
		facilityCode:     facility,
		mode:             mode,
		timeout:          timeout,
		client:           client,
		idempotencyCache: make(map[string]LockResult),
	}, nil
}

// Name returns the provider identifier ("unicommerce").
func (a *UnicommerceAdapter) Name() string {
	return ProviderUnicommerce
}

// Mode returns "sandbox" or "production".
func (a *UnicommerceAdapter) Mode() string {
	return a.mode
}

// Timeout returns the effective clamped request timeout.
func (a *UnicommerceAdapter) Timeout() time.Duration {
	return a.timeout
}

type unicommerceAdjustPayload struct {
	ItemSKU        string   `json:"itemSKU"`
	Quantity       int      `json:"quantity"`
	AdjustmentType string   `json:"adjustmentType"` // "HOLD" | "RELEASE"
	Channels       []string `json:"channels,omitempty"`
	IdempotencyKey string   `json:"idempotencyKey,omitempty"`
	Remarks        string   `json:"remarks,omitempty"`
}

type unicommerceAdjustResponse struct {
	Successful     bool   `json:"successful"`
	AvailableUnits *int   `json:"openSale,omitempty"`
	Message        string `json:"message,omitempty"`
}

type unicommerceSnapshotRequest struct {
	ItemTypeSKUs []string `json:"itemTypeSKUs"`
}

type unicommerceSnapshotResponse struct {
	Successful         bool `json:"successful"`
	InventorySnapshots []struct {
		ItemTypeSKU      string `json:"itemTypeSKU"`
		Inventory        int    `json:"inventory"`
		InventoryBlocked int    `json:"inventoryBlocked"`
		OpenSale         int    `json:"openSale"`
	} `json:"inventorySnapshots"`
}

func (a *UnicommerceAdapter) boundedContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	if deadline, ok := ctx.Deadline(); ok {
		if time.Until(deadline) <= a.timeout {
			return ctx, func() {}
		}
	}
	return context.WithTimeout(ctx, a.timeout)
}

func (a *UnicommerceAdapter) doJSON(
	ctx context.Context,
	method string,
	path string,
	idempotencyKey string,
	body any,
	out any,
) error {
	ctx, cancel := a.boundedContext(ctx)
	defer cancel()

	var encoded []byte
	var err error
	if body != nil {
		encoded, err = json.Marshal(body)
		if err != nil {
			return fmt.Errorf("marshal unicommerce request: %w", err)
		}
	}

	url := a.baseURL + path
	var lastErr error

	// Perform up to 2 attempts (1 fast retry on transient 5xx if context budget remains).
	for attempt := 0; attempt < 2; attempt++ {
		var reader io.Reader
		if encoded != nil {
			reader = bytes.NewReader(encoded)
		}
		req, err := http.NewRequestWithContext(ctx, method, url, reader)
		if err != nil {
			return fmt.Errorf("build unicommerce request: %w", err)
		}
		req.Header.Set("Authorization", "Bearer "+a.apiToken)
		req.Header.Set("Facility", a.facilityCode)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if idempotencyKey != "" {
			req.Header.Set("Idempotency-Key", idempotencyKey)
		}

		resp, err := a.client.Do(req)
		if err != nil {
			return fmt.Errorf("unicommerce request failed: %w", err)
		}
		respBytes, readErr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if readErr != nil {
			return fmt.Errorf("read unicommerce response: %w", readErr)
		}

		if resp.StatusCode >= 500 && resp.StatusCode <= 599 {
			lastErr = fmt.Errorf("unicommerce HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(respBytes)))
			if attempt == 0 && ctx.Err() == nil {
				continue
			}
			return lastErr
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return fmt.Errorf("unicommerce HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(respBytes)))
		}

		if out != nil && len(respBytes) > 0 {
			if err := json.Unmarshal(respBytes, out); err != nil {
				return fmt.Errorf("decode unicommerce response: %w", err)
			}
		}
		return nil
	}
	return lastErr
}

// LockStock sends an idempotent HOLD inventory adjustment to Unicommerce.
func (a *UnicommerceAdapter) LockStock(ctx context.Context, req LockRequest) (LockResult, error) {
	if err := req.Validate(); err != nil {
		return LockResult{}, err
	}

	a.mu.Lock()
	if cached, ok := a.idempotencyCache[req.IdempotencyKey]; ok {
		a.mu.Unlock()
		replay := cached
		replay.Status = "ALREADY_LOCKED"
		replay.Message = fmt.Sprintf("Idempotent replay: lock for key '%s' already synced with Unicommerce.", req.IdempotencyKey)
		return replay, nil
	}
	a.mu.Unlock()

	payload := unicommerceAdjustPayload{
		ItemSKU:        req.SKU,
		Quantity:       req.Units,
		AdjustmentType: "HOLD",
		Channels:       req.Channels,
		IdempotencyKey: req.IdempotencyKey,
		Remarks:        req.Reason,
	}

	var apiResp unicommerceAdjustResponse
	if err := a.doJSON(ctx, http.MethodPost, "/services/rest/v1/inventory/adjust", req.IdempotencyKey, payload, &apiResp); err != nil {
		return LockResult{}, err
	}

	avail := 0
	if apiResp.AvailableUnits != nil {
		avail = *apiResp.AvailableUnits
	}
	res := LockResult{
		Provider:       ProviderUnicommerce,
		Status:         "LOCKED",
		SKU:            req.SKU,
		LockedUnits:    req.Units,
		AvailableUnits: avail,
		ChannelsLocked: append([]string(nil), req.Channels...),
		IdempotencyKey: req.IdempotencyKey,
		Timestamp:      utcNow(),
		Message:        apiResp.Message,
	}

	a.mu.Lock()
	a.idempotencyCache[req.IdempotencyKey] = res
	a.mu.Unlock()
	return res, nil
}

// UnlockStock sends a RELEASE inventory adjustment to Unicommerce.
func (a *UnicommerceAdapter) UnlockStock(ctx context.Context, req UnlockRequest) (UnlockResult, error) {
	sku := strings.TrimSpace(req.SKU)
	if sku == "" {
		sku = defaultMockSKU
	}
	qty := 0
	if req.Units != nil && *req.Units > 0 {
		qty = *req.Units
	}

	payload := unicommerceAdjustPayload{
		ItemSKU:        sku,
		Quantity:       qty,
		AdjustmentType: "RELEASE",
		Channels:       req.Channels,
		Remarks:        "PulseGuard safety stock release",
	}

	var apiResp unicommerceAdjustResponse
	if err := a.doJSON(ctx, http.MethodPost, "/services/rest/v1/inventory/adjust", "", payload, &apiResp); err != nil {
		return UnlockResult{}, err
	}

	avail := 0
	if apiResp.AvailableUnits != nil {
		avail = *apiResp.AvailableUnits
	}
	return UnlockResult{
		Provider:       ProviderUnicommerce,
		Status:         "UNLOCKED",
		SKU:            sku,
		ReleasedUnits:  qty,
		AvailableUnits: avail,
		ChannelsLocked: []string{},
		Timestamp:      utcNow(),
		Message:        apiResp.Message,
	}, nil
}

// GetInventory fetches the live inventory snapshot from Unicommerce Uniware.
func (a *UnicommerceAdapter) GetInventory(ctx context.Context, sku string) (InventorySnapshot, error) {
	cleanSKU := strings.TrimSpace(sku)
	if cleanSKU == "" {
		return InventorySnapshot{}, errors.New("sku is required")
	}

	payload := unicommerceSnapshotRequest{ItemTypeSKUs: []string{cleanSKU}}
	var apiResp unicommerceSnapshotResponse
	if err := a.doJSON(ctx, http.MethodPost, "/services/rest/v1/inventory/inventorySnapshot/get", "", payload, &apiResp); err != nil {
		return InventorySnapshot{}, err
	}
	if len(apiResp.InventorySnapshots) == 0 {
		return InventorySnapshot{}, fmt.Errorf("unicommerce returned no inventory snapshot for SKU %s", cleanSKU)
	}

	snap := apiResp.InventorySnapshots[0]
	return InventorySnapshot{
		Provider:       ProviderUnicommerce,
		SKU:            snap.ItemTypeSKU,
		TotalStock:     snap.Inventory,
		AvailableStock: snap.OpenSale,
		LockedStock:    snap.InventoryBlocked,
		ChannelsLocked: []string{},
		Timestamp:      utcNow(),
	}, nil
}

// HealthCheck verifies Unicommerce API reachability and authorization.
func (a *UnicommerceAdapter) HealthCheck(ctx context.Context) error {
	return a.doJSON(ctx, http.MethodGet, "/services/rest/v1/health", "", nil, nil)
}
