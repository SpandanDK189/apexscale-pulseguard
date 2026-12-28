package scaler

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

const (
	defaultMetadataBaseURL   = "http://metadata.google.internal"
	defaultTokenEndpoint     = "https://oauth2.googleapis.com/token"
	defaultCloudPlatformScope = "https://www.googleapis.com/auth/cloud-platform"
	metadataProbeTimeout     = 400 * time.Millisecond
	tokenRefreshBuffer       = 2 * time.Minute
)

// TokenProvider supplies OAuth2 bearer tokens for GCP APIs using keyless-first ADC.
type TokenProvider interface {
	Token(ctx context.Context) (string, error)
	ProjectID() string
	AuthMode() string
}

// ADCConfig configures the Application Default Credentials / Workload Identity resolver.
type ADCConfig struct {
	Scope                   string
	ProjectID               string
	MetadataBaseURL         string
	TokenEndpoint           string
	ExplicitCredentialsFile string
	DefaultADCPath          string
	HTTPClient              *http.Client
}

type adcCredentialsFile struct {
	Type         string `json:"type"`
	ProjectID    string `json:"project_id"`
	PrivateKeyID string `json:"private_key_id"`
	PrivateKey   string `json:"private_key"`
	ClientEmail  string `json:"client_email"`
	ClientID     string `json:"client_id"`
	ClientSecret string `json:"client_secret"`
	RefreshToken string `json:"refresh_token"`
	TokenURI     string `json:"token_uri"`
	QuotaProject string `json:"quota_project_id"`
}

// ADCTokenProvider resolves OAuth2 tokens following the standard GCP ADC chain:
//  1. GOOGLE_APPLICATION_CREDENTIALS (service_account or authorized_user JSON)
//  2. GCP Workload Identity / Compute Metadata Server
//  3. Local gcloud application-default credentials JSON
//  4. None (non-fatal; callers fall back to dry-run / failsafe mode)
type ADCTokenProvider struct {
	scope           string
	projectID       string
	authMode        string
	metadataBaseURL string
	tokenEndpoint   string
	httpClient      *http.Client

	creds     *adcCredentialsFile
	parsedKey *rsa.PrivateKey

	mu          sync.Mutex
	cachedToken string
	tokenExpiry time.Time
}

// NewADCTokenProvider initializes a thread-safe GCP ADC / Workload Identity token provider.
func NewADCTokenProvider(ctx context.Context, cfg ADCConfig) *ADCTokenProvider {
	if cfg.Scope == "" {
		cfg.Scope = defaultCloudPlatformScope
	}
	if cfg.MetadataBaseURL == "" {
		cfg.MetadataBaseURL = defaultMetadataBaseURL
	}
	if cfg.TokenEndpoint == "" {
		cfg.TokenEndpoint = defaultTokenEndpoint
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = &http.Client{Timeout: 5 * time.Second}
	}

	p := &ADCTokenProvider{
		scope:           cfg.Scope,
		projectID:       strings.TrimSpace(cfg.ProjectID),
		authMode:        "none",
		metadataBaseURL: strings.TrimRight(cfg.MetadataBaseURL, "/"),
		tokenEndpoint:   cfg.TokenEndpoint,
		httpClient:      cfg.HTTPClient,
	}

	if p.projectID == "" {
		if envProj := strings.TrimSpace(os.Getenv("GCP_PROJECT_ID")); envProj != "" {
			p.projectID = envProj
		} else if envProj := strings.TrimSpace(os.Getenv("GOOGLE_CLOUD_PROJECT")); envProj != "" {
			p.projectID = envProj
		}
	}

	// 1. Explicit GOOGLE_APPLICATION_CREDENTIALS (or test override).
	explicitPath := cfg.ExplicitCredentialsFile
	if explicitPath == "" {
		explicitPath = strings.TrimSpace(os.Getenv("GOOGLE_APPLICATION_CREDENTIALS"))
	}
	if explicitPath != "" {
		if p.tryLoadCredentialsFile(explicitPath, "env_credentials") {
			return p
		}
	}

	// 2. GCP Workload Identity / Compute Metadata Server.
	if p.probeMetadataServer(ctx) {
		p.authMode = "workload_identity"
		return p
	}

	// 3. Local gcloud auth application-default login ADC file.
	defaultADC := cfg.DefaultADCPath
	if defaultADC == "" {
		defaultADC = resolveDefaultADCPath()
	}
	if defaultADC != "" {
		if p.tryLoadCredentialsFile(defaultADC, "gcloud_adc") {
			return p
		}
	}

	return p
}

func resolveDefaultADCPath() string {
	if runtime.GOOS == "windows" {
		if appData := os.Getenv("APPDATA"); appData != "" {
			return filepath.Join(appData, "gcloud", "application_default_credentials.json")
		}
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return filepath.Join(home, ".config", "gcloud", "application_default_credentials.json")
	}
	return ""
}

func (p *ADCTokenProvider) tryLoadCredentialsFile(path string, modeLabel string) bool {
	data, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	var creds adcCredentialsFile
	if err := json.Unmarshal(data, &creds); err != nil {
		return false
	}

	switch creds.Type {
	case "service_account":
		if creds.PrivateKey == "" || creds.ClientEmail == "" {
			return false
		}
		block, _ := pem.Decode([]byte(creds.PrivateKey))
		if block == nil {
			return false
		}
		privKey, err := x509.ParsePKCS8PrivateKey(block.Bytes)
		if err != nil {
			return false
		}
		rsaKey, ok := privKey.(*rsa.PrivateKey)
		if !ok {
			return false
		}
		p.creds = &creds
		p.parsedKey = rsaKey
		p.authMode = modeLabel
		if p.projectID == "" && creds.ProjectID != "" {
			p.projectID = creds.ProjectID
		}
		return true

	case "authorized_user":
		if creds.ClientID == "" || creds.ClientSecret == "" || creds.RefreshToken == "" {
			return false
		}
		p.creds = &creds
		p.authMode = modeLabel
		if p.projectID == "" {
			if creds.QuotaProject != "" {
				p.projectID = creds.QuotaProject
			} else if creds.ProjectID != "" {
				p.projectID = creds.ProjectID
			}
		}
		return true

	default:
		return false
	}
}

func (p *ADCTokenProvider) probeMetadataServer(parentCtx context.Context) bool {
	probeCtx, cancel := context.WithTimeout(parentCtx, metadataProbeTimeout)
	defer cancel()

	token, expiresIn, err := p.fetchMetadataToken(probeCtx)
	if err != nil || token == "" {
		return false
	}

	p.mu.Lock()
	p.cachedToken = token
	p.tokenExpiry = time.Now().Add(time.Duration(expiresIn) * time.Second)
	p.mu.Unlock()

	if p.projectID == "" {
		projCtx, projCancel := context.WithTimeout(parentCtx, metadataProbeTimeout)
		defer projCancel()
		if proj, err := p.fetchMetadataProjectID(projCtx); err == nil && proj != "" {
			p.projectID = proj
		}
	}
	return true
}

func (p *ADCTokenProvider) fetchMetadataToken(ctx context.Context) (string, int, error) {
	reqURL := p.metadataBaseURL + "/computeMetadata/v1/instance/service-accounts/default/token"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		return "", 0, err
	}
	req.Header.Set("Metadata-Flavor", "Google")

	resp, err := p.httpClient.Do(req)
	if err != nil {
		return "", 0, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", 0, fmt.Errorf("metadata token status %d", resp.StatusCode)
	}

	var tokenResp struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&tokenResp); err != nil {
		return "", 0, err
	}
	if tokenResp.ExpiresIn <= 0 {
		tokenResp.ExpiresIn = 300
	}
	return tokenResp.AccessToken, tokenResp.ExpiresIn, nil
}

func (p *ADCTokenProvider) fetchMetadataProjectID(ctx context.Context) (string, error) {
	reqURL := p.metadataBaseURL + "/computeMetadata/v1/project/project-id"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Metadata-Flavor", "Google")

	resp, err := p.httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("metadata project-id status %d", resp.StatusCode)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(body)), nil
}

// ProjectID returns the resolved GCP project ID (if any).
func (p *ADCTokenProvider) ProjectID() string {
	return p.projectID
}

// AuthMode returns "env_credentials", "workload_identity", "gcloud_adc", or "none".
func (p *ADCTokenProvider) AuthMode() string {
	return p.authMode
}

// Token returns a valid OAuth2 access token, refreshing when within 2 minutes of expiry.
func (p *ADCTokenProvider) Token(ctx context.Context) (string, error) {
	if p.authMode == "none" {
		return "", errors.New("no GCP credentials available (configure Workload Identity, GOOGLE_APPLICATION_CREDENTIALS, or gcloud ADC)")
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	if p.cachedToken != "" && time.Now().Before(p.tokenExpiry.Add(-tokenRefreshBuffer)) {
		return p.cachedToken, nil
	}

	var (
		token     string
		expiresIn int
		err       error
	)

	switch {
	case p.authMode == "workload_identity":
		token, expiresIn, err = p.fetchMetadataToken(ctx)
	case p.creds != nil && p.creds.Type == "service_account":
		token, expiresIn, err = p.exchangeServiceAccountJWT(ctx)
	case p.creds != nil && p.creds.Type == "authorized_user":
		token, expiresIn, err = p.exchangeRefreshToken(ctx)
	default:
		return "", errors.New("unsupported GCP credential configuration")
	}

	if err != nil {
		return "", err
	}
	if expiresIn <= 0 {
		expiresIn = 3600
	}

	p.cachedToken = token
	p.tokenExpiry = time.Now().Add(time.Duration(expiresIn) * time.Second)
	return p.cachedToken, nil
}

func (p *ADCTokenProvider) exchangeServiceAccountJWT(ctx context.Context) (string, int, error) {
	now := time.Now()
	header := map[string]string{
		"alg": "RS256",
		"typ": "JWT",
	}
	if p.creds.PrivateKeyID != "" {
		header["kid"] = p.creds.PrivateKeyID
	}

	tokenURI := p.tokenEndpoint
	if tokenURI == defaultTokenEndpoint && p.creds.TokenURI != "" {
		tokenURI = p.creds.TokenURI
	}

	claims := map[string]interface{}{
		"iss":   p.creds.ClientEmail,
		"sub":   p.creds.ClientEmail,
		"aud":   tokenURI,
		"scope": p.scope,
		"iat":   now.Unix(),
		"exp":   now.Add(1 * time.Hour).Unix(),
	}

	signedJWT, err := signRS256JWT(header, claims, p.parsedKey)
	if err != nil {
		return "", 0, fmt.Errorf("failed to sign service account JWT: %w", err)
	}

	form := url.Values{}
	form.Set("grant_type", "urn:ietf:params:oauth:grant-type:jwt-bearer")
	form.Set("assertion", signedJWT)
	return p.postTokenForm(ctx, tokenURI, form)
}

func (p *ADCTokenProvider) exchangeRefreshToken(ctx context.Context) (string, int, error) {
	tokenURI := p.tokenEndpoint
	if tokenURI == defaultTokenEndpoint && p.creds.TokenURI != "" {
		tokenURI = p.creds.TokenURI
	}

	form := url.Values{}
	form.Set("grant_type", "refresh_token")
	form.Set("client_id", p.creds.ClientID)
	form.Set("client_secret", p.creds.ClientSecret)
	form.Set("refresh_token", p.creds.RefreshToken)
	return p.postTokenForm(ctx, tokenURI, form)
}

func (p *ADCTokenProvider) postTokenForm(ctx context.Context, tokenURI string, form url.Values) (string, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURI, strings.NewReader(form.Encode()))
	if err != nil {
		return "", 0, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := p.httpClient.Do(req)
	if err != nil {
		return "", 0, fmt.Errorf("token request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return "", 0, fmt.Errorf("token endpoint returned status %d: %s", resp.StatusCode, string(body))
	}

	var tokenResp struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&tokenResp); err != nil {
		return "", 0, fmt.Errorf("decode token error: %w", err)
	}
	return tokenResp.AccessToken, tokenResp.ExpiresIn, nil
}

func signRS256JWT(header map[string]string, claims map[string]interface{}, key *rsa.PrivateKey) (string, error) {
	headerBytes, err := json.Marshal(header)
	if err != nil {
		return "", err
	}
	claimsBytes, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}

	enc := base64.RawURLEncoding
	signingInput := enc.EncodeToString(headerBytes) + "." + enc.EncodeToString(claimsBytes)

	digest := sha256.Sum256([]byte(signingInput))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
	if err != nil {
		return "", err
	}
	return signingInput + "." + enc.EncodeToString(sig), nil
}
