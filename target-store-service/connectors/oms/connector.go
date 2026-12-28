// Package oms defines the pluggable Order Management System (OMS) connector
// interface, provider registry, in-memory mock adapter, and partner sandbox
// adapters (Unicommerce first) for PulseGuard multi-channel inventory locks.
package oms

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

const (
	// Supported / planned OMS provider identifiers.
	ProviderMock        = "mock"
	ProviderUnicommerce = "unicommerce"
	ProviderEasyEcom    = "easyecom"
	ProviderVinculum    = "vinculum"

	// MaxWatchdogTimeout enforces GEMINI.md's hard 2000ms circuit-breaker ceiling.
	MaxWatchdogTimeout = 2000 * time.Millisecond
)

// AllowedChannels lists valid marketplace/sales channel identifiers.
var AllowedChannels = map[string]struct{}{
	"amazon":   {},
	"flipkart": {},
	"myntra":   {},
	"ondc":     {},
	"all":      {},
	"d2c":      {},
}

// ErrNotImplemented indicates a planned partner adapter has not been registered yet.
var ErrNotImplemented = errors.New("oms provider adapter not implemented")

// LockRequest describes an idempotent multi-channel safety stock lock.
type LockRequest struct {
	IdempotencyKey string   `json:"idempotency_key"`
	SKU            string   `json:"sku"`
	Units          int      `json:"units"`
	Channels       []string `json:"channels"`
	Reason         string   `json:"reason,omitempty"`
}

// Validate enforces deterministic idempotency and channel constraints.
func (r LockRequest) Validate() error {
	if strings.TrimSpace(r.IdempotencyKey) == "" {
		return errors.New("idempotency_key is required")
	}
	if strings.TrimSpace(r.SKU) == "" {
		return errors.New("sku is required")
	}
	if r.Units < 1 {
		return fmt.Errorf("units must be >= 1, got %d", r.Units)
	}
	if len(r.Channels) == 0 {
		return errors.New("at least one channel is required")
	}
	for _, ch := range r.Channels {
		norm := strings.ToLower(strings.TrimSpace(ch))
		if _, ok := AllowedChannels[norm]; !ok {
			return fmt.Errorf("unsupported channel %q", ch)
		}
	}
	return nil
}

// LockResult is returned by Connector.LockStock.
type LockResult struct {
	Provider       string   `json:"provider"`
	Status         string   `json:"status"` // "LOCKED" or "ALREADY_LOCKED"
	SKU            string   `json:"sku"`
	LockedUnits    int      `json:"locked_units"`
	AvailableUnits int      `json:"available_units"`
	ChannelsLocked []string `json:"channels_locked"`
	IdempotencyKey string   `json:"idempotency_key"`
	Timestamp      string   `json:"timestamp"`
	Message        string   `json:"message,omitempty"`
}

// UnlockRequest describes a release of previously locked safety buffer stock.
type UnlockRequest struct {
	SKU      string   `json:"sku"`
	Units    *int     `json:"units,omitempty"`
	Channels []string `json:"channels,omitempty"`
}

// UnlockResult is returned by Connector.UnlockStock.
type UnlockResult struct {
	Provider       string   `json:"provider"`
	Status         string   `json:"status"`
	SKU            string   `json:"sku"`
	ReleasedUnits  int      `json:"released_units"`
	AvailableUnits int      `json:"available_units"`
	ChannelsLocked []string `json:"channels_locked"`
	Timestamp      string   `json:"timestamp"`
	Message        string   `json:"message,omitempty"`
}

// InventorySnapshot reflects live multi-channel inventory counts for one SKU.
type InventorySnapshot struct {
	Provider       string   `json:"provider"`
	SKU            string   `json:"sku"`
	TotalStock     int      `json:"total_stock"`
	AvailableStock int      `json:"available_stock"`
	LockedStock    int      `json:"locked_stock"`
	ChannelsLocked []string `json:"channels_locked"`
	Timestamp      string   `json:"timestamp"`
}

// Connector defines the common contract implemented by all OMS & marketplace adapters.
type Connector interface {
	Name() string
	Mode() string // "mock" | "sandbox" | "production"
	LockStock(ctx context.Context, req LockRequest) (LockResult, error)
	UnlockStock(ctx context.Context, req UnlockRequest) (UnlockResult, error)
	GetInventory(ctx context.Context, sku string) (InventorySnapshot, error)
	HealthCheck(ctx context.Context) error
}

func utcNow() string {
	return time.Now().UTC().Format("2006-01-02T15:04:05.000000Z")
}
