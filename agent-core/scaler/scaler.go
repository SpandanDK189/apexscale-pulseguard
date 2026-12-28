package scaler

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	HardMinInstances       = 1
	HardMaxInstances       = 15
	HardCeilingMaxInstance = 30
	MinConfidenceThreshold = 0.85
	defaultCloudRunBaseURL = "https://run.googleapis.com"
)

// CloudRunScaler handles scaling mutations with deterministic guardrails.
type CloudRunScaler struct {
	projectID       string
	region          string
	serviceName     string
	dryRun          bool
	liveScale       bool
	cloudRunBaseURL string
	tokenProvider   TokenProvider
	killSwitch      KillSwitch
	auditLogger     AuditLogger
	httpClient      *http.Client
	mu              sync.RWMutex
	currentMin      int
	mockStoreURL    string
}

// Config configures the CloudRunScaler.
type Config struct {
	ProjectID       string
	Region          string
	ServiceName     string
	DryRun          bool
	LiveScale       bool // Mandatory opt-in guard: must be true (with DryRun=false) to call Cloud Run Admin API v2.
	CloudRunBaseURL string
	TokenProvider   TokenProvider
	KillSwitch      KillSwitch
	AuditLogger     AuditLogger
	MockStoreURL    string
	Timeout         time.Duration
	HTTPClient      *http.Client
}

// NewCloudRunScaler returns a new instance of the scaler.
func NewCloudRunScaler(cfg Config) *CloudRunScaler {
	if cfg.Timeout <= 0 {
		cfg.Timeout = 2000 * time.Millisecond
	}
	if cfg.MockStoreURL == "" {
		cfg.MockStoreURL = "http://localhost:8000"
	}
	if cfg.CloudRunBaseURL == "" {
		cfg.CloudRunBaseURL = defaultCloudRunBaseURL
	}
	httpClient := cfg.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: cfg.Timeout}
	}
	ks := cfg.KillSwitch
	if ks == nil {
		ks = NewAtomicKillSwitchFromEnv()
	}
	al := cfg.AuditLogger
	if al == nil {
		al = NewImmutableAuditLogger("", 500)
	}

	return &CloudRunScaler{
		projectID:       strings.TrimSpace(cfg.ProjectID),
		region:          strings.TrimSpace(cfg.Region),
		serviceName:     strings.TrimSpace(cfg.ServiceName),
		dryRun:          cfg.DryRun,
		liveScale:       cfg.LiveScale,
		cloudRunBaseURL: strings.TrimRight(cfg.CloudRunBaseURL, "/"),
		tokenProvider:   cfg.TokenProvider,
		killSwitch:      ks,
		auditLogger:     al,
		mockStoreURL:    strings.TrimRight(cfg.MockStoreURL, "/"),
		currentMin:      1,
		httpClient:      httpClient,
	}
}

// KillSwitch returns the scaler's active kill switch.
func (s *CloudRunScaler) KillSwitch() KillSwitch {
	return s.killSwitch
}

// AuditLogger returns the scaler's immutable audit logger.
func (s *CloudRunScaler) AuditLogger() AuditLogger {
	return s.auditLogger
}

func (s *CloudRunScaler) recordAudit(action, status string, prevMin, targetMin int, confidence float64, failsafe bool, reasoning string) {
	if s.auditLogger == nil {
		return
	}
	mode := "dry_run"
	if s.liveScale && !s.dryRun {
		mode = "live"
	}
	if _, err := s.auditLogger.Record(AuditEvent{
		TargetService:   s.serviceName,
		ProjectID:       s.projectID,
		Region:          s.region,
		Mode:            mode,
		Action:          action,
		PreviousMin:     prevMin,
		TargetMin:       targetMin,
		ConfidenceScore: confidence,
		Status:          status,
		FailsafeEngaged: failsafe,
		Reasoning:       reasoning,
	}); err != nil {
		log.Printf("[CloudRunScaler] Failed to write immutable audit event: %v", err)
	}
}

// CurrentMinInstances returns the currently tracked min_instances allocation thread-safely.
func (s *CloudRunScaler) CurrentMinInstances() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.currentMin
}

// TargetServiceName returns the configured Cloud Run service name.
func (s *CloudRunScaler) TargetServiceName() string {
	return s.serviceName
}

// ClampMinInstances enforces non-negotiable instance limits (1 <= min <= 15).
func ClampMinInstances(target int) int {
	if target < HardMinInstances {
		return HardMinInstances
	}
	if target > HardMaxInstances {
		return HardMaxInstances
	}
	return target
}

// GenerateUUIDv4 returns an RFC 4122 version 4 UUID using crypto/rand.
func GenerateUUIDv4() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("00000000-0000-4000-8000-%012x", time.Now().UnixNano()&0xffffffffffff)
	}
	b[6] = (b[6] & 0x0f) | 0x40 // Version 4
	b[8] = (b[8] & 0x3f) | 0x80 // Variant RFC 4122
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
		b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func generateUUIDv4() string {
	return GenerateUUIDv4()
}

func (s *CloudRunScaler) getOrInitTokenProvider(ctx context.Context) TokenProvider {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.tokenProvider == nil {
		s.tokenProvider = NewADCTokenProvider(ctx, ADCConfig{
			Scope:     defaultCloudPlatformScope,
			ProjectID: s.projectID,
		})
	}
	return s.tokenProvider
}

// ApplyDecision applies the agent decision with all guardrails and bounds checks.
func (s *CloudRunScaler) ApplyDecision(ctx context.Context, decision AgentDecision) ScalingResult {
	start := time.Now()
	prevMin := s.CurrentMinInstances()

	// 0. Guardrail: Instant Manual Kill Switch (highest priority)
	if s.killSwitch != nil {
		if engaged, reason := s.killSwitch.IsEngaged(); engaged {
			status := "KILL_SWITCH_ENGAGED: Native Autoscaler Active"
			s.recordAudit("KILL_SWITCH", status, prevMin, prevMin, decision.ConfidenceScore, true, reason)
			return ScalingResult{
				Timestamp:       time.Now().UTC(),
				Status:          status,
				TargetService:   s.serviceName,
				MinInstances:    prevMin,
				PreviousMin:     prevMin,
				ExecutionMs:     time.Since(start).Milliseconds(),
				Reasoning:       reason,
				FailsafeEngaged: true,
			}
		}
	}

	// 1. Guardrail: Confidence Gate
	if decision.ConfidenceScore < MinConfidenceThreshold {
		reason := fmt.Sprintf("Confidence score %.2f is below non-negotiable threshold %.2f", decision.ConfidenceScore, MinConfidenceThreshold)
		s.recordAudit("HOLD", "IGNORED_LOW_CONFIDENCE", prevMin, prevMin, decision.ConfidenceScore, false, reason)
		return ScalingResult{
			Timestamp:       time.Now().UTC(),
			Status:          "IGNORED_LOW_CONFIDENCE",
			TargetService:   s.serviceName,
			MinInstances:    prevMin,
			PreviousMin:     prevMin,
			ExecutionMs:     time.Since(start).Milliseconds(),
			Reasoning:       reason,
			FailsafeEngaged: false,
		}
	}

	// 2. Guardrail: Action Required check
	if !decision.ActionRequired {
		s.recordAudit("HOLD", "NO_ACTION_REQUIRED", prevMin, prevMin, decision.ConfidenceScore, false, decision.Reasoning)
		return ScalingResult{
			Timestamp:       time.Now().UTC(),
			Status:          "NO_ACTION_REQUIRED",
			TargetService:   s.serviceName,
			MinInstances:    prevMin,
			PreviousMin:     prevMin,
			ExecutionMs:     time.Since(start).Milliseconds(),
			Reasoning:       decision.Reasoning,
			FailsafeEngaged: false,
		}
	}

	// 3. Guardrail: Clamp min_instances strictly between 1 and 15
	targetInstances := ClampMinInstances(decision.RecommendedMinInstances)

	action := "HOLD"
	if targetInstances > prevMin {
		action = "SCALE_UP"
	} else if targetInstances < prevMin {
		action = "SCALE_DOWN"
	}

	// 4. Optionally trigger multi-channel inventory lock
	if decision.LockExternalInventory {
		go s.triggerInventoryLock(decision)
	}

	// 5. Execute scaling mutation (guarded opt-in live Cloud Run Admin API v2 or DryRun)
	liveConfigured := s.liveScale && !s.dryRun && s.projectID != "" && s.region != "" && s.serviceName != ""
	if !liveConfigured {
		s.mu.Lock()
		s.currentMin = targetInstances
		s.mu.Unlock()

		log.Printf("[CloudRunScaler] [DRY RUN] Scaled %s: min_instances %d -> %d (liveScale=%v, Reason: %s)",
			s.serviceName, prevMin, targetInstances, s.liveScale, decision.Reasoning)
		s.recordAudit(action, "APPLIED", prevMin, targetInstances, decision.ConfidenceScore, false, decision.Reasoning)

		return ScalingResult{
			Timestamp:       time.Now().UTC(),
			Status:          "APPLIED",
			TargetService:   s.serviceName,
			MinInstances:    targetInstances,
			PreviousMin:     prevMin,
			ExecutionMs:     time.Since(start).Milliseconds(),
			Reasoning:       decision.Reasoning,
			FailsafeEngaged: false,
		}
	}

	// Live Google Cloud Run Admin API v2 PATCH call
	if err := s.patchCloudRunService(ctx, targetInstances); err != nil {
		reason := fmt.Sprintf("Cloud Run Admin API error: %v", err)
		log.Printf("[CloudRunScaler] Cloud Run API patch error: %v. Engaging native autoscaler.", err)
		s.recordAudit(action, "FAILSAFE_ENGAGED: Native Autoscaler Active", prevMin, prevMin, decision.ConfidenceScore, true, reason)
		return ScalingResult{
			Timestamp:       time.Now().UTC(),
			Status:          "FAILSAFE_ENGAGED: Native Autoscaler Active",
			TargetService:   s.serviceName,
			MinInstances:    prevMin,
			PreviousMin:     prevMin,
			ExecutionMs:     time.Since(start).Milliseconds(),
			Reasoning:       reason,
			FailsafeEngaged: true,
		}
	}

	s.mu.Lock()
	s.currentMin = targetInstances
	s.mu.Unlock()
	s.recordAudit(action, "APPLIED", prevMin, targetInstances, decision.ConfidenceScore, false, decision.Reasoning)

	return ScalingResult{
		Timestamp:       time.Now().UTC(),
		Status:          "APPLIED",
		TargetService:   s.serviceName,
		MinInstances:    targetInstances,
		PreviousMin:     prevMin,
		ExecutionMs:     time.Since(start).Milliseconds(),
		Reasoning:       decision.Reasoning,
		FailsafeEngaged: false,
	}
}

func (s *CloudRunScaler) patchCloudRunService(ctx context.Context, minInstances int) error {
	clamped := ClampMinInstances(minInstances)

	provider := s.getOrInitTokenProvider(ctx)
	if provider == nil {
		return errors.New("GCP token provider not configured")
	}
	token, err := provider.Token(ctx)
	if err != nil {
		return fmt.Errorf("GCP auth error (%s): %w", provider.AuthMode(), err)
	}

	apiURL := fmt.Sprintf("%s/v2/projects/%s/locations/%s/services/%s?updateMask=template.scaling.minInstanceCount",
		s.cloudRunBaseURL, s.projectID, s.region, s.serviceName)

	payload := map[string]interface{}{
		"template": map[string]interface{}{
			"scaling": map[string]interface{}{
				"minInstanceCount": clamped,
			},
		},
	}

	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPatch, apiURL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")

	resp, err := s.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		respBytes, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("API response %d: %s", resp.StatusCode, string(respBytes))
	}

	return nil
}

func (s *CloudRunScaler) triggerInventoryLock(decision AgentDecision) {
	channels := decision.LockChannels
	if len(channels) == 0 {
		channels = []string{"all"}
	}

	lockReq := InventoryLockPayload{
		IdempotencyKey:       generateUUIDv4(),
		SKU:                  "PROD-FLASH-001",
		SafetyStockLockUnits: 20,
		Channels:             channels,
		Reason:               decision.Reasoning,
		Timestamp:            time.Now().UTC().Format(time.RFC3339),
	}

	data, err := json.Marshal(lockReq)
	if err != nil {
		return
	}

	targetURL := fmt.Sprintf("%s/api/inventory/lock", s.mockStoreURL)
	ctx, cancel := context.WithTimeout(context.Background(), 1*time.Second)
	defer cancel()

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(data))
	if err != nil {
		return
	}
	httpReq.Header.Set("Content-Type", "application/json")

	resp, err := s.httpClient.Do(httpReq)
	if err != nil {
		log.Printf("[CloudRunScaler] Inventory lock call failed: %v", err)
		return
	}
	defer resp.Body.Close()
	log.Printf("[CloudRunScaler] Inventory lock dispatched successfully (key=%s, channels=%v)", lockReq.IdempotencyKey, channels)
}
