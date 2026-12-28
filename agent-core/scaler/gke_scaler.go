package scaler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

const (
	GKEBackendHPA          = "hpa"
	GKEBackendKEDA         = "keda"
	defaultKubeAPIServer   = "https://kubernetes.default.svc"
	defaultKubeSATokenPath = "/var/run/secrets/kubernetes.io/serviceaccount/token"
)

// KubeFileTokenProvider implements TokenProvider by reading an in-cluster Kubernetes
// ServiceAccount bearer token file (zero external dependencies).
type KubeFileTokenProvider struct {
	tokenPath string
	projectID string
}

// NewKubeFileTokenProvider creates a provider reading from tokenPath.
func NewKubeFileTokenProvider(tokenPath, projectID string) *KubeFileTokenProvider {
	if strings.TrimSpace(tokenPath) == "" {
		tokenPath = defaultKubeSATokenPath
	}
	return &KubeFileTokenProvider{
		tokenPath: strings.TrimSpace(tokenPath),
		projectID: strings.TrimSpace(projectID),
	}
}

// Token reads and returns the trimmed ServiceAccount bearer token.
func (p *KubeFileTokenProvider) Token(_ context.Context) (string, error) {
	data, err := os.ReadFile(p.tokenPath)
	if err != nil {
		return "", fmt.Errorf("read kubernetes SA token %s: %w", p.tokenPath, err)
	}
	tok := strings.TrimSpace(string(data))
	if tok == "" {
		return "", fmt.Errorf("kubernetes SA token file %s is empty", p.tokenPath)
	}
	return tok, nil
}

// ProjectID returns the configured GCP project ID (if any).
func (p *KubeFileTokenProvider) ProjectID() string { return p.projectID }

// AuthMode returns "k8s_service_account".
func (p *KubeFileTokenProvider) AuthMode() string { return "k8s_service_account" }

// GKEConfig configures the GKEScaler actuator for Kubernetes HPA v2 or KEDA ScaledObject.
type GKEConfig struct {
	APIServer          string
	Namespace          string
	TargetName         string
	Backend            string // "hpa" (autoscaling/v2) | "keda" (keda.sh/v1alpha1)
	ProjectID          string
	Region             string
	DryRun             bool
	LiveScale          bool // Mandatory opt-in guard: must be true (with DryRun=false) to patch Kubernetes API.
	MaxReplicasCeiling int  // Optional ceiling clamped strictly <= 30.
	TokenProvider      TokenProvider
	SATokenPath        string
	KillSwitch         KillSwitch
	AuditLogger        AuditLogger
	MockStoreURL       string
	Timeout            time.Duration
	HTTPClient         *http.Client
}

// GKEScaler proactively patches Kubernetes HPA v2 or KEDA ScaledObject resources
// while enforcing all PulseGuard deterministic guardrails, kill switch, and audit logging.
type GKEScaler struct {
	apiServer          string
	namespace          string
	targetName         string
	backend            string
	projectID          string
	region             string
	dryRun             bool
	liveScale          bool
	maxReplicasCeiling int
	tokenProvider      TokenProvider
	saTokenPath        string
	killSwitch         KillSwitch
	auditLogger        AuditLogger
	mockStoreURL       string
	httpClient         *http.Client

	mu         sync.RWMutex
	currentMin int
}

// NewGKEScaler initializes a GKEScaler implementing Actuator.
func NewGKEScaler(cfg GKEConfig) *GKEScaler {
	if cfg.Timeout <= 0 {
		cfg.Timeout = HardWatchdogTimeout
	}
	if strings.TrimSpace(cfg.APIServer) == "" {
		cfg.APIServer = defaultKubeAPIServer
	}
	if strings.TrimSpace(cfg.Namespace) == "" {
		cfg.Namespace = "default"
	}
	backend := strings.ToLower(strings.TrimSpace(cfg.Backend))
	if backend != GKEBackendKEDA {
		backend = GKEBackendHPA
	}
	if strings.TrimSpace(cfg.MockStoreURL) == "" {
		cfg.MockStoreURL = "http://localhost:8000"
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

	return &GKEScaler{
		apiServer:          strings.TrimRight(strings.TrimSpace(cfg.APIServer), "/"),
		namespace:          strings.TrimSpace(cfg.Namespace),
		targetName:         strings.TrimSpace(cfg.TargetName),
		backend:            backend,
		projectID:          strings.TrimSpace(cfg.ProjectID),
		region:             strings.TrimSpace(cfg.Region),
		dryRun:             cfg.DryRun,
		liveScale:          cfg.LiveScale,
		maxReplicasCeiling: ClampMaxReplicasCeiling(cfg.MaxReplicasCeiling),
		tokenProvider:      cfg.TokenProvider,
		saTokenPath:        strings.TrimSpace(cfg.SATokenPath),
		killSwitch:         ks,
		auditLogger:        al,
		mockStoreURL:       strings.TrimRight(strings.TrimSpace(cfg.MockStoreURL), "/"),
		httpClient:         httpClient,
		currentMin:         HardMinInstances,
	}
}

// CurrentMinInstances returns the currently tracked minimum replica count.
func (g *GKEScaler) CurrentMinInstances() int {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.currentMin
}

// TargetServiceName returns the target HPA or ScaledObject name.
func (g *GKEScaler) TargetServiceName() string {
	return g.targetName
}

// KillSwitch returns the scaler's active kill switch.
func (g *GKEScaler) KillSwitch() KillSwitch {
	return g.killSwitch
}

// AuditLogger returns the scaler's immutable audit logger.
func (g *GKEScaler) AuditLogger() AuditLogger {
	return g.auditLogger
}

func (g *GKEScaler) getOrInitTokenProvider() TokenProvider {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.tokenProvider == nil {
		g.tokenProvider = NewKubeFileTokenProvider(g.saTokenPath, g.projectID)
	}
	return g.tokenProvider
}

func (g *GKEScaler) recordAudit(action, status string, prevMin, targetMin int, confidence float64, failsafe bool, reasoning string) {
	if g.auditLogger == nil {
		return
	}
	mode := "dry_run"
	if g.liveScale && !g.dryRun {
		mode = "live"
	}
	if _, err := g.auditLogger.Record(AuditEvent{
		Actor:           "pulseguard-gke-" + g.backend,
		TargetService:   g.targetName,
		ProjectID:       g.projectID,
		Region:          g.region,
		Mode:            mode,
		Action:          action,
		PreviousMin:     prevMin,
		TargetMin:       targetMin,
		ConfidenceScore: confidence,
		Status:          status,
		FailsafeEngaged: failsafe,
		Reasoning:       reasoning,
	}); err != nil {
		log.Printf("[GKEScaler] Failed to write immutable audit event: %v", err)
	}
}

// ApplyDecision enforces all deterministic guardrails and optionally merge-patches HPA/KEDA.
func (g *GKEScaler) ApplyDecision(ctx context.Context, decision AgentDecision) ScalingResult {
	start := time.Now()
	prevMin := g.CurrentMinInstances()

	// 0. Instant Manual Kill Switch
	if g.killSwitch != nil {
		if engaged, reason := g.killSwitch.IsEngaged(); engaged {
			status := "KILL_SWITCH_ENGAGED: Native Autoscaler Active"
			g.recordAudit("KILL_SWITCH", status, prevMin, prevMin, decision.ConfidenceScore, true, reason)
			return ScalingResult{
				Timestamp:       time.Now().UTC(),
				Status:          status,
				TargetService:   g.targetName,
				MinInstances:    prevMin,
				PreviousMin:     prevMin,
				ExecutionMs:     time.Since(start).Milliseconds(),
				Reasoning:       reason,
				FailsafeEngaged: true,
			}
		}
	}

	// 1. Confidence Gate (>= 0.85)
	if decision.ConfidenceScore < MinConfidenceThreshold {
		reason := fmt.Sprintf("Confidence score %.2f is below non-negotiable threshold %.2f", decision.ConfidenceScore, MinConfidenceThreshold)
		g.recordAudit("HOLD", "IGNORED_LOW_CONFIDENCE", prevMin, prevMin, decision.ConfidenceScore, false, reason)
		return ScalingResult{
			Timestamp:       time.Now().UTC(),
			Status:          "IGNORED_LOW_CONFIDENCE",
			TargetService:   g.targetName,
			MinInstances:    prevMin,
			PreviousMin:     prevMin,
			ExecutionMs:     time.Since(start).Milliseconds(),
			Reasoning:       reason,
			FailsafeEngaged: false,
		}
	}

	// 2. Action Required check
	if !decision.ActionRequired {
		g.recordAudit("HOLD", "NO_ACTION_REQUIRED", prevMin, prevMin, decision.ConfidenceScore, false, decision.Reasoning)
		return ScalingResult{
			Timestamp:       time.Now().UTC(),
			Status:          "NO_ACTION_REQUIRED",
			TargetService:   g.targetName,
			MinInstances:    prevMin,
			PreviousMin:     prevMin,
			ExecutionMs:     time.Since(start).Milliseconds(),
			Reasoning:       decision.Reasoning,
			FailsafeEngaged: false,
		}
	}

	// 3. Clamp min replicas strictly between 1 and 15
	targetReplicas := ClampMinInstances(decision.RecommendedMinInstances)

	action := "HOLD"
	if targetReplicas > prevMin {
		action = "SCALE_UP"
	} else if targetReplicas < prevMin {
		action = "SCALE_DOWN"
	}

	// 4. Optional idempotent UUIDv4 inventory lock
	if decision.LockExternalInventory {
		go g.triggerInventoryLock(decision)
	}

	// 5. Dry-run vs guarded opt-in live Kubernetes API merge-patch
	liveConfigured := g.liveScale && !g.dryRun && g.apiServer != "" && g.namespace != "" && g.targetName != ""
	if !liveConfigured {
		g.mu.Lock()
		g.currentMin = targetReplicas
		g.mu.Unlock()

		log.Printf("[GKEScaler:%s] [DRY RUN] Scaled %s/%s: minReplicas %d -> %d (liveScale=%v)",
			g.backend, g.namespace, g.targetName, prevMin, targetReplicas, g.liveScale)
		g.recordAudit(action, "APPLIED", prevMin, targetReplicas, decision.ConfidenceScore, false, decision.Reasoning)

		return ScalingResult{
			Timestamp:       time.Now().UTC(),
			Status:          "APPLIED",
			TargetService:   g.targetName,
			MinInstances:    targetReplicas,
			PreviousMin:     prevMin,
			ExecutionMs:     time.Since(start).Milliseconds(),
			Reasoning:       decision.Reasoning,
			FailsafeEngaged: false,
		}
	}

	if err := g.patchKubernetesResource(ctx, targetReplicas); err != nil {
		reason := fmt.Sprintf("GKE %s patch error: %v", strings.ToUpper(g.backend), err)
		log.Printf("[GKEScaler:%s] %s. Engaging native autoscaler.", g.backend, reason)
		g.recordAudit(action, "FAILSAFE_ENGAGED: Native Autoscaler Active", prevMin, prevMin, decision.ConfidenceScore, true, reason)
		return ScalingResult{
			Timestamp:       time.Now().UTC(),
			Status:          "FAILSAFE_ENGAGED: Native Autoscaler Active",
			TargetService:   g.targetName,
			MinInstances:    prevMin,
			PreviousMin:     prevMin,
			ExecutionMs:     time.Since(start).Milliseconds(),
			Reasoning:       reason,
			FailsafeEngaged: true,
		}
	}

	g.mu.Lock()
	g.currentMin = targetReplicas
	g.mu.Unlock()
	g.recordAudit(action, "APPLIED", prevMin, targetReplicas, decision.ConfidenceScore, false, decision.Reasoning)

	return ScalingResult{
		Timestamp:       time.Now().UTC(),
		Status:          "APPLIED",
		TargetService:   g.targetName,
		MinInstances:    targetReplicas,
		PreviousMin:     prevMin,
		ExecutionMs:     time.Since(start).Milliseconds(),
		Reasoning:       decision.Reasoning,
		FailsafeEngaged: false,
	}
}

func (g *GKEScaler) patchKubernetesResource(ctx context.Context, minReplicas int) error {
	clampedMin := ClampMinInstances(minReplicas)
	provider := g.getOrInitTokenProvider()
	if provider == nil {
		return errors.New("kubernetes token provider not configured")
	}
	token, err := provider.Token(ctx)
	if err != nil {
		return fmt.Errorf("kubernetes auth error (%s): %w", provider.AuthMode(), err)
	}

	var apiURL string
	spec := make(map[string]interface{})

	if g.backend == GKEBackendKEDA {
		apiURL = fmt.Sprintf("%s/apis/keda.sh/v1alpha1/namespaces/%s/scaledobjects/%s",
			g.apiServer, g.namespace, g.targetName)
		spec["minReplicaCount"] = clampedMin
		if g.maxReplicasCeiling > 0 {
			spec["maxReplicaCount"] = g.maxReplicasCeiling
		}
	} else {
		apiURL = fmt.Sprintf("%s/apis/autoscaling/v2/namespaces/%s/horizontalpodautoscalers/%s",
			g.apiServer, g.namespace, g.targetName)
		spec["minReplicas"] = clampedMin
		if g.maxReplicasCeiling > 0 {
			spec["maxReplicas"] = g.maxReplicasCeiling
		}
	}

	body, err := json.Marshal(map[string]interface{}{"spec": spec})
	if err != nil {
		return err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPatch, apiURL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/merge-patch+json")

	resp, err := g.httpClient.Do(req)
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

func (g *GKEScaler) triggerInventoryLock(decision AgentDecision) {
	channels := decision.LockChannels
	if len(channels) == 0 {
		channels = []string{"all"}
	}
	lockReq := InventoryLockPayload{
		IdempotencyKey:       GenerateUUIDv4(),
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
	targetURL := fmt.Sprintf("%s/api/inventory/lock", g.mockStoreURL)
	ctx, cancel := context.WithTimeout(context.Background(), 1*time.Second)
	defer cancel()

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(data))
	if err != nil {
		return
	}
	httpReq.Header.Set("Content-Type", "application/json")
	resp, err := g.httpClient.Do(httpReq)
	if err != nil {
		log.Printf("[GKEScaler] Inventory lock call failed: %v", err)
		return
	}
	defer resp.Body.Close()
}
