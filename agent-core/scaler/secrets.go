package scaler

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

const defaultSecretManagerBaseURL = "https://secretmanager.googleapis.com"

var castagnoliTable = crc32.MakeTable(crc32.Castagnoli)

// SecretManagerClient fetches secrets from GCP Secret Manager v1 using keyless ADC / Workload Identity
// and validates CRC32C payload integrity.
type SecretManagerClient struct {
	provider TokenProvider
	baseURL  string
	client   *http.Client
}

// NewSecretManagerClient creates a Secret Manager v1 client.
func NewSecretManagerClient(provider TokenProvider, baseURL string, client *http.Client) *SecretManagerClient {
	if baseURL == "" {
		baseURL = defaultSecretManagerBaseURL
	}
	if client == nil {
		client = &http.Client{Timeout: 5 * time.Second}
	}
	return &SecretManagerClient{
		provider: provider,
		baseURL:  strings.TrimRight(baseURL, "/"),
		client:   client,
	}
}

// AccessSecretVersion retrieves a secret payload and verifies its CRC32C checksum when provided.
func (c *SecretManagerClient) AccessSecretVersion(ctx context.Context, projectID, secretID, version string) (string, error) {
	if c.provider == nil {
		return "", errors.New("secret manager token provider not configured")
	}
	if strings.TrimSpace(projectID) == "" || strings.TrimSpace(secretID) == "" {
		return "", errors.New("projectID and secretID are required")
	}
	if strings.TrimSpace(version) == "" {
		version = "latest"
	}

	token, err := c.provider.Token(ctx)
	if err != nil {
		return "", fmt.Errorf("secret manager auth failed: %w", err)
	}

	url := fmt.Sprintf("%s/v1/projects/%s/secrets/%s/versions/%s:access",
		c.baseURL, projectID, secretID, version)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+token)

	resp, err := c.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return "", fmt.Errorf("secret manager HTTP %d: %s", resp.StatusCode, string(body))
	}

	var accessResp struct {
		Payload struct {
			Data       string `json:"data"`
			DataCRC32C string `json:"dataCrc32c"`
		} `json:"payload"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&accessResp); err != nil {
		return "", fmt.Errorf("decode secret response: %w", err)
	}

	decoded, err := base64.StdEncoding.DecodeString(accessResp.Payload.Data)
	if err != nil {
		return "", fmt.Errorf("decode base64 secret payload: %w", err)
	}

	if crcStr := strings.TrimSpace(accessResp.Payload.DataCRC32C); crcStr != "" {
		expectedCRC, err := strconv.ParseUint(crcStr, 10, 32)
		if err != nil {
			return "", fmt.Errorf("invalid dataCrc32c %q: %w", crcStr, err)
		}
		actualCRC := crc32.Checksum(decoded, castagnoliTable)
		if uint32(expectedCRC) != actualCRC {
			return "", fmt.Errorf("secret payload CRC32C mismatch: expected %d, got %d", expectedCRC, actualCRC)
		}
	}

	return string(decoded), nil
}

// ResolveSecretOrEnv reads a secret from Secret Manager if the env var named by secretNameEnvKey
// is set; otherwise it falls back to the env var named by fallbackEnvKey.
func (c *SecretManagerClient) ResolveSecretOrEnv(ctx context.Context, projectID, secretNameEnvKey, fallbackEnvKey string) (string, error) {
	if secretID := strings.TrimSpace(os.Getenv(secretNameEnvKey)); secretID != "" && projectID != "" {
		return c.AccessSecretVersion(ctx, projectID, secretID, "latest")
	}
	if val := os.Getenv(fallbackEnvKey); val != "" {
		return val, nil
	}
	return "", fmt.Errorf("neither Secret Manager ref (%s) nor fallback env (%s) is set", secretNameEnvKey, fallbackEnvKey)
}
