// Package models defines all JSON request/response structs for the PulseGuard
// Target Store Service, matching the FastAPI/Pydantic contracts, GEMINI.md,
// and .agents/skills/telemetry-inventory-guard/SKILL.md.
package models

import (
	"errors"
	"fmt"
)

const (
	// DefaultSKU is the canonical flash-sale SKU.
	DefaultSKU = "PROD-FLASH-001"
	// LegacySKU is the legacy alias accepted for backwards compatibility.
	LegacySKU = "apex-phone-1"
)

// Product represents a flash-sale catalog item.
type Product struct {
	ID             string  `json:"id"`
	SKU            string  `json:"sku"`
	Name           string  `json:"name"`
	Price          float64 `json:"price"`
	Description    string  `json:"description"`
	TotalStock     int     `json:"total_stock"`
	AvailableStock int     `json:"available_stock"`
	LockedStock    int     `json:"locked_stock"`
	SoldStock      int     `json:"sold_stock"`
}

// CheckoutRequest represents a customer checkout attempt.
type CheckoutRequest struct {
	SKU        string `json:"sku"`
	ProductID  string `json:"product_id"`
	Quantity   *int   `json:"quantity"`
	Channel    string `json:"channel"`
	CustomerID string `json:"customer_id"`
}

// NormalizeAndValidate applies defaults, unifies sku/product_id, and validates quantity.
func (r *CheckoutRequest) NormalizeAndValidate() (int, error) {
	sku := r.SKU
	if sku == "" {
		sku = r.ProductID
	}
	if sku == "" {
		sku = DefaultSKU
	}
	r.SKU = sku
	r.ProductID = sku

	qty := 1
	if r.Quantity != nil {
		qty = *r.Quantity
	}
	if qty < 1 || qty > 5 {
		return 0, fmt.Errorf("quantity must be between 1 and 5, got %d", qty)
	}

	if r.Channel == "" {
		r.Channel = "d2c"
	}
	if r.CustomerID == "" {
		r.CustomerID = "cust-anon"
	}
	return qty, nil
}

// CheckoutResponse is returned on a successful checkout.
type CheckoutResponse struct {
	Success            bool    `json:"success"`
	OrderID            string  `json:"order_id,omitempty"`
	SKU                string  `json:"sku"`
	ProductID          string  `json:"product_id"`
	Quantity           int     `json:"quantity"`
	Channel            string  `json:"channel"`
	RemainingAvailable int     `json:"remaining_available_stock"`
	LatencyMs          float64 `json:"latency_ms"`
	InstanceID         string  `json:"instance_id"`
	Message            string  `json:"message"`
}

// InventoryLockRequest is sent by PulseGuard agent / MCP skills to lock safety buffer stock.
type InventoryLockRequest struct {
	IdempotencyKey       string   `json:"idempotency_key,omitempty"`
	SKU                  string   `json:"sku,omitempty"`
	ProductID            string   `json:"product_id,omitempty"`
	SafetyStockLockUnits *int     `json:"safety_stock_lock_units,omitempty"`
	LockQuantity         *int     `json:"lock_quantity,omitempty"`
	Channels             []string `json:"channels,omitempty"`
	Channel              string   `json:"channel,omitempty"`
	Reason               string   `json:"reason,omitempty"`
	Timestamp            string   `json:"timestamp,omitempty"`
}

// NormalizeAndValidate applies defaults, unifies aliases, and validates lock units.
func (r *InventoryLockRequest) NormalizeAndValidate(fallbackUUID string) (int, error) {
	sku := r.SKU
	if sku == "" {
		sku = r.ProductID
	}
	if sku == "" {
		sku = DefaultSKU
	}
	r.SKU = sku
	r.ProductID = sku

	units := 20
	if r.SafetyStockLockUnits != nil {
		units = *r.SafetyStockLockUnits
	} else if r.LockQuantity != nil {
		units = *r.LockQuantity
	}
	if units < 1 {
		return 0, fmt.Errorf("lock units must be >= 1, got %d", units)
	}
	r.SafetyStockLockUnits = &units
	r.LockQuantity = &units

	if len(r.Channels) == 0 {
		if r.Channel != "" {
			r.Channels = []string{r.Channel}
		} else {
			r.Channels = []string{"amazon", "flipkart"}
		}
	}

	if r.IdempotencyKey == "" {
		r.IdempotencyKey = fallbackUUID
	}
	if r.Reason == "" {
		r.Reason = "PulseGuard proactive surge guardrail engaged"
	}
	return units, nil
}

// InventoryLockResponse matches the telemetry-inventory-guard SKILL.md response schema.
type InventoryLockResponse struct {
	Status           string   `json:"status"`
	SKU              string   `json:"sku"`
	LockedUnits      int      `json:"locked_units"`
	AvailableUnits   int      `json:"available_units"`
	ChannelsLocked   []string `json:"channels_locked"`
	LockTimestamp    string   `json:"lock_timestamp"`
	IdempotencyKey   string   `json:"idempotency_key"`
	TotalLockedStock int      `json:"total_locked_stock"`
	Message          string   `json:"message,omitempty"`
	OMSProvider      string   `json:"oms_provider,omitempty"`
	OMSSyncStatus    string   `json:"oms_sync_status,omitempty"`
}

// OMSStatusResponse is returned by GET /api/oms/status.
type OMSStatusResponse struct {
	Provider           string   `json:"provider"`
	Mode               string   `json:"mode"`
	Healthy            bool     `json:"healthy"`
	Error              string   `json:"error,omitempty"`
	SupportedProviders []string `json:"supported_providers"`
	Timestamp          string   `json:"timestamp"`
}

// InventoryUnlockRequest releases locked stock back to the available pool.
type InventoryUnlockRequest struct {
	IdempotencyKey string   `json:"idempotency_key,omitempty"`
	SKU            string   `json:"sku,omitempty"`
	UnlockUnits    *int     `json:"unlock_units,omitempty"`
	Channels       []string `json:"channels,omitempty"`
}

// InventoryUnlockResponse is returned when stock is unlocked.
type InventoryUnlockResponse struct {
	Status           string   `json:"status"`
	SKU              string   `json:"sku"`
	ReleasedUnits    int      `json:"released_units"`
	TotalLockedStock int      `json:"total_locked_stock"`
	AvailableUnits   int      `json:"available_units"`
	ChannelsLocked   []string `json:"channels_locked"`
	Message          string   `json:"message"`
}

// InventoryStatus represents the full live inventory telemetry snapshot.
type InventoryStatus struct {
	SKU                     string   `json:"sku"`
	ProductID               string   `json:"product_id"`
	Name                    string   `json:"name"`
	TotalStock              int      `json:"total_stock"`
	AvailableStock          int      `json:"available_stock"`
	LockedStock             int      `json:"locked_stock"`
	SoldStock               int      `json:"sold_stock"`
	OversellAttempts        int      `json:"oversell_attempts"`
	TotalCheckoutsAttempted int      `json:"total_checkouts_attempted"`
	SuccessfulCheckouts     int      `json:"successful_checkouts"`
	FailedCheckouts503      int      `json:"failed_checkouts_503"`
	ActiveConcurrency       int      `json:"active_concurrency"`
	MaxConcurrencyLimit     int      `json:"max_concurrency_limit"`
	ChannelsLocked          []string `json:"channels_locked"`
	ProcessingDelayMs       int      `json:"processing_delay_ms"`
	InstanceID              string   `json:"instance_id"`
	Timestamp               string   `json:"timestamp"`
}

// ConfigUpdateRequest dynamically updates artificial latency and concurrency cap.
type ConfigUpdateRequest struct {
	DelayMs        *int `json:"delay_ms,omitempty"`
	MaxConcurrency *int `json:"max_concurrency,omitempty"`
}

// Validate enforces the same bounds as the Python Pydantic model.
func (r *ConfigUpdateRequest) Validate() error {
	if r.DelayMs != nil && (*r.DelayMs < 0 || *r.DelayMs > 5000) {
		return fmt.Errorf("delay_ms must be between 0 and 5000, got %d", *r.DelayMs)
	}
	if r.MaxConcurrency != nil && (*r.MaxConcurrency < 1 || *r.MaxConcurrency > 100) {
		return fmt.Errorf("max_concurrency must be between 1 and 100, got %d", *r.MaxConcurrency)
	}
	return nil
}

// ScaleRequest is sent by PulseGuard agent to adjust allocated instances & concurrency.
type ScaleRequest struct {
	MinInstances            *int `json:"min_instances,omitempty"`
	RecommendedMinInstances *int `json:"recommended_min_instances,omitempty"`
}

// TargetInstances resolves the requested instance count (defaulting to 1).
func (r *ScaleRequest) TargetInstances() int {
	if r.MinInstances != nil {
		return *r.MinInstances
	}
	if r.RecommendedMinInstances != nil {
		return *r.RecommendedMinInstances
	}
	return 1
}

// ScaleResponse is returned by POST /api/scale.
type ScaleResponse struct {
	Status             string `json:"status"`
	AllocatedInstances int    `json:"allocated_instances"`
	MaxConcurrency     int    `json:"max_concurrency"`
	Timestamp          string `json:"timestamp"`
}

// HealthResponse is returned by GET /health.
type HealthResponse struct {
	Status              string `json:"status"`
	InstanceID          string `json:"instance_id"`
	ActiveConcurrency   int    `json:"active_concurrency"`
	MaxConcurrencyLimit int    `json:"max_concurrency_limit"`
	Timestamp           string `json:"timestamp"`
}

// TelemetryEvent matches telemetry-interceptor/interceptor/types.go for POST /telemetry/record.
type TelemetryEvent struct {
	Endpoint        string  `json:"endpoint"`
	HTTPMethod      string  `json:"http_method"`
	StatusCode      int     `json:"status_code"`
	LatencyMs       float64 `json:"latency_ms"`
	QueueDepth      int     `json:"queue_depth"`
	ActiveInstances int     `json:"active_instances"`
	Channel         string  `json:"channel"`
}

// ErrorEnvelope mirrors FastAPI's {"detail": ...} error format.
type ErrorEnvelope struct {
	Detail any `json:"detail"`
}

// ErrorDetail holds structured checkout error fields matching app/main.py.
type ErrorDetail struct {
	Error             string `json:"error"`
	Reason            string `json:"reason,omitempty"`
	ActiveConcurrency int    `json:"active_concurrency,omitempty"`
	MaxConcurrency    int    `json:"max_concurrency,omitempty"`
	InstanceID        string `json:"instance_id,omitempty"`
	Channel           string `json:"channel,omitempty"`
	SKU               string `json:"sku,omitempty"`
	Requested         int    `json:"requested,omitempty"`
	Available         int    `json:"available,omitempty"`
	OversellPrevented bool   `json:"oversell_prevented,omitempty"`
}

// ErrInvalidBody is returned when JSON decoding fails on an unexpected body.
var ErrInvalidBody = errors.New("invalid JSON request body")
