package marketplace

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/SpandanDK189/pulseguard/target-store-service/connectors/oms"
)

const (
	defaultONDCGatewayURL = "https://staging.gateway.proteantech.in"
	defaultONDCDomain     = "ONDC:RET10"
)

// ONDCConfig configures the ONDC Beckn v1.2 adapter.
type ONDCConfig struct {
	GatewayURL   string
	SubscriberID string
	BppID        string
	AuthHeader   string
	Domain       string
	Mode         string
	Timeout      time.Duration
	HTTPClient   *http.Client
}

// ONDCAdapter implements oms.Connector using ONDC Beckn v1.2 protocol envelopes.
type ONDCAdapter struct {
	gatewayURL   string
	subscriberID string
	bppID        string
	authHeader   string
	domain       string
	mode         string
	timeout      time.Duration
	http         httpHelper

	mu               sync.Mutex
	idempotencyCache map[string]oms.LockResult
}

// NewONDCAdapter validates config and constructs an ONDCAdapter.
func NewONDCAdapter(cfg ONDCConfig) (*ONDCAdapter, error) {
	gw := strings.TrimRight(strings.TrimSpace(cfg.GatewayURL), "/")
	if gw == "" {
		gw = defaultONDCGatewayURL
	}
	subID := strings.TrimSpace(cfg.SubscriberID)
	if subID == "" {
		return nil, errors.New("ONDC subscriber ID is required")
	}
	bppID := strings.TrimSpace(cfg.BppID)
	if bppID == "" {
		return nil, errors.New("ONDC BPP ID is required")
	}
	auth := strings.TrimSpace(cfg.AuthHeader)
	if auth == "" {
		return nil, errors.New("ONDC authorization header is required")
	}
	domain := strings.TrimSpace(cfg.Domain)
	if domain == "" {
		domain = defaultONDCDomain
	}
	timeout := normalizeTimeout(cfg.Timeout)
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: timeout}
	}

	return &ONDCAdapter{
		gatewayURL:   gw,
		subscriberID: subID,
		bppID:        bppID,
		authHeader:   auth,
		domain:       domain,
		mode:         normalizeMode(cfg.Mode),
		timeout:      timeout,
		http: httpHelper{
			provider: ProviderONDC,
			client:   client,
			timeout:  timeout,
		},
		idempotencyCache: make(map[string]oms.LockResult),
	}, nil
}

// Name returns "ondc".
func (o *ONDCAdapter) Name() string { return ProviderONDC }

// Mode returns "sandbox" or "production".
func (o *ONDCAdapter) Mode() string { return o.mode }

// Timeout returns the clamped request timeout (<=2000ms).
func (o *ONDCAdapter) Timeout() time.Duration { return o.timeout }

func (o *ONDCAdapter) headers(idempotencyKey string) map[string]string {
	h := map[string]string{
		"Authorization": o.authHeader,
	}
	if idempotencyKey != "" {
		h["Idempotency-Key"] = idempotencyKey
	}
	return h
}

type becknContext struct {
	Domain        string `json:"domain"`
	Action        string `json:"action"`
	CoreVersion   string `json:"core_version"`
	BapID         string `json:"bap_id"`
	BppID         string `json:"bpp_id"`
	TransactionID string `json:"transaction_id"`
	MessageID     string `json:"message_id"`
	Timestamp     string `json:"timestamp"`
}

type becknUpdateEnvelope struct {
	Context becknContext `json:"context"`
	Message struct {
		UpdateTarget string `json:"update_target"`
		Order        struct {
			Items []struct {
				ID       string `json:"id"`
				Quantity struct {
					Count int `json:"count"`
				} `json:"quantity"`
				Tags []map[string]string `json:"tags,omitempty"`
			} `json:"items"`
		} `json:"order"`
	} `json:"message"`
}

type becknAckResponse struct {
	Message struct {
		Ack struct {
			Status string `json:"status"`
		} `json:"ack"`
	} `json:"message"`
}

type becknStatusResponse struct {
	Message struct {
		Order struct {
			Items []struct {
				ID       string `json:"id"`
				Quantity struct {
					Available struct {
						Count int `json:"count"`
					} `json:"available"`
					Maximum struct {
						Count int `json:"count"`
					} `json:"maximum"`
					Reserved struct {
						Count int `json:"count"`
					} `json:"reserved"`
				} `json:"quantity"`
			} `json:"items"`
		} `json:"order"`
	} `json:"message"`
}

func (o *ONDCAdapter) buildUpdateEnvelope(actionType, messageID, sku string, qty int, reason string) becknUpdateEnvelope {
	var env becknUpdateEnvelope
	env.Context = becknContext{
		Domain:        o.domain,
		Action:        "on_update",
		CoreVersion:   "1.2.0",
		BapID:         o.subscriberID,
		BppID:         o.bppID,
		TransactionID: messageID,
		MessageID:     messageID,
		Timestamp:     utcTimestamp(),
	}
	env.Message.UpdateTarget = "item"
	env.Message.Order.Items = []struct {
		ID       string `json:"id"`
		Quantity struct {
			Count int `json:"count"`
		} `json:"quantity"`
		Tags []map[string]string `json:"tags,omitempty"`
	}{
		{
			ID: sku,
			Quantity: struct {
				Count int `json:"count"`
			}{Count: qty},
			Tags: []map[string]string{
				{"code": "pulseguard_lock", "action": actionType, "reason": reason},
			},
		},
	}
	return env
}

// LockStock sends an idempotent Beckn v1.2 /on_update inventory hold.
func (o *ONDCAdapter) LockStock(ctx context.Context, req oms.LockRequest) (oms.LockResult, error) {
	if err := req.Validate(); err != nil {
		return oms.LockResult{}, err
	}

	o.mu.Lock()
	if cached, ok := o.idempotencyCache[req.IdempotencyKey]; ok {
		o.mu.Unlock()
		replay := cached
		replay.Status = "ALREADY_LOCKED"
		replay.Message = fmt.Sprintf("Idempotent replay: ONDC lock for key '%s' already synced.", req.IdempotencyKey)
		return replay, nil
	}
	o.mu.Unlock()

	env := o.buildUpdateEnvelope("HOLD", req.IdempotencyKey, req.SKU, req.Units, req.Reason)
	var apiResp becknAckResponse
	if err := o.http.doJSON(ctx, http.MethodPost, o.gatewayURL+"/on_update", o.headers(req.IdempotencyKey), env, &apiResp); err != nil {
		return oms.LockResult{}, err
	}

	res := oms.LockResult{
		Provider:       ProviderONDC,
		Status:         "LOCKED",
		SKU:            req.SKU,
		LockedUnits:    req.Units,
		ChannelsLocked: []string{ProviderONDC},
		IdempotencyKey: req.IdempotencyKey,
		Timestamp:      utcTimestamp(),
		Message:        fmt.Sprintf("ONDC Beckn /on_update ACK: %s", apiResp.Message.Ack.Status),
	}

	o.mu.Lock()
	o.idempotencyCache[req.IdempotencyKey] = res
	o.mu.Unlock()
	return res, nil
}

// UnlockStock sends a Beckn v1.2 /on_update releasing held stock.
func (o *ONDCAdapter) UnlockStock(ctx context.Context, req oms.UnlockRequest) (oms.UnlockResult, error) {
	sku := strings.TrimSpace(req.SKU)
	if sku == "" {
		sku = "PROD-FLASH-001"
	}
	qty := 0
	if req.Units != nil && *req.Units > 0 {
		qty = *req.Units
	}

	msgID := "unlock-" + sku
	env := o.buildUpdateEnvelope("RELEASE", msgID, sku, qty, "PulseGuard hold released")
	if err := o.http.doJSON(ctx, http.MethodPost, o.gatewayURL+"/on_update", o.headers(""), env, nil); err != nil {
		return oms.UnlockResult{}, err
	}

	return oms.UnlockResult{
		Provider:       ProviderONDC,
		Status:         "UNLOCKED",
		SKU:            sku,
		ReleasedUnits:  qty,
		ChannelsLocked: []string{},
		Timestamp:      utcTimestamp(),
		Message:        "ONDC Beckn /on_update hold released.",
	}, nil
}

// GetInventory fetches Beckn item stock quantities via POST /status.
func (o *ONDCAdapter) GetInventory(ctx context.Context, sku string) (oms.InventorySnapshot, error) {
	cleanSKU := strings.TrimSpace(sku)
	if cleanSKU == "" {
		return oms.InventorySnapshot{}, errors.New("sku is required")
	}

	body := map[string]any{
		"context": becknContext{
			Domain:        o.domain,
			Action:        "status",
			CoreVersion:   "1.2.0",
			BapID:         o.subscriberID,
			BppID:         o.bppID,
			TransactionID: "status-" + cleanSKU,
			MessageID:     "status-" + cleanSKU,
			Timestamp:     utcTimestamp(),
		},
		"message": map[string]any{"order_id": cleanSKU},
	}

	var apiResp becknStatusResponse
	if err := o.http.doJSON(ctx, http.MethodPost, o.gatewayURL+"/status", o.headers(""), body, &apiResp); err != nil {
		return oms.InventorySnapshot{}, err
	}
	if len(apiResp.Message.Order.Items) == 0 {
		return oms.InventorySnapshot{}, fmt.Errorf("ONDC returned no inventory item for SKU %s", cleanSKU)
	}
	item := apiResp.Message.Order.Items[0]
	return oms.InventorySnapshot{
		Provider:       ProviderONDC,
		SKU:            item.ID,
		TotalStock:     item.Quantity.Maximum.Count,
		AvailableStock: item.Quantity.Available.Count,
		LockedStock:    item.Quantity.Reserved.Count,
		ChannelsLocked: []string{},
		Timestamp:      utcTimestamp(),
	}, nil
}

// HealthCheck probes the ONDC gateway /health endpoint.
func (o *ONDCAdapter) HealthCheck(ctx context.Context) error {
	return o.http.doJSON(ctx, http.MethodGet, o.gatewayURL+"/health", o.headers(""), nil, nil)
}
