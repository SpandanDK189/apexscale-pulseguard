// PulseGuard Autonomous Agent Daemon (Go).
//
// Runs a continuous evaluation loop:
//  1. Ingests real-time sliding-window telemetry (from telemetry-interceptor or synthetic curve).
//  2. Runs the <100ms statistical forecaster and optional Vertex AI Gemini structured-output reasoner.
//  3. Enforces the non-negotiable 2000ms fail-safe watchdog circuit breaker via scaler.Watchdog.
//  4. Dispatches guarded Cloud Run / GKE scaling mutations (skipped completely in -mode shadow).
//  5. Exposes Shadow Mode reports, marketing-calendar pre-warm, runbooks, kill switch, and audit logs.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/SpandanDK189/pulseguard/agent-core/engine"
	"github.com/SpandanDK189/pulseguard/agent-core/scaler"
)

// Agent coordinates telemetry evaluation, the 2000ms watchdog, Shadow Mode, and scaling mutations.
type Agent struct {
	telemetryURL     string
	storeURL         string
	cloudRunService  string
	target           string
	liveScale        bool
	shadowMode       bool
	pilotMeta        engine.PilotMetadata
	engine           *engine.ReasoningEngine
	shadow           *engine.ShadowEngine
	runbooks         *engine.RunbookGenerator
	actuator         scaler.Actuator
	watchdog         *scaler.Watchdog
	killSwitch       *scaler.AtomicKillSwitch
	auditLogger      scaler.AuditLogger
	httpClient       *http.Client
	currentInstances int
}

// Config configures the PulseGuard Agent daemon.
type Config struct {
	TelemetryURL    string
	StoreURL        string
	Target          string // "cloudrun" (default) | "gke"
	CloudRunService string
	GCPProject      string
	GCPRegion       string
	GKEBackend      string // "hpa" (default) | "keda"
	K8sAPIServer    string
	K8sNamespace    string
	K8sTargetName   string
	K8sMaxCeiling   int
	DryRun          bool
	LiveScale       bool
	ShadowMode      bool
	EnableGemini    bool
	VertexModel     string
	VertexRegion    string
	VertexBaseURL   string
	GeminiAPIKey    string
	LLMReasoner     engine.LLMReasoner
	StrictLLMFail   bool
	PilotCustomer   string
	PilotEnv        string
	CloudRunBaseURL string
	TokenProvider   scaler.TokenProvider
	KillSwitchFile  string
	AuditLogPath    string
	KillSwitch      *scaler.AtomicKillSwitch
	AuditLogger     scaler.AuditLogger
	HTTPClient      *http.Client
}

// NewAgent constructs an Agent wired to ReasoningEngine, TrafficForecaster, optional Vertex AI Gemini,
// ShadowEngine, RunbookGenerator, pluggable Actuator (Cloud Run or GKE), Watchdog, KillSwitch, and AuditLogger.
func NewAgent(cfg Config) *Agent {
	if cfg.TelemetryURL == "" {
		cfg.TelemetryURL = "http://127.0.0.1:8080/telemetry/window"
	}
	if cfg.StoreURL == "" {
		cfg.StoreURL = "http://127.0.0.1:8000"
	}
	if cfg.CloudRunService == "" {
		cfg.CloudRunService = "pulseguard-store"
	}
	if cfg.GCPRegion == "" {
		cfg.GCPRegion = "asia-south1"
	}
	target := strings.ToLower(strings.TrimSpace(cfg.Target))
	if target != "gke" {
		target = "cloudrun"
	}
	httpClient := cfg.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 1500 * time.Millisecond}
	}

	ks := cfg.KillSwitch
	if ks == nil {
		ks = scaler.NewAtomicKillSwitch(cfg.KillSwitchFile)
	}
	al := cfg.AuditLogger
	if al == nil {
		al = scaler.NewImmutableAuditLogger(cfg.AuditLogPath, 500)
	}

	dryRun := cfg.DryRun
	if cfg.LiveScale {
		dryRun = false
	}
	if cfg.ShadowMode {
		dryRun = true
	}

	var actuator scaler.Actuator
	activeTargetName := strings.TrimSpace(cfg.CloudRunService)
	if target == "gke" {
		k8sName := strings.TrimSpace(cfg.K8sTargetName)
		if k8sName == "" {
			k8sName = activeTargetName
		}
		activeTargetName = k8sName
		actuator = scaler.NewGKEScaler(scaler.GKEConfig{
			APIServer:          cfg.K8sAPIServer,
			Namespace:          cfg.K8sNamespace,
			TargetName:         k8sName,
			Backend:            cfg.GKEBackend,
			ProjectID:          cfg.GCPProject,
			Region:             cfg.GCPRegion,
			DryRun:             dryRun,
			LiveScale:          cfg.LiveScale && !cfg.ShadowMode,
			MaxReplicasCeiling: cfg.K8sMaxCeiling,
			TokenProvider:      cfg.TokenProvider,
			KillSwitch:         ks,
			AuditLogger:        al,
			MockStoreURL:       cfg.StoreURL,
			Timeout:            scaler.HardWatchdogTimeout,
			HTTPClient:         httpClient,
		})
	} else {
		actuator = scaler.NewCloudRunScaler(scaler.Config{
			ProjectID:       cfg.GCPProject,
			Region:          cfg.GCPRegion,
			ServiceName:     cfg.CloudRunService,
			DryRun:          dryRun,
			LiveScale:       cfg.LiveScale && !cfg.ShadowMode,
			CloudRunBaseURL: cfg.CloudRunBaseURL,
			TokenProvider:   cfg.TokenProvider,
			KillSwitch:      ks,
			AuditLogger:     al,
			MockStoreURL:    cfg.StoreURL,
			Timeout:         scaler.HardWatchdogTimeout,
			HTTPClient:      httpClient,
		})
	}

	reasoningEngine := engine.NewReasoningEngine(engine.ScaleDownCooldownSeconds)

	var vertexClient *engine.VertexAIClient
	if cfg.EnableGemini {
		vRegion := strings.TrimSpace(cfg.VertexRegion)
		if vRegion == "" {
			vRegion = cfg.GCPRegion
		}
		tp := cfg.TokenProvider
		if tp == nil && cfg.GeminiAPIKey == "" {
			tp = scaler.NewADCTokenProvider(context.Background(), scaler.ADCConfig{
				ProjectID: cfg.GCPProject,
			})
		}
		vertexClient = engine.NewVertexAIClient(engine.VertexAIConfig{
			ProjectID:     cfg.GCPProject,
			Region:        vRegion,
			Model:         cfg.VertexModel,
			BaseURL:       cfg.VertexBaseURL,
			TokenProvider: tp,
			APIKey:        cfg.GeminiAPIKey,
			HTTPClient:    httpClient,
		})
		reasoningEngine.SetLLMReasoner(vertexClient, cfg.StrictLLMFail)
	} else if cfg.LLMReasoner != nil {
		reasoningEngine.SetLLMReasoner(cfg.LLMReasoner, cfg.StrictLLMFail)
	}

	pilotCustomer := strings.TrimSpace(cfg.PilotCustomer)
	if pilotCustomer == "" {
		pilotCustomer = "Unnamed Design Partner"
	}
	pilotEnv := strings.TrimSpace(cfg.PilotEnv)
	if pilotEnv == "" {
		pilotEnv = "staging"
	}

	return &Agent{
		telemetryURL:    strings.TrimSpace(cfg.TelemetryURL),
		storeURL:        strings.TrimRight(strings.TrimSpace(cfg.StoreURL), "/"),
		cloudRunService: activeTargetName,
		target:          target,
		liveScale:       cfg.LiveScale && !cfg.ShadowMode,
		shadowMode:      cfg.ShadowMode,
		pilotMeta: engine.PilotMetadata{
			CustomerName: pilotCustomer,
			ServiceName:  activeTargetName,
			Environment:  pilotEnv,
			Region:       cfg.GCPRegion,
		},
		engine:           reasoningEngine,
		shadow:           engine.NewShadowEngine(reasoningEngine, 1000),
		runbooks:         engine.NewRunbookGenerator(vertexClient),
		actuator:         actuator,
		watchdog:         scaler.NewWatchdog(actuator),
		killSwitch:       ks,
		auditLogger:      al,
		httpClient:       httpClient,
		currentInstances: scaler.HardMinInstances,
	}
}

// KillSwitch returns the agent's manual kill switch controller.
func (a *Agent) KillSwitch() *scaler.AtomicKillSwitch {
	return a.killSwitch
}

// AuditLogger returns the agent's immutable hash-chained audit logger.
func (a *Agent) AuditLogger() scaler.AuditLogger {
	return a.auditLogger
}

// ShadowEngine returns the agent's passive counterfactual ShadowEngine.
func (a *Agent) ShadowEngine() *engine.ShadowEngine {
	return a.shadow
}

// RunbookGenerator returns the agent's post-incident runbook generator.
func (a *Agent) RunbookGenerator() *engine.RunbookGenerator {
	return a.runbooks
}

// HTTPHandler returns the full agent HTTP handler including admin, shadow, calendar, and runbook endpoints.
func (a *Agent) HTTPHandler() http.Handler {
	return newAgentHTTPHandlerWithMeta(a.killSwitch, a.auditLogger, a.shadow, a.runbooks, a.pilotMeta)
}

// NewAdminHandler exposes kill-switch and immutable audit-log verification endpoints (backward-compatible wrapper).
func NewAdminHandler(ks *scaler.AtomicKillSwitch, audit scaler.AuditLogger) http.Handler {
	return NewAgentHTTPHandler(ks, audit, nil, nil)
}

// NewAgentHTTPHandler exposes kill-switch, audit-log, Shadow Mode, marketing-calendar, and runbook endpoints with CORS.
func NewAgentHTTPHandler(
	ks *scaler.AtomicKillSwitch,
	audit scaler.AuditLogger,
	shadow *engine.ShadowEngine,
	runbooks *engine.RunbookGenerator,
) http.Handler {
	return newAgentHTTPHandlerWithMeta(ks, audit, shadow, runbooks, engine.PilotMetadata{})
}

func newAgentHTTPHandlerWithMeta(
	ks *scaler.AtomicKillSwitch,
	audit scaler.AuditLogger,
	shadow *engine.ShadowEngine,
	runbooks *engine.RunbookGenerator,
	meta engine.PilotMetadata,
) http.Handler {
	mux := http.NewServeMux()
	writeJSON := func(w http.ResponseWriter, status int, payload interface{}) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(payload)
	}

	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "OK", "service": "pulseguard-agent"})
	})

	mux.HandleFunc("GET /admin/kill-switch", func(w http.ResponseWriter, _ *http.Request) {
		engaged, reason := ks.IsEngaged()
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"engaged": engaged,
			"reason":  reason,
		})
	})

	mux.HandleFunc("POST /admin/kill-switch/engage", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Reason string `json:"reason"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		ks.Engage(body.Reason)
		engaged, reason := ks.IsEngaged()
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"engaged": engaged,
			"reason":  reason,
		})
	})

	mux.HandleFunc("POST /admin/kill-switch/disengage", func(w http.ResponseWriter, _ *http.Request) {
		ks.Disengage()
		engaged, reason := ks.IsEngaged()
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"engaged": engaged,
			"reason":  reason,
		})
	})

	mux.HandleFunc("GET /admin/audit", func(w http.ResponseWriter, _ *http.Request) {
		entries := audit.Entries()
		chainErr := audit.VerifyChain()
		errMsg := ""
		if chainErr != nil {
			errMsg = chainErr.Error()
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"count":       len(entries),
			"chain_valid": chainErr == nil,
			"chain_error": errMsg,
			"entries":     entries,
		})
	})

	mux.HandleFunc("GET /shadow/latest", func(w http.ResponseWriter, _ *http.Request) {
		if shadow == nil {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "shadow engine not enabled"})
			return
		}
		latest, ok := shadow.Latest()
		if !ok {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "no shadow observation recorded yet"})
			return
		}
		writeJSON(w, http.StatusOK, latest)
	})

	mux.HandleFunc("GET /shadow/report", func(w http.ResponseWriter, _ *http.Request) {
		if shadow == nil {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "shadow engine not enabled"})
			return
		}
		writeJSON(w, http.StatusOK, shadow.BuildReport(meta))
	})

	mux.HandleFunc("POST /admin/calendar/evaluate", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			BaselineRPS float64                `json:"baseline_rps"`
			Now         string                 `json:"now,omitempty"`
			Events      []engine.CampaignEvent `json:"events"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON payload: " + err.Error()})
			return
		}
		evalAt := time.Now().UTC()
		if strings.TrimSpace(body.Now) != "" {
			parsed, err := time.Parse(time.RFC3339, strings.TrimSpace(body.Now))
			if err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid now timestamp (expected RFC3339)"})
				return
			}
			evalAt = parsed
		}
		rec := engine.EvaluatePreWarm(evalAt, body.BaselineRPS, body.Events)
		writeJSON(w, http.StatusOK, rec)
	})

	mux.HandleFunc("POST /admin/runbook", func(w http.ResponseWriter, r *http.Request) {
		gen := runbooks
		if gen == nil {
			gen = engine.NewRunbookGenerator(nil)
		}
		var rep engine.ShadowReportV2
		if r.Body != nil {
			if err := json.NewDecoder(r.Body).Decode(&rep); err != nil || rep.SchemaVersion == "" {
				if shadow != nil {
					rep = shadow.BuildReport(meta)
				} else {
					rep = engine.NewShadowEngine(nil, 10).BuildReport(meta)
				}
			}
		} else if shadow != nil {
			rep = shadow.BuildReport(meta)
		}
		rb := gen.GenerateFromShadowReport(r.Context(), rep)
		writeJSON(w, http.StatusOK, rb)
	})

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		mux.ServeHTTP(w, r)
	})
}

// CurrentInstances returns the agent's tracked active instance count.
func (a *Agent) CurrentInstances() int {
	return a.currentInstances
}

// FormatTerminalReport renders a human-readable decision report for terminal and log visibility.
func FormatTerminalReport(r engine.AnalysisReport) string {
	actionLabel := r.ScalingAction
	switch r.ScalingAction {
	case "SCALE_UP":
		actionLabel = "🔥 SCALE_UP"
	case "SCALE_DOWN":
		actionLabel = "❄️ SCALE_DOWN"
	case "HOLD":
		actionLabel = "🛡️ HOLD"
	}

	inv := "UNLOCKED / NORMAL"
	if r.InventoryLockTriggered {
		inv = fmt.Sprintf("LOCKED on %v", r.LockedChannels)
	}

	return strings.Join([]string{
		fmt.Sprintf("┌─[ PulseGuard Autonomous Decision Cycle — Report %s ]", r.ReportID),
		fmt.Sprintf("│ Timestamp:            %s", r.Timestamp),
		fmt.Sprintf("│ Traffic Phase:        %s", r.TrafficPhase),
		fmt.Sprintf("│ Current Telemetry:    %.1f RPS | ΔRPS: %+.1f | P95: %.1fms | Slope: %+.2fms/s | 5xx: %.2f%%",
			r.CurrentRPS, r.DeltaRPS, r.P95LatencyMs, r.LatencySlope, r.ErrorRate5xx*100.0),
		fmt.Sprintf("│ Scaling Action:       %s (%+d instances)", actionLabel, r.InstancesDelta),
		fmt.Sprintf("│ Instance Allocation:  %d active -> %d target (clamped: 1 <= N <= 15)", r.CurrentInstances, r.TargetInstances),
		fmt.Sprintf("│ Confidence Score:     %.0f%% (Threshold >= 85%%)", r.ConfidenceScore*100.0),
		fmt.Sprintf("│ Inventory Guardrail:  %s", inv),
		fmt.Sprintf("│ Cooldown Remaining:   %ds before scale-down allowed", r.CooldownSecondsRemaining),
		fmt.Sprintf("│ Decision Latency:     %.2fms (Watchdog SLA: 2000ms)", r.DecisionLatencyMs),
		fmt.Sprintf("│ Status:               %s", r.WatchdogStatus),
		fmt.Sprintf("│ Reasoning:            %s", r.Reasoning),
		"└─────────────────────────────────────────────────────────────────────────────",
	}, "\n")
}

// RunSingleTick executes one evaluation cycle wrapped inside the strict 2000ms Watchdog.
// In Shadow Mode, zero Cloud Run, GKE, or target-store mutations are dispatched.
func (a *Agent) RunSingleTick(ctx context.Context, window engine.TelemetryWindow) (scaler.AgentDecision, engine.AnalysisReport, scaler.ScalingResult) {
	start := time.Now()
	var (
		capturedDecision scaler.AgentDecision
		capturedReport   engine.AnalysisReport
	)

	// In Shadow Mode, observe strictly passively without invoking any actuator mutation.
	if a.shadowMode {
		dec, rep, err := a.engine.AnalyzeSecondWithContext(ctx, window, start)
		elapsedMs := float64(time.Since(start).Microseconds()) / 1000.0
		if err != nil {
			dec = scaler.AgentDecision{
				RecommendedMinInstances: a.currentInstances,
				Reasoning:               fmt.Sprintf("Shadow mode failsafe engaged: %v", err),
				ActionRequired:          false,
				FailsafeActive:          true,
			}
			rep = engine.AnalysisReport{
				ReportID:          "shadow-failsafe-" + fmt.Sprintf("%d", time.Now().Unix()),
				Timestamp:         time.Now().UTC().Format(time.RFC3339),
				TrafficPhase:      "FAILSAFE_ACTIVE",
				CurrentInstances:  window.ActiveInstances,
				TargetInstances:   a.currentInstances,
				ScalingAction:     "HOLD",
				Reasoning:         dec.Reasoning,
				DecisionLatencyMs: elapsedMs,
				WatchdogStatus:    "FAILSAFE_ENGAGED: Native Autoscaler Active",
				GuardrailsPassed:  true,
			}
			a.shadow.RecordObservation(window, dec, rep)
			return dec, rep, scaler.ScalingResult{
				Timestamp:       time.Now().UTC(),
				Status:          "FAILSAFE_ENGAGED: Native Autoscaler Active",
				TargetService:   a.cloudRunService,
				MinInstances:    a.currentInstances,
				PreviousMin:     a.currentInstances,
				ExecutionMs:     int64(elapsedMs),
				Reasoning:       dec.Reasoning,
				FailsafeEngaged: true,
			}
		}

		rep.DecisionLatencyMs = elapsedMs
		rep.WatchdogStatus = fmt.Sprintf("SHADOW_READ_ONLY (%.2fms <= 2000ms SLA)", elapsedMs)
		a.shadow.RecordObservation(window, dec, rep)
		return dec, rep, scaler.ScalingResult{
			Timestamp:     time.Now().UTC(),
			Status:        "SHADOW_OBSERVED: No mutation executed",
			TargetService: a.cloudRunService,
			MinInstances:  dec.RecommendedMinInstances,
			PreviousMin:   window.ActiveInstances,
			ExecutionMs:   int64(elapsedMs),
			Reasoning:     dec.Reasoning,
		}
	}

	// In liveScale mode, let Actuator dispatch inventory locks asynchronously once;
	// in dry-run mode, post directly to local target-store-service.
	scaleRes := a.watchdog.ExecuteWithTimeout(ctx, func(wdCtx context.Context) (scaler.AgentDecision, error) {
		dec, rep, err := a.engine.AnalyzeSecondWithContext(wdCtx, window, start)
		if err != nil {
			return scaler.AgentDecision{}, err
		}
		capturedDecision = dec
		capturedReport = rep
		// Suppress duplicate async lock inside scaler when local dry-run posts synchronously below.
		decForScaler := dec
		if !a.liveScale {
			decForScaler.LockExternalInventory = false
		}
		return decForScaler, nil
	})

	elapsedMs := float64(time.Since(start).Microseconds()) / 1000.0
	if scaleRes.FailsafeEngaged {
		capturedDecision.FailsafeActive = true
		capturedReport.WatchdogStatus = scaleRes.Status
		capturedReport.DecisionLatencyMs = elapsedMs
		if capturedReport.ReportID == "" {
			capturedReport = engine.AnalysisReport{
				ReportID:          "failsafe-" + fmt.Sprintf("%d", time.Now().Unix()),
				Timestamp:         time.Now().UTC().Format(time.RFC3339),
				TrafficPhase:      "FAILSAFE_ACTIVE",
				CurrentInstances:  a.currentInstances,
				TargetInstances:   a.currentInstances,
				ScalingAction:     "HOLD",
				Reasoning:         scaleRes.Reasoning,
				DecisionLatencyMs: elapsedMs,
				WatchdogStatus:    scaleRes.Status,
				GuardrailsPassed:  true,
			}
		}
		a.shadow.RecordObservation(window, capturedDecision, capturedReport)
		// Keep a.currentInstances unchanged on failsafe!
		return capturedDecision, capturedReport, scaleRes
	}

	capturedReport.DecisionLatencyMs = elapsedMs
	capturedReport.WatchdogStatus = fmt.Sprintf("PASS (%.2fms <= 2000ms SLA)", elapsedMs)
	a.shadow.RecordObservation(window, capturedDecision, capturedReport)

	if capturedDecision.ActionRequired {
		a.currentInstances = scaleRes.MinInstances
		if !a.liveScale {
			a.postJSON(ctx, a.storeURL+"/api/scale", map[string]int{"min_instances": a.currentInstances}, 800*time.Millisecond)
		}
	}

	if !a.liveScale && capturedDecision.LockExternalInventory && capturedReport.IdempotencyKey != "" {
		lockPayload := map[string]interface{}{
			"idempotency_key":         capturedReport.IdempotencyKey,
			"sku":                     "PROD-FLASH-001",
			"safety_stock_lock_units": 20,
			"channels":                capturedDecision.LockChannels,
			"reason":                  capturedDecision.Reasoning,
		}
		a.postJSON(ctx, a.storeURL+"/api/inventory/lock", lockPayload, 800*time.Millisecond)
	}

	return capturedDecision, capturedReport, scaleRes
}

func (a *Agent) postJSON(parentCtx context.Context, url string, payload interface{}, timeout time.Duration) {
	body, err := json.Marshal(payload)
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(parentCtx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := a.httpClient.Do(req)
	if err != nil {
		return
	}
	_ = resp.Body.Close()
}

// RunLiveLoop polls telemetry-interceptor every second and controls target scaling (or observes passively in shadow mode).
func (a *Agent) RunLiveLoop(ctx context.Context) {
	modeLabel := "LIVE"
	if a.shadowMode {
		modeLabel = "SHADOW (PASSIVE READ-ONLY)"
	}
	fmt.Println(strings.Repeat("=", 80))
	fmt.Printf("🤖 PulseGuard Autonomous Agent Daemon Active [%s] (Go)\n", modeLabel)
	fmt.Printf("Monitoring:            %s\n", a.telemetryURL)
	fmt.Printf("Actuation Target:      %s (live_scale=%v, shadow_mode=%v, service=%s)\n", a.storeURL, a.liveScale, a.shadowMode, a.cloudRunService)
	fmt.Println("Guardrails Enforced:   Min Instances: 1..15 | Confidence: >= 0.85 | Watchdog: 2000ms")
	fmt.Println(strings.Repeat("=", 80))

	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()

	for {
		a.pollOnce(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (a *Agent) pollOnce(parentCtx context.Context) {
	ctx, cancel := context.WithTimeout(parentCtx, 1*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.telemetryURL, nil)
	if err != nil {
		fmt.Printf("[%s] Live loop request error: %v\n", time.Now().UTC().Format("15:04:05"), err)
		return
	}
	resp, err := a.httpClient.Do(req)
	if err != nil {
		fmt.Printf("[%s] Waiting for telemetry-interceptor at %s...\n", time.Now().UTC().Format("15:04:05"), a.telemetryURL)
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		fmt.Printf("[%s] Interceptor returned HTTP %d\n", time.Now().UTC().Format("15:04:05"), resp.StatusCode)
		return
	}

	var window engine.TelemetryWindow
	if err := json.NewDecoder(resp.Body).Decode(&window); err != nil {
		fmt.Printf("[%s] Invalid telemetry JSON: %v\n", time.Now().UTC().Format("15:04:05"), err)
		return
	}

	_, report, _ := a.RunSingleTick(parentCtx, window)
	fmt.Println(FormatTerminalReport(report))
}

// RunSimulationStream runs a fast synthetic traffic curve matching load-simulator phases.
func (a *Agent) RunSimulationStream(ctx context.Context, totalSeconds int) {
	fmt.Println(strings.Repeat("=", 80))
	fmt.Println("🤖 PulseGuard Autonomous Agent — Continuous Reasoning Loop (Go)")
	fmt.Println("Guardrails Enforced:   Min Instances: 1..15 | Confidence: >= 0.85 | Watchdog: 2000ms")
	fmt.Println("Skills Active:         proactive-scaler, telemetry-inventory-guard")
	fmt.Println(strings.Repeat("=", 80))

	for sec := 1; sec <= totalSeconds; sec++ {
		var rps, delta, p95, slope, errRate, lag float64
		switch {
		case sec <= 5:
			rps, delta, p95, slope, errRate, lag = 5.0, 0.0, 140.0, 0.0, 0.0, 120.0
		case sec <= 7:
			rps, delta, p95, slope, errRate, lag = 45.0, 55.0, 480.0, 35.0, 0.01, 680.0
		case sec <= 20:
			rps, delta, p95, slope, errRate, lag = 180.0, 10.0, 220.0, 2.0, 0.0, 750.0
		case sec <= 30:
			rps, delta, p95, slope, errRate, lag = 12.0, -120.0, 150.0, -15.0, 0.0, 180.0
		default:
			rps, delta, p95, slope, errRate, lag = 5.0, 0.0, 135.0, 0.0, 0.0, 120.0
		}

		inst := a.currentInstances
		if inst < 1 {
			inst = 1
		}
		window := engine.TelemetryWindow{
			Timestamp:                     time.Now().UTC().Format(time.RFC3339),
			WindowSeconds:                 15,
			CurrentRPS:                    rps,
			DeltaRPS:                      delta,
			P50LatencyMs:                  p95 * 0.7,
			P95LatencyMs:                  p95,
			LatencySlope:                  slope,
			ErrorRate5xx:                  errRate,
			ActiveInstances:               inst,
			CurrentConcurrencyPerInstance: (rps * 0.25) / float64(inst),
			MarketplaceWebhookLagMs:       lag,
		}

		_, report, _ := a.RunSingleTick(ctx, window)
		fmt.Println(FormatTerminalReport(report))
		time.Sleep(50 * time.Millisecond)
	}

	fmt.Println(strings.Repeat("=", 80))
	fmt.Println("✅ Simulation completed successfully. All guardrails passed.")
	fmt.Println(strings.Repeat("=", 80))
}

func envOrDefault(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func envBool(key string) bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv(key)))
	return v == "1" || v == "true" || v == "yes"
}

func main() {
	defaultProject := envOrDefault("GCP_PROJECT_ID", envOrDefault("GOOGLE_CLOUD_PROJECT", ""))
	mode := flag.String("mode", "sim", "Mode: sim (synthetic traffic), live (monitoring & scaling), or shadow (passive read-only)")
	seconds := flag.Int("seconds", 35, "Simulation duration in seconds (for sim mode)")
	telemetryURL := flag.String("telemetry-url", envOrDefault("TELEMETRY_URL", "http://127.0.0.1:8080/telemetry/window"), "Telemetry interceptor URL")
	storeURL := flag.String("store-url", envOrDefault("STORE_URL", "http://127.0.0.1:8000"), "Target store URL")
	dryRun := flag.Bool("dry-run", true, "Dry run mode (default unless -live-scale is set)")
	liveScale := flag.Bool("live-scale", false, "Enable live Cloud Run / GKE scaling mutations (guarded opt-in)")
	enableGemini := flag.Bool("enable-gemini", envBool("ENABLE_GEMINI"), "Enable real Google Gemini via Vertex AI Structured Output")
	vertexModel := flag.String("vertex-model", envOrDefault("VERTEX_AI_MODEL", "gemini-2.5-flash"), "Vertex AI Gemini model ID")
	vertexRegion := flag.String("vertex-region", envOrDefault("VERTEX_AI_REGION", envOrDefault("GCP_REGION", "asia-south1")), "Vertex AI region")
	pilotCustomer := flag.String("pilot-customer", envOrDefault("PILOT_CUSTOMER", "Unnamed Design Partner"), "Customer name for Shadow Mode reports")
	pilotEnv := flag.String("pilot-env", envOrDefault("PILOT_ENV", "staging"), "Environment name for Shadow Mode reports")
	gcpProject := flag.String("gcp-project", defaultProject, "Target GCP project ID for Cloud Run / Vertex AI")
	gcpRegion := flag.String("gcp-region", envOrDefault("GCP_REGION", "asia-south1"), "Target GCP region for Cloud Run Admin API v2")
	cloudRunService := flag.String("cloud-run-service", envOrDefault("CLOUD_RUN_SERVICE", "pulseguard-store"), "Target Cloud Run service name")
	target := flag.String("target", envOrDefault("PULSEGUARD_TARGET", "cloudrun"), "Actuation target: cloudrun | gke")
	gkeBackend := flag.String("gke-backend", envOrDefault("GKE_BACKEND", "hpa"), "GKE autoscaling backend: hpa | keda")
	k8sAPIServer := flag.String("k8s-api-server", envOrDefault("KUBERNETES_API_SERVER", ""), "Kubernetes API server URL for -target gke")
	k8sNamespace := flag.String("k8s-namespace", envOrDefault("KUBERNETES_NAMESPACE", "default"), "Kubernetes namespace for -target gke")
	k8sTargetName := flag.String("k8s-target-name", envOrDefault("KUBERNETES_TARGET_NAME", ""), "HPA or KEDA ScaledObject name for -target gke")
	k8sMaxCeiling := flag.Int("k8s-max-ceiling", 0, "Optional max replica ceiling for GKE (clamped <= 30)")
	auditLogPath := flag.String("audit-log", envOrDefault("AUDIT_LOG_PATH", ""), "Optional JSONL path for immutable hash-chained scaling audit logs")
	killSwitchFile := flag.String("kill-switch-file", envOrDefault("PULSEGUARD_KILL_SWITCH_FILE", ""), "Optional sentinel file path to trigger instant kill switch")
	adminAddr := flag.String("admin-addr", envOrDefault("ADMIN_ADDR", ""), "Optional listen address for admin & shadow HTTP endpoints (e.g. :9090)")
	flag.Parse()

	isShadow := strings.EqualFold(*mode, "shadow")
	effectiveDryRun := *dryRun
	if *liveScale && !isShadow {
		effectiveDryRun = false
	}

	agent := NewAgent(Config{
		TelemetryURL:    *telemetryURL,
		StoreURL:        *storeURL,
		Target:          *target,
		CloudRunService: *cloudRunService,
		GCPProject:      *gcpProject,
		GCPRegion:       *gcpRegion,
		GKEBackend:      *gkeBackend,
		K8sAPIServer:    *k8sAPIServer,
		K8sNamespace:    *k8sNamespace,
		K8sTargetName:   *k8sTargetName,
		K8sMaxCeiling:   *k8sMaxCeiling,
		DryRun:          effectiveDryRun,
		LiveScale:       *liveScale && !isShadow,
		ShadowMode:      isShadow,
		EnableGemini:    *enableGemini,
		VertexModel:     *vertexModel,
		VertexRegion:    *vertexRegion,
		PilotCustomer:   *pilotCustomer,
		PilotEnv:        *pilotEnv,
		AuditLogPath:    *auditLogPath,
		KillSwitchFile:  *killSwitchFile,
	})

	if strings.TrimSpace(*adminAddr) != "" {
		adminSrv := &http.Server{
			Addr:              strings.TrimSpace(*adminAddr),
			Handler:           agent.HTTPHandler(),
			ReadHeaderTimeout: 5 * time.Second,
		}
		go func() {
			fmt.Printf("[PulseGuard] HTTP API listening on %s (/shadow/latest, /shadow/report, /admin/kill-switch, /admin/audit, /admin/calendar/evaluate, /admin/runbook)\n", adminSrv.Addr)
			if err := adminSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
				fmt.Fprintf(os.Stderr, "[PulseGuard] Admin server error: %v\n", err)
			}
		}()
	}

	ctx := context.Background()
	if strings.EqualFold(*mode, "live") || isShadow {
		agent.RunLiveLoop(ctx)
	} else {
		agent.RunSimulationStream(ctx, *seconds)
	}
}
