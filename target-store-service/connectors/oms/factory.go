package oms

import (
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Constructor builds a Connector instance from runtime configuration / env vars.
type Constructor func() (Connector, error)

var (
	registryMu sync.RWMutex
	registry   = map[string]Constructor{}
)

func init() {
	Register(ProviderMock, func() (Connector, error) {
		return NewMockAdapter(), nil
	})
	Register(ProviderUnicommerce, func() (Connector, error) {
		timeout := defaultUnicommerceTimeout
		if raw := strings.TrimSpace(os.Getenv("OMS_TIMEOUT_MS")); raw != "" {
			if ms, err := strconv.Atoi(raw); err == nil && ms > 0 {
				timeout = time.Duration(ms) * time.Millisecond
			}
		}
		return NewUnicommerceAdapter(UnicommerceConfig{
			BaseURL:      os.Getenv("UNICOMMERCE_BASE_URL"),
			APIToken:     os.Getenv("UNICOMMERCE_API_TOKEN"),
			FacilityCode: os.Getenv("UNICOMMERCE_FACILITY_CODE"),
			Mode:         os.Getenv("UNICOMMERCE_MODE"),
			Timeout:      timeout,
		})
	})
}

// Register adds or overrides an OMS provider constructor (used for EasyEcom,
// Vinculum, and SN-07 direct marketplace adapters).
func Register(name string, ctor Constructor) {
	key := strings.ToLower(strings.TrimSpace(name))
	if key == "" || ctor == nil {
		return
	}
	registryMu.Lock()
	registry[key] = ctor
	registryMu.Unlock()
}

// SupportedProviders returns the sorted list of registered provider names.
func SupportedProviders() []string {
	registryMu.RLock()
	defer registryMu.RUnlock()
	names := make([]string, 0, len(registry))
	for name := range registry {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// NewByName instantiates a registered OMS connector by name.
func NewByName(name string) (Connector, error) {
	key := strings.ToLower(strings.TrimSpace(name))
	if key == "" {
		key = ProviderMock
	}
	registryMu.RLock()
	ctor, ok := registry[key]
	registryMu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("%w: %q (registered: %s)", ErrNotImplemented, key, strings.Join(SupportedProviders(), ", "))
	}
	return ctor()
}

// NewFromEnv instantiates the OMS connector selected by OMS_PROVIDER (default "mock").
func NewFromEnv() (Connector, error) {
	provider := strings.TrimSpace(os.Getenv("OMS_PROVIDER"))
	if provider == "" {
		provider = ProviderMock
	}
	return NewByName(provider)
}
