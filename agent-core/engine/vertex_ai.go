package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/SpandanDK189/pulseguard/agent-core/scaler"
)

const (
	defaultVertexRegion  = "asia-south1"
	defaultVertexModel   = "gemini-2.5-flash"
	defaultVertexTimeout = 1500 * time.Millisecond
	maxVertexTimeout     = 1800 * time.Millisecond // Always leaves margin under 2000ms Watchdog.
)

var allowedLockChannels = map[string]bool{
	"amazon":   true,
	"flipkart": true,
	"myntra":   true,
	"ondc":     true,
	"all":      true,
}

// LLMReasoner abstracts structured-output AI reasoning (Vertex AI Gemini or test doubles).
type LLMReasoner interface {
	Evaluate(ctx context.Context, w TelemetryWindow, forecast ForecastResult) (scaler.AgentDecision, error)
}

// VertexAIConfig configures the zero-dependency Vertex AI Gemini REST client.
type VertexAIConfig struct {
	ProjectID     string
	Region        string
	Model         string
	BaseURL       string
	TokenProvider scaler.TokenProvider
	APIKey        string
	Timeout       time.Duration
	HTTPClient    *http.Client
}

// VertexAIClient calls Google Gemini on Vertex AI using Structured Output Mode (responseSchema)
// and keyless Workload Identity / ADC bearer tokens from scaler.TokenProvider.
type VertexAIClient struct {
	projectID     string
	region        string
	model         string
	baseURL       string
	tokenProvider scaler.TokenProvider
	apiKey        string
	timeout       time.Duration
	httpClient    *http.Client
}

// NewVertexAIClient constructs a bounded Vertex AI Gemini client.
func NewVertexAIClient(cfg VertexAIConfig) *VertexAIClient {
	region := strings.TrimSpace(cfg.Region)
	if region == "" {
		region = defaultVertexRegion
	}
	model := strings.TrimSpace(cfg.Model)
	if model == "" {
		model = defaultVertexModel
	}
	baseURL := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if baseURL == "" {
		baseURL = fmt.Sprintf("https://%s-aiplatform.googleapis.com", region)
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = defaultVertexTimeout
	}
	if timeout > maxVertexTimeout {
		timeout = maxVertexTimeout
	}
	httpClient := cfg.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: timeout}
	}
	projectID := strings.TrimSpace(cfg.ProjectID)
	if projectID == "" && cfg.TokenProvider != nil {
		projectID = strings.TrimSpace(cfg.TokenProvider.ProjectID())
	}

	return &VertexAIClient{
		projectID:     projectID,
		region:        region,
		model:         model,
		baseURL:       baseURL,
		tokenProvider: cfg.TokenProvider,
		apiKey:        strings.TrimSpace(cfg.APIKey),
		timeout:       timeout,
		httpClient:    httpClient,
	}
}

// VertexDecisionResponseSchema returns the strict Gemini responseSchema aligned with
// contracts/vertex-ai-decision.v2.schema.json and GEMINI.md Section 4.2.
func VertexDecisionResponseSchema() map[string]interface{} {
	return map[string]interface{}{
		"type": "OBJECT",
		"properties": map[string]interface{}{
			"surge_detected": map[string]interface{}{"type": "BOOLEAN"},
			"confidence_score": map[string]interface{}{
				"type": "NUMBER",
			},
			"predicted_peak_rps": map[string]interface{}{
				"type": "NUMBER",
			},
			"recommended_min_instances": map[string]interface{}{
				"type": "INTEGER",
			},
			"lock_external_inventory": map[string]interface{}{"type": "BOOLEAN"},
			"lock_channels": map[string]interface{}{
				"type":  "ARRAY",
				"items": map[string]interface{}{"type": "STRING"},
			},
			"reasoning":       map[string]interface{}{"type": "STRING"},
			"action_required": map[string]interface{}{"type": "BOOLEAN"},
			"failsafe_active": map[string]interface{}{"type": "BOOLEAN"},
		},
		"required": []string{
			"surge_detected",
			"confidence_score",
			"predicted_peak_rps",
			"recommended_min_instances",
			"lock_external_inventory",
			"reasoning",
			"action_required",
		},
	}
}

// SanitizeDecision enforces all non-negotiable deterministic guardrails on any LLM output:
//   - Replaces NaN/Inf safely
//   - Clamps recommended_min_instances to [1, 15]
//   - Clamps confidence_score to [0.0, 1.0]
//   - Blocks actuation (action_required=false) when confidence_score < 0.85
//   - Filters lock_channels strictly to allowed marketplace enum values
//   - Truncates reasoning to <= 500 runes
func SanitizeDecision(dec scaler.AgentDecision) scaler.AgentDecision {
	if math.IsNaN(dec.ConfidenceScore) || math.IsInf(dec.ConfidenceScore, 0) {
		dec.ConfidenceScore = 0
	}
	dec.ConfidenceScore = roundTo(clamp01(dec.ConfidenceScore), 2)

	if math.IsNaN(dec.PredictedPeakRPS) || math.IsInf(dec.PredictedPeakRPS, 0) || dec.PredictedPeakRPS < 0 {
		dec.PredictedPeakRPS = 0
	}
	dec.PredictedPeakRPS = roundTo(dec.PredictedPeakRPS, 1)

	dec.RecommendedMinInstances = scaler.ClampMinInstances(dec.RecommendedMinInstances)

	// Hard confidence gate (GEMINI.md Section 3.2).
	if dec.ConfidenceScore < scaler.MinConfidenceThreshold {
		dec.ActionRequired = false
	}

	// Filter lock channels strictly against the contract enum.
	filtered := make([]string, 0, len(dec.LockChannels))
	seen := make(map[string]bool)
	for _, ch := range dec.LockChannels {
		norm := strings.ToLower(strings.TrimSpace(ch))
		if allowedLockChannels[norm] && !seen[norm] {
			seen[norm] = true
			filtered = append(filtered, norm)
		}
	}
	if len(filtered) == 0 && dec.LockExternalInventory {
		filtered = []string{"amazon", "flipkart"}
	}
	dec.LockChannels = filtered

	dec.Reasoning = truncateRunes(strings.TrimSpace(dec.Reasoning), 500)
	return dec
}

type vertexGenerateRequest struct {
	SystemInstruction *vertexContent        `json:"systemInstruction,omitempty"`
	Contents          []vertexContent       `json:"contents"`
	GenerationConfig  vertexGenConfig       `json:"generationConfig"`
}

type vertexContent struct {
	Role  string       `json:"role,omitempty"`
	Parts []vertexPart `json:"parts"`
}

type vertexPart struct {
	Text string `json:"text"`
}

type vertexGenConfig struct {
	Temperature      float64                `json:"temperature"`
	ResponseMimeType string                 `json:"responseMimeType"`
	ResponseSchema   map[string]interface{} `json:"responseSchema,omitempty"`
}

type vertexGenerateResponse struct {
	Candidates []struct {
		Content vertexContent `json:"content"`
	} `json:"candidates"`
}

func (c *VertexAIClient) endpointURL() (string, error) {
	if c.projectID == "" && c.apiKey == "" {
		return "", errors.New("vertex AI project ID is required when using ADC/Workload Identity")
	}
	if c.projectID != "" {
		return fmt.Sprintf(
			"%s/v1/projects/%s/locations/%s/publishers/google/models/%s:generateContent",
			c.baseURL, c.projectID, c.region, c.model,
		), nil
	}
	// Fallback direct endpoint when only an explicit API key override is supplied.
	return fmt.Sprintf("%s/v1beta/models/%s:generateContent", c.baseURL, c.model), nil
}

// GenerateStructuredText invokes Gemini with responseMimeType="application/json" and returns the
// raw JSON text from the first candidate. Bounded by the client timeout (<= 1800ms).
func (c *VertexAIClient) GenerateStructuredText(
	parentCtx context.Context,
	systemPrompt string,
	userPrompt string,
	responseSchema map[string]interface{},
) (string, error) {
	endpoint, err := c.endpointURL()
	if err != nil {
		return "", err
	}

	ctx, cancel := context.WithTimeout(parentCtx, c.timeout)
	defer cancel()

	reqBody := vertexGenerateRequest{
		Contents: []vertexContent{
			{
				Role:  "user",
				Parts: []vertexPart{{Text: userPrompt}},
			},
		},
		GenerationConfig: vertexGenConfig{
			Temperature:      0.1,
			ResponseMimeType: "application/json",
			ResponseSchema:   responseSchema,
		},
	}
	if strings.TrimSpace(systemPrompt) != "" {
		reqBody.SystemInstruction = &vertexContent{
			Parts: []vertexPart{{Text: systemPrompt}},
		}
	}

	payload, err := json.Marshal(reqBody)
	if err != nil {
		return "", fmt.Errorf("marshal vertex request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return "", fmt.Errorf("build vertex request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	if c.tokenProvider != nil {
		token, err := c.tokenProvider.Token(ctx)
		if err != nil {
			return "", fmt.Errorf("acquire vertex auth token: %w", err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
	} else if c.apiKey != "" {
		req.Header.Set("x-goog-api-key", c.apiKey)
	} else {
		return "", errors.New("vertex AI requires a TokenProvider (ADC/Workload Identity) or APIKey")
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("vertex AI request failed: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", fmt.Errorf("read vertex AI response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("vertex AI returned HTTP %d: %s", resp.StatusCode, truncateRunes(string(body), 240))
	}

	var parsed vertexGenerateResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return "", fmt.Errorf("decode vertex AI envelope: %w", err)
	}
	if len(parsed.Candidates) == 0 || len(parsed.Candidates[0].Content.Parts) == 0 {
		return "", errors.New("vertex AI returned empty candidates")
	}
	text := strings.TrimSpace(parsed.Candidates[0].Content.Parts[0].Text)
	if text == "" {
		return "", errors.New("vertex AI returned empty text part")
	}
	return text, nil
}

// Evaluate correlates the live telemetry window with the sub-100ms statistical forecast via
// Vertex AI Gemini Structured Output Mode and sanitizes the output against all guardrails.
func (c *VertexAIClient) Evaluate(
	ctx context.Context,
	w TelemetryWindow,
	forecast ForecastResult,
) (scaler.AgentDecision, error) {
	systemPrompt := "You are PulseGuard, a cloud resilience and e-commerce inventory guardrail agent. " +
		"Correlate sliding-window API telemetry with the statistical forecast. " +
		"Return STRICT JSON matching the schema. " +
		"Hard rules: 1 <= recommended_min_instances <= 15; action_required MUST be false if confidence_score < 0.85; " +
		"lock_channels only from [amazon, flipkart, myntra, ondc, all]; reasoning <= 500 chars."

	promptPayload := map[string]interface{}{
		"telemetry": w,
		"forecast":  forecast,
	}
	promptBytes, err := json.Marshal(promptPayload)
	if err != nil {
		return scaler.AgentDecision{}, err
	}

	rawJSON, err := c.GenerateStructuredText(ctx, systemPrompt, string(promptBytes), VertexDecisionResponseSchema())
	if err != nil {
		return scaler.AgentDecision{}, err
	}

	var dec scaler.AgentDecision
	if err := json.Unmarshal([]byte(rawJSON), &dec); err != nil {
		return scaler.AgentDecision{}, fmt.Errorf("vertex AI returned invalid decision JSON: %w", err)
	}
	return SanitizeDecision(dec), nil
}
