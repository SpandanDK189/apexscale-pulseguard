// Package store implements the thread-safe in-memory inventory state machine,
// concurrency limiter, and idempotent stock locking for Target Store Service.
package store

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"math"
	"net/http"
	"os"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/SpandanDK189/pulseguard/target-store-service/models"
)

const (
	// MinScaledInstances is the deterministic lower clamp from GEMINI.md.
	MinScaledInstances = 1
	// MaxScaledInstances is the deterministic upper clamp from GEMINI.md.
	MaxScaledInstances = 15
	// ConcurrencyPerInstance is the per-container concurrency cap used when scaling.
	ConcurrencyPerInstance = 10
	// QueueAcquireTimeout caps how long a checkout waits for a concurrency slot.
	QueueAcquireTimeout = 80 * time.Millisecond
)

// NewUUIDv4 generates a random RFC 4122 version 4 UUID string using crypto/rand.
func NewUUIDv4() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		// Fallback to timestamp-derived bytes only if CSPRNG fails unexpectedly.
		now := time.Now().UnixNano()
		for i := 0; i < 8; i++ {
			b[i] = byte(now >> (i * 8))
		}
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
		b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// ShortHex returns a lowercase hex string of length 2*nBytes.
func ShortHex(nBytes int) string {
	b := make([]byte, nBytes)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func utcTimestamp() string {
	return time.Now().UTC().Format("2006-01-02T15:04:05.000000Z")
}

// InventoryStore holds all mutable inventory, concurrency, and scaling state.
type InventoryStore struct {
	mu sync.Mutex

	instanceID         string
	processingDelayMs  int
	maxConcurrency     int
	allocatedInstances int
	sem                chan struct{}

	activeRequests atomic.Int32

	sku          string
	productID    string
	productName  string
	productPrice float64
	productDesc  string

	defaultTotalStock int

	totalStock              int
	availableStock          int
	lockedStock             int
	soldStock               int
	oversellAttempts        int
	totalCheckoutsAttempted int
	successfulCheckouts     int
	failedCheckouts503      int

	channelLocks    map[string]int
	lockedChannels  map[string]struct{}
	idempotentLocks map[string]models.InventoryLockResponse
}

// New initializes an InventoryStore using environment variable overrides.
func New() *InventoryStore {
	instanceID := os.Getenv("HOSTNAME")
	if instanceID == "" {
		instanceID = "inst-" + ShortHex(3)
	}

	delayMs := 200
	if raw, ok := os.LookupEnv("CHECKOUT_DELAY_MS"); ok {
		if parsed, err := strconv.Atoi(raw); err == nil && parsed >= 0 {
			delayMs = parsed
		}
	}

	maxConc := 10
	if raw, ok := os.LookupEnv("MAX_CONCURRENCY"); ok {
		if parsed, err := strconv.Atoi(raw); err == nil && parsed >= 1 {
			maxConc = parsed
		}
	}

	initialStock := 500
	if raw, ok := os.LookupEnv("INITIAL_STOCK"); ok {
		if parsed, err := strconv.Atoi(raw); err == nil && parsed >= 0 {
			initialStock = parsed
		}
	}

	s := &InventoryStore{
		instanceID:        instanceID,
		processingDelayMs: delayMs,
		maxConcurrency:    maxConc,
		sku:               models.DefaultSKU,
		productID:         models.DefaultSKU,
		productName:       "ApexPhone 15 Pro (Titanium Black)",
		productPrice:      79999.0,
		productDesc:       "Flagship device featured in Great Indian Festival Flash Sale.",
		defaultTotalStock: initialStock,
	}
	s.Reset()
	return s
}

// Reset clears all inventory counters, locks, and scaling allocation to defaults.
func (s *InventoryStore) Reset() {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.totalStock = s.defaultTotalStock
	s.availableStock = s.defaultTotalStock
	s.lockedStock = 0
	s.soldStock = 0
	s.oversellAttempts = 0
	s.totalCheckoutsAttempted = 0
	s.successfulCheckouts = 0
	s.failedCheckouts503 = 0
	s.allocatedInstances = 1
	s.channelLocks = make(map[string]int)
	s.lockedChannels = make(map[string]struct{})
	s.idempotentLocks = make(map[string]models.InventoryLockResponse)
	s.sem = make(chan struct{}, s.maxConcurrency)
}

// InstanceID returns the store instance identifier.
func (s *InventoryStore) InstanceID() string {
	return s.instanceID
}

// ProcessingDelayMs returns the current artificial checkout delay in ms.
func (s *InventoryStore) ProcessingDelayMs() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.processingDelayMs
}

// MaxConcurrency returns the current concurrency cap.
func (s *InventoryStore) MaxConcurrency() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.maxConcurrency
}

// TelemetrySnapshot returns a consistent snapshot for headers and telemetry dispatch.
func (s *InventoryStore) TelemetrySnapshot() (instanceID string, active int, maxConc int, allocated int) {
	s.mu.Lock()
	maxConc = s.maxConcurrency
	allocated = s.allocatedInstances
	instanceID = s.instanceID
	s.mu.Unlock()
	active = int(s.activeRequests.Load())
	return instanceID, active, maxConc, allocated
}

// Health returns the health check response payload.
func (s *InventoryStore) Health() models.HealthResponse {
	instanceID, active, maxConc, _ := s.TelemetrySnapshot()
	return models.HealthResponse{
		Status:              "healthy",
		InstanceID:          instanceID,
		ActiveConcurrency:   active,
		MaxConcurrencyLimit: maxConc,
		Timestamp:           utcTimestamp(),
	}
}

// Product returns the catalog item with live stock counts.
func (s *InventoryStore) Product() models.Product {
	s.mu.Lock()
	defer s.mu.Unlock()
	return models.Product{
		ID:             s.productID,
		SKU:            s.sku,
		Name:           s.productName,
		Price:          s.productPrice,
		Description:    s.productDesc,
		TotalStock:     s.totalStock,
		AvailableStock: s.availableStock,
		LockedStock:    s.lockedStock,
		SoldStock:      s.soldStock,
	}
}

// Status returns the full inventory and concurrency telemetry snapshot.
func (s *InventoryStore) Status() models.InventoryStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	return models.InventoryStatus{
		SKU:                     s.sku,
		ProductID:               s.productID,
		Name:                    s.productName,
		TotalStock:              s.totalStock,
		AvailableStock:          s.availableStock,
		LockedStock:             s.lockedStock,
		SoldStock:               s.soldStock,
		OversellAttempts:        s.oversellAttempts,
		TotalCheckoutsAttempted: s.totalCheckoutsAttempted,
		SuccessfulCheckouts:     s.successfulCheckouts,
		FailedCheckouts503:      s.failedCheckouts503,
		ActiveConcurrency:       int(s.activeRequests.Load()),
		MaxConcurrencyLimit:     s.maxConcurrency,
		ChannelsLocked:          s.sortedLockedChannelsLocked(),
		ProcessingDelayMs:       s.processingDelayMs,
		InstanceID:              s.instanceID,
		Timestamp:               utcTimestamp(),
	}
}

func (s *InventoryStore) sortedLockedChannelsLocked() []string {
	channels := make([]string, 0, len(s.lockedChannels))
	for ch := range s.lockedChannels {
		channels = append(channels, ch)
	}
	sort.Strings(channels)
	return channels
}

// Checkout executes a flash-sale checkout enforcing concurrency caps, simulated delay,
// channel locks, and stock deduction. It returns (response, httpStatus, errorDetail).
// On success httpStatus == http.StatusOK and errorDetail == nil.
func (s *InventoryStore) Checkout(req models.CheckoutRequest, qty int) (models.CheckoutResponse, int, any) {
	start := time.Now()

	// Snapshot semaphore & config under lock so concurrent Scale/UpdateConfig swaps
	// never cause a deadlock or mismatched channel release.
	s.mu.Lock()
	s.totalCheckoutsAttempted++
	sem := s.sem
	maxConc := s.maxConcurrency
	delayMs := s.processingDelayMs
	instanceID := s.instanceID
	s.mu.Unlock()

	if active := int(s.activeRequests.Load()); active >= maxConc {
		s.mu.Lock()
		s.failedCheckouts503++
		s.mu.Unlock()
		return models.CheckoutResponse{}, http.StatusServiceUnavailable, models.ErrorDetail{
			Error:             "Service Unavailable: Container concurrency limit reached.",
			Reason:            "Instance capacity saturated (Reactive scaling lag window)",
			ActiveConcurrency: active,
			MaxConcurrency:    maxConc,
			InstanceID:        instanceID,
		}
	}

	timer := time.NewTimer(QueueAcquireTimeout)
	select {
	case sem <- struct{}{}:
		if !timer.Stop() {
			<-timer.C
		}
	case <-timer.C:
		s.mu.Lock()
		s.failedCheckouts503++
		s.mu.Unlock()
		return models.CheckoutResponse{}, http.StatusServiceUnavailable, models.ErrorDetail{
			Error:      "Service Unavailable: Request queued too long.",
			Reason:     "Queue depth saturated while waiting for compute thread",
			InstanceID: instanceID,
		}
	}

	s.activeRequests.Add(1)
	defer func() {
		s.activeRequests.Add(-1)
		<-sem
	}()

	if delayMs > 0 {
		time.Sleep(time.Duration(delayMs) * time.Millisecond)
	}

	s.mu.Lock()
	targetSKU := req.SKU
	if targetSKU == "" {
		targetSKU = req.ProductID
	}
	if targetSKU != s.sku && targetSKU != models.LegacySKU {
		s.mu.Unlock()
		return models.CheckoutResponse{}, http.StatusNotFound, fmt.Sprintf("SKU %s not found", targetSKU)
	}

	_, channelLocked := s.lockedChannels[req.Channel]
	_, allLocked := s.lockedChannels["all"]
	if channelLocked || allLocked {
		s.oversellAttempts++
		sku := s.sku
		s.mu.Unlock()
		return models.CheckoutResponse{}, http.StatusConflict, models.ErrorDetail{
			Error:   "Inventory locked on this marketplace channel",
			Channel: req.Channel,
			SKU:     sku,
			Reason:  "PulseGuard safety stock lock engaged to prevent overselling penalty",
		}
	}

	if s.availableStock < qty {
		s.oversellAttempts++
		sku := s.sku
		avail := s.availableStock
		s.mu.Unlock()
		return models.CheckoutResponse{}, http.StatusBadRequest, models.ErrorDetail{
			Error:             "Out of Stock",
			SKU:               sku,
			Requested:         qty,
			Available:         avail,
			OversellPrevented: true,
		}
	}

	s.availableStock -= qty
	s.soldStock += qty
	s.successfulCheckouts++
	remaining := s.availableStock
	sku := s.sku
	s.mu.Unlock()

	durationMs := math.Round(float64(time.Since(start).Microseconds())/10.0) / 100.0
	orderID := "ord-" + ShortHex(4)

	return models.CheckoutResponse{
		Success:            true,
		OrderID:            orderID,
		SKU:                sku,
		ProductID:          sku,
		Quantity:           qty,
		Channel:            req.Channel,
		RemainingAvailable: remaining,
		LatencyMs:          durationMs,
		InstanceID:         instanceID,
		Message:            fmt.Sprintf("Order %s confirmed via %s.", orderID, toUpperASCII(req.Channel)),
	}, http.StatusOK, nil
}

func toUpperASCII(in string) string {
	b := []byte(in)
	for i, c := range b {
		if c >= 'a' && c <= 'z' {
			b[i] = c - ('a' - 'A')
		}
	}
	return string(b)
}

// LockStock idempotently locks safety buffer stock across the requested channels.
func (s *InventoryStore) LockStock(quantity int, channels []string, idempotencyKey, reason string) models.InventoryLockResponse {
	s.mu.Lock()
	defer s.mu.Unlock()

	if cached, ok := s.idempotentLocks[idempotencyKey]; ok {
		replay := cached
		replay.Status = "ALREADY_LOCKED"
		replay.AvailableUnits = s.availableStock
		replay.TotalLockedStock = s.lockedStock
		replay.ChannelsLocked = s.sortedLockedChannelsLocked()
		replay.Message = fmt.Sprintf("Idempotent replay: lock for key '%s' previously recorded.", idempotencyKey)
		return replay
	}

	actualLock := quantity
	if actualLock > s.availableStock {
		actualLock = s.availableStock
	}
	s.availableStock -= actualLock
	s.lockedStock += actualLock

	for _, ch := range channels {
		s.channelLocks[ch] += actualLock
		s.lockedChannels[ch] = struct{}{}
	}

	if reason == "" {
		reason = "Surge buffer"
	}

	record := models.InventoryLockResponse{
		Status:           "LOCKED",
		SKU:              s.sku,
		LockedUnits:      actualLock,
		AvailableUnits:   s.availableStock,
		ChannelsLocked:   s.sortedLockedChannelsLocked(),
		LockTimestamp:    utcTimestamp(),
		IdempotencyKey:   idempotencyKey,
		TotalLockedStock: s.lockedStock,
		Message:          fmt.Sprintf("Successfully locked %d units. Reason: %s", actualLock, reason),
	}
	s.idempotentLocks[idempotencyKey] = record
	return record
}

// UnlockStock releases locked inventory back to the available pool.
// Passing quantity == nil releases all locked units; passing empty channels clears all channel locks.
func (s *InventoryStore) UnlockStock(quantity *int, channels []string) models.InventoryUnlockResponse {
	s.mu.Lock()
	defer s.mu.Unlock()

	releaseQty := s.lockedStock
	if quantity != nil {
		if *quantity < 0 {
			releaseQty = 0
		} else if *quantity < s.lockedStock {
			releaseQty = *quantity
		}
	}
	s.lockedStock -= releaseQty
	s.availableStock += releaseQty

	if len(channels) > 0 {
		for _, ch := range channels {
			delete(s.lockedChannels, ch)
			delete(s.channelLocks, ch)
		}
	} else {
		s.channelLocks = make(map[string]int)
		s.lockedChannels = make(map[string]struct{})
	}

	return models.InventoryUnlockResponse{
		Status:           "UNLOCKED",
		SKU:              s.sku,
		ReleasedUnits:    releaseQty,
		TotalLockedStock: s.lockedStock,
		AvailableUnits:   s.availableStock,
		ChannelsLocked:   s.sortedLockedChannelsLocked(),
		Message:          fmt.Sprintf("Released %d locked units back to available pool.", releaseQty),
	}
}

// UpdateConfig dynamically tweaks processing delay and concurrency limit.
func (s *InventoryStore) UpdateConfig(delayMs *int, maxConcurrency *int) (int, int) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if delayMs != nil {
		s.processingDelayMs = *delayMs
	}
	if maxConcurrency != nil {
		s.maxConcurrency = *maxConcurrency
		s.sem = make(chan struct{}, *maxConcurrency)
	}
	return s.processingDelayMs, s.maxConcurrency
}

// Scale updates allocated instances (clamped strictly to [1, 15]) and sets concurrency = instances * 10.
func (s *InventoryStore) Scale(targetInstances int) models.ScaleResponse {
	if targetInstances < MinScaledInstances {
		targetInstances = MinScaledInstances
	}
	if targetInstances > MaxScaledInstances {
		targetInstances = MaxScaledInstances
	}

	s.mu.Lock()
	s.allocatedInstances = targetInstances
	s.maxConcurrency = targetInstances * ConcurrencyPerInstance
	s.sem = make(chan struct{}, s.maxConcurrency)
	maxConc := s.maxConcurrency
	s.mu.Unlock()

	return models.ScaleResponse{
		Status:             "SCALED",
		AllocatedInstances: targetInstances,
		MaxConcurrency:     maxConc,
		Timestamp:          utcTimestamp(),
	}
}
