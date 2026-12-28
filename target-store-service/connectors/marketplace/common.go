// Package marketplace implements direct marketplace API adapters (Amazon SP-API,
// Flipkart Seller API v3, ONDC Beckn v1.2) and a parallel multi-channel fan-out
// router conforming to oms.Connector.
package marketplace

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/SpandanDK189/pulseguard/target-store-service/connectors/oms"
)

const (
	// Direct marketplace provider identifiers registered with oms.Register.
	ProviderAmazon   = "amazon"
	ProviderFlipkart = "flipkart"
	ProviderONDC     = "ondc"
	ProviderMulti    = "marketplace-multi"

	defaultTimeout = 1500 * time.Millisecond
)

func normalizeTimeout(d time.Duration) time.Duration {
	if d <= 0 {
		return defaultTimeout
	}
	if d > oms.MaxWatchdogTimeout {
		return oms.MaxWatchdogTimeout
	}
	return d
}

func normalizeMode(raw string) string {
	if strings.EqualFold(strings.TrimSpace(raw), "production") {
		return "production"
	}
	return "sandbox"
}

func utcTimestamp() string {
	return time.Now().UTC().Format("2006-01-02T15:04:05.000000Z")
}

func boundedCtx(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	if deadline, ok := ctx.Deadline(); ok {
		if time.Until(deadline) <= timeout {
			return ctx, func() {}
		}
	}
	return context.WithTimeout(ctx, timeout)
}

type httpHelper struct {
	provider string
	client   *http.Client
	timeout  time.Duration
}

// doJSON performs an HTTP JSON request with <=2000ms timeout clamping and at most
// one fast retry on transient 5xx or 429 responses.
func (h *httpHelper) doJSON(
	ctx context.Context,
	method string,
	url string,
	headers map[string]string,
	body any,
	out any,
) error {
	ctx, cancel := boundedCtx(ctx, h.timeout)
	defer cancel()

	var encoded []byte
	var err error
	if body != nil {
		encoded, err = json.Marshal(body)
		if err != nil {
			return fmt.Errorf("marshal %s request: %w", h.provider, err)
		}
	}

	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		var reader io.Reader
		if encoded != nil {
			reader = bytes.NewReader(encoded)
		}
		req, err := http.NewRequestWithContext(ctx, method, url, reader)
		if err != nil {
			return fmt.Errorf("build %s request: %w", h.provider, err)
		}
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		for k, v := range headers {
			if v != "" {
				req.Header.Set(k, v)
			}
		}

		resp, err := h.client.Do(req)
		if err != nil {
			return fmt.Errorf("%s request failed: %w", h.provider, err)
		}
		respBytes, readErr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if readErr != nil {
			return fmt.Errorf("read %s response: %w", h.provider, readErr)
		}

		if resp.StatusCode == http.StatusTooManyRequests || (resp.StatusCode >= 500 && resp.StatusCode <= 599) {
			lastErr = fmt.Errorf("%s HTTP %d: %s", h.provider, resp.StatusCode, strings.TrimSpace(string(respBytes)))
			if attempt == 0 && ctx.Err() == nil {
				continue
			}
			return lastErr
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return fmt.Errorf("%s HTTP %d: %s", h.provider, resp.StatusCode, strings.TrimSpace(string(respBytes)))
		}

		if out != nil && len(respBytes) > 0 {
			if err := json.Unmarshal(respBytes, out); err != nil {
				return fmt.Errorf("decode %s response: %w", h.provider, err)
			}
		}
		return nil
	}
	return lastErr
}
