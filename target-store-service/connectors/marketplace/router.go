package marketplace

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/SpandanDK189/pulseguard/target-store-service/connectors/oms"
)

// MultiMarketplaceRouter implements oms.Connector and fans out lock/unlock calls
// in parallel across registered direct marketplace adapters (amazon, flipkart, ondc).
type MultiMarketplaceRouter struct {
	adapters map[string]oms.Connector
	timeout  time.Duration
}

// NewMultiMarketplaceRouter builds a router from a map of channel -> Connector.
func NewMultiMarketplaceRouter(adapters map[string]oms.Connector, timeout time.Duration) (*MultiMarketplaceRouter, error) {
	cleaned := make(map[string]oms.Connector, len(adapters))
	for k, v := range adapters {
		key := strings.ToLower(strings.TrimSpace(k))
		if key != "" && v != nil {
			cleaned[key] = v
		}
	}
	if len(cleaned) == 0 {
		return nil, errors.New("at least one marketplace adapter must be configured")
	}
	return &MultiMarketplaceRouter{
		adapters: cleaned,
		timeout:  normalizeTimeout(timeout),
	}, nil
}

// Name returns "marketplace-multi".
func (r *MultiMarketplaceRouter) Name() string { return ProviderMulti }

// Mode returns "production" only if all configured adapters are in production mode.
func (r *MultiMarketplaceRouter) Mode() string {
	for _, a := range r.adapters {
		if a.Mode() != "production" {
			return "sandbox"
		}
	}
	return "production"
}

func (r *MultiMarketplaceRouter) selectTargets(channels []string) []string {
	wantAll := len(channels) == 0
	for _, ch := range channels {
		if strings.EqualFold(strings.TrimSpace(ch), "all") {
			wantAll = true
			break
		}
	}

	var keys []string
	if wantAll {
		for k := range r.adapters {
			keys = append(keys, k)
		}
	} else {
		seen := make(map[string]struct{}, len(channels))
		for _, ch := range channels {
			norm := strings.ToLower(strings.TrimSpace(ch))
			if _, ok := r.adapters[norm]; ok {
				if _, dup := seen[norm]; !dup {
					seen[norm] = struct{}{}
					keys = append(keys, norm)
				}
			}
		}
	}
	sort.Strings(keys)
	return keys
}

// LockStock fans out idempotent locks in parallel across targeted channels.
func (r *MultiMarketplaceRouter) LockStock(ctx context.Context, req oms.LockRequest) (oms.LockResult, error) {
	if err := req.Validate(); err != nil {
		return oms.LockResult{}, err
	}
	targets := r.selectTargets(req.Channels)
	if len(targets) == 0 {
		return oms.LockResult{}, fmt.Errorf("no configured direct marketplace adapters match channels %v", req.Channels)
	}

	ctx, cancel := boundedCtx(ctx, r.timeout)
	defer cancel()

	var (
		mu       sync.Mutex
		wg       sync.WaitGroup
		locked   []string
		errs     []string
		allReplt = true
	)

	for _, ch := range targets {
		adapter := r.adapters[ch]
		subReq := req
		subReq.Channels = []string{ch}
		wg.Add(1)
		go func(channel string, conn oms.Connector) {
			defer wg.Done()
			res, err := conn.LockStock(ctx, subReq)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				errs = append(errs, fmt.Sprintf("%s: %v", channel, err))
				allReplt = false
				return
			}
			locked = append(locked, channel)
			if res.Status != "ALREADY_LOCKED" {
				allReplt = false
			}
		}(ch, adapter)
	}
	wg.Wait()
	sort.Strings(locked)
	sort.Strings(errs)

	status := "LOCKED"
	if len(locked) > 0 && allReplt && len(errs) == 0 {
		status = "ALREADY_LOCKED"
	} else if len(locked) > 0 && len(errs) > 0 {
		status = "PARTIAL_LOCK"
	}

	result := oms.LockResult{
		Provider:       ProviderMulti,
		Status:         status,
		SKU:            req.SKU,
		LockedUnits:    req.Units,
		ChannelsLocked: locked,
		IdempotencyKey: req.IdempotencyKey,
		Timestamp:      utcTimestamp(),
		Message:        fmt.Sprintf("Synced %d/%d marketplace channels", len(locked), len(targets)),
	}
	if len(errs) > 0 {
		return result, fmt.Errorf("marketplace lock errors: %s", strings.Join(errs, "; "))
	}
	return result, nil
}

// UnlockStock fans out unlocks in parallel across targeted channels.
func (r *MultiMarketplaceRouter) UnlockStock(ctx context.Context, req oms.UnlockRequest) (oms.UnlockResult, error) {
	targets := r.selectTargets(req.Channels)
	if len(targets) == 0 {
		return oms.UnlockResult{}, fmt.Errorf("no configured direct marketplace adapters match channels %v", req.Channels)
	}

	ctx, cancel := boundedCtx(ctx, r.timeout)
	defer cancel()

	var (
		mu       sync.Mutex
		wg       sync.WaitGroup
		released int
		errs     []string
	)
	for _, ch := range targets {
		adapter := r.adapters[ch]
		subReq := req
		subReq.Channels = []string{ch}
		wg.Add(1)
		go func(channel string, conn oms.Connector) {
			defer wg.Done()
			res, err := conn.UnlockStock(ctx, subReq)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				errs = append(errs, fmt.Sprintf("%s: %v", channel, err))
				return
			}
			released += res.ReleasedUnits
		}(ch, adapter)
	}
	wg.Wait()
	sort.Strings(errs)

	out := oms.UnlockResult{
		Provider:       ProviderMulti,
		Status:         "UNLOCKED",
		SKU:            req.SKU,
		ReleasedUnits:  released,
		ChannelsLocked: []string{},
		Timestamp:      utcTimestamp(),
		Message:        fmt.Sprintf("Released across %d/%d channels", len(targets)-len(errs), len(targets)),
	}
	if len(errs) > 0 {
		return out, fmt.Errorf("marketplace unlock errors: %s", strings.Join(errs, "; "))
	}
	return out, nil
}

// GetInventory aggregates inventory across all configured marketplace adapters (returns first success).
func (r *MultiMarketplaceRouter) GetInventory(ctx context.Context, sku string) (oms.InventorySnapshot, error) {
	keys := r.selectTargets(nil)
	var lastErr error
	for _, k := range keys {
		snap, err := r.adapters[k].GetInventory(ctx, sku)
		if err == nil {
			return snap, nil
		}
		lastErr = err
	}
	return oms.InventorySnapshot{}, fmt.Errorf("all marketplace inventory queries failed: %w", lastErr)
}

// HealthCheck checks all registered marketplace adapters.
func (r *MultiMarketplaceRouter) HealthCheck(ctx context.Context) error {
	keys := r.selectTargets(nil)
	var errs []string
	for _, k := range keys {
		if err := r.adapters[k].HealthCheck(ctx); err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", k, err))
		}
	}
	if len(errs) > 0 {
		return errors.New(strings.Join(errs, "; "))
	}
	return nil
}

func envTimeout() time.Duration {
	if raw := strings.TrimSpace(os.Getenv("OMS_TIMEOUT_MS")); raw != "" {
		if ms, err := strconv.Atoi(raw); err == nil && ms > 0 {
			return normalizeTimeout(time.Duration(ms) * time.Millisecond)
		}
	}
	return defaultTimeout
}

func buildAmazonFromEnv() (oms.Connector, error) {
	return NewAmazonSPAdapter(AmazonSPConfig{
		BaseURL:       os.Getenv("AMAZON_SP_BASE_URL"),
		AccessToken:   os.Getenv("AMAZON_SP_ACCESS_TOKEN"),
		SellerID:      os.Getenv("AMAZON_SELLER_ID"),
		MarketplaceID: os.Getenv("AMAZON_MARKETPLACE_ID"),
		Mode:          os.Getenv("AMAZON_SP_MODE"),
		Timeout:       envTimeout(),
	})
}

func buildFlipkartFromEnv() (oms.Connector, error) {
	return NewFlipkartAdapter(FlipkartConfig{
		BaseURL:     os.Getenv("FLIPKART_BASE_URL"),
		AccessToken: os.Getenv("FLIPKART_ACCESS_TOKEN"),
		LocationID:  os.Getenv("FLIPKART_LOCATION_ID"),
		Mode:        os.Getenv("FLIPKART_MODE"),
		Timeout:     envTimeout(),
	})
}

func buildONDCFromEnv() (oms.Connector, error) {
	return NewONDCAdapter(ONDCConfig{
		GatewayURL:   os.Getenv("ONDC_GATEWAY_URL"),
		SubscriberID: os.Getenv("ONDC_SUBSCRIBER_ID"),
		BppID:        os.Getenv("ONDC_BPP_ID"),
		AuthHeader:   os.Getenv("ONDC_AUTH_HEADER"),
		Domain:       os.Getenv("ONDC_DOMAIN"),
		Mode:         os.Getenv("ONDC_MODE"),
		Timeout:      envTimeout(),
	})
}

func init() {
	oms.Register(ProviderAmazon, buildAmazonFromEnv)
	oms.Register(ProviderFlipkart, buildFlipkartFromEnv)
	oms.Register(ProviderONDC, buildONDCFromEnv)
	oms.Register(ProviderMulti, func() (oms.Connector, error) {
		configured := map[string]oms.Connector{}
		if a, err := buildAmazonFromEnv(); err == nil {
			configured[ProviderAmazon] = a
		}
		if f, err := buildFlipkartFromEnv(); err == nil {
			configured[ProviderFlipkart] = f
		}
		if o, err := buildONDCFromEnv(); err == nil {
			configured[ProviderONDC] = o
		}
		return NewMultiMarketplaceRouter(configured, envTimeout())
	})
}
