package oms

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
)

const defaultMockSKU = "PROD-FLASH-001"
const defaultMockInitialStock = 500

type skuState struct {
	totalStock     int
	availableStock int
	lockedStock    int
	lockedChannels map[string]struct{}
}

// MockAdapter is a thread-safe in-memory OMS connector used for local dev and tests.
type MockAdapter struct {
	mu              sync.Mutex
	stock           map[string]*skuState
	idempotentLocks map[string]LockResult
}

// NewMockAdapter creates a MockAdapter pre-seeded with PROD-FLASH-001 (500 units).
func NewMockAdapter() *MockAdapter {
	return &MockAdapter{
		stock: map[string]*skuState{
			defaultMockSKU: {
				totalStock:     defaultMockInitialStock,
				availableStock: defaultMockInitialStock,
				lockedStock:    0,
				lockedChannels: make(map[string]struct{}),
			},
		},
		idempotentLocks: make(map[string]LockResult),
	}
}

// Name returns the provider identifier ("mock").
func (m *MockAdapter) Name() string {
	return ProviderMock
}

// Mode returns the adapter operating mode ("mock").
func (m *MockAdapter) Mode() string {
	return "mock"
}

func (m *MockAdapter) ensureSKU(sku string) *skuState {
	st, ok := m.stock[sku]
	if !ok {
		st = &skuState{
			totalStock:     defaultMockInitialStock,
			availableStock: defaultMockInitialStock,
			lockedStock:    0,
			lockedChannels: make(map[string]struct{}),
		}
		m.stock[sku] = st
	}
	return st
}

func sortedChannels(set map[string]struct{}) []string {
	out := make([]string, 0, len(set))
	for ch := range set {
		out = append(out, ch)
	}
	sort.Strings(out)
	return out
}

// LockStock idempotently holds safety stock for the requested SKU and channels.
func (m *MockAdapter) LockStock(_ context.Context, req LockRequest) (LockResult, error) {
	if err := req.Validate(); err != nil {
		return LockResult{}, err
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	st := m.ensureSKU(req.SKU)

	if cached, ok := m.idempotentLocks[req.IdempotencyKey]; ok {
		replay := cached
		replay.Status = "ALREADY_LOCKED"
		replay.AvailableUnits = st.availableStock
		replay.ChannelsLocked = sortedChannels(st.lockedChannels)
		replay.Message = fmt.Sprintf("Idempotent replay: lock for key '%s' already recorded.", req.IdempotencyKey)
		return replay, nil
	}

	actualLock := req.Units
	if actualLock > st.availableStock {
		actualLock = st.availableStock
	}
	st.availableStock -= actualLock
	st.lockedStock += actualLock
	for _, ch := range req.Channels {
		st.lockedChannels[strings.ToLower(strings.TrimSpace(ch))] = struct{}{}
	}

	res := LockResult{
		Provider:       ProviderMock,
		Status:         "LOCKED",
		SKU:            req.SKU,
		LockedUnits:    actualLock,
		AvailableUnits: st.availableStock,
		ChannelsLocked: sortedChannels(st.lockedChannels),
		IdempotencyKey: req.IdempotencyKey,
		Timestamp:      utcNow(),
		Message:        fmt.Sprintf("Locked %d units in mock OMS.", actualLock),
	}
	m.idempotentLocks[req.IdempotencyKey] = res
	return res, nil
}

// UnlockStock releases held stock back into the available pool.
func (m *MockAdapter) UnlockStock(_ context.Context, req UnlockRequest) (UnlockResult, error) {
	sku := strings.TrimSpace(req.SKU)
	if sku == "" {
		sku = defaultMockSKU
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	st := m.ensureSKU(sku)
	releaseQty := st.lockedStock
	if req.Units != nil {
		if *req.Units < 0 {
			releaseQty = 0
		} else if *req.Units < st.lockedStock {
			releaseQty = *req.Units
		}
	}
	st.lockedStock -= releaseQty
	st.availableStock += releaseQty

	if len(req.Channels) > 0 {
		for _, ch := range req.Channels {
			delete(st.lockedChannels, strings.ToLower(strings.TrimSpace(ch)))
		}
	} else {
		st.lockedChannels = make(map[string]struct{})
	}

	return UnlockResult{
		Provider:       ProviderMock,
		Status:         "UNLOCKED",
		SKU:            sku,
		ReleasedUnits:  releaseQty,
		AvailableUnits: st.availableStock,
		ChannelsLocked: sortedChannels(st.lockedChannels),
		Timestamp:      utcNow(),
		Message:        fmt.Sprintf("Released %d units in mock OMS.", releaseQty),
	}, nil
}

// GetInventory returns the current in-memory inventory snapshot for the SKU.
func (m *MockAdapter) GetInventory(_ context.Context, sku string) (InventorySnapshot, error) {
	cleanSKU := strings.TrimSpace(sku)
	if cleanSKU == "" {
		return InventorySnapshot{}, errors.New("sku is required")
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	st := m.ensureSKU(cleanSKU)
	return InventorySnapshot{
		Provider:       ProviderMock,
		SKU:            cleanSKU,
		TotalStock:     st.totalStock,
		AvailableStock: st.availableStock,
		LockedStock:    st.lockedStock,
		ChannelsLocked: sortedChannels(st.lockedChannels),
		Timestamp:      utcNow(),
	}, nil
}

// HealthCheck always succeeds for the local in-memory mock adapter.
func (m *MockAdapter) HealthCheck(_ context.Context) error {
	return nil
}
