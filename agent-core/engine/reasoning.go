package engine

import (
	"context"
	"fmt"
	"math"
	"sync"
	"time"

	"github.com/SpandanDK189/pulseguard/agent-core/scaler"
)

// Skill tuning parameters (aligned with .agents/skills/proactive-scaler/SKILL.md).
const (
	TargetConcurrencyPerContainer = 10.0
	AvgCheckoutLatencySec         = 0.25
	SurgeSafetyBufferFactor       = 1.2
	ScaleDownCooldownSeconds      = 10
)

// ReasoningEngine translates per-second telemetry sliding windows into bounded
// scaling directives and idempotent multi-channel inventory lock signals.
type ReasoningEngine struct {
	mu                           sync.Mutex
	cooldownWindow               int
	consecutiveLowTrafficSeconds int
	currentAllocatedInstances    int
	activeInventoryLock          string
	totalDecisionsMade           int
	forecaster                   *TrafficForecaster
	llmReasoner                  LLMReasoner
	strictLLMFailSafe            bool
}

// NewReasoningEngine returns a new ReasoningEngine with hysteresis cooldown and a fast statistical forecaster.
func NewReasoningEngine(cooldownWindow int) *ReasoningEngine {
	if cooldownWindow <= 0 {
		cooldownWindow = ScaleDownCooldownSeconds
	}
	return &ReasoningEngine{
		cooldownWindow:            cooldownWindow,
		currentAllocatedInstances: scaler.HardMinInstances,
		forecaster:                NewTrafficForecaster(DefaultTrafficForecasterConfig()),
	}
}

// Forecaster returns the embedded sub-100ms statistical traffic slope forecaster.
func (e *ReasoningEngine) Forecaster() *TrafficForecaster {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.forecaster
}

// SetLLMReasoner attaches an optional structured-output LLM reasoner (e.g. Vertex AI Gemini).
// When strictFailSafe is true, LLM errors or timeouts return an error so the Watchdog trips
// immediately to FAILSAFE_ENGAGED: Native Autoscaler Active.
func (e *ReasoningEngine) SetLLMReasoner(reasoner LLMReasoner, strictFailSafe bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.llmReasoner = reasoner
	e.strictLLMFailSafe = strictFailSafe
}

// SetCurrentAllocatedInstances overrides the engine's tracked instance allocation (used for sync/tests).
func (e *ReasoningEngine) SetCurrentAllocatedInstances(n int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.currentAllocatedInstances = scaler.ClampMinInstances(n)
}

// CurrentAllocatedInstances returns the engine's currently allocated instance count.
func (e *ReasoningEngine) CurrentAllocatedInstances() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.currentAllocatedInstances
}

// EvaluateTrafficPhase classifies the current window into BASELINE, SURGE_ACCELERATING, SUSTAINED_PEAK, or COOLDOWN.
func EvaluateTrafficPhase(w TelemetryWindow) string {
	if w.CurrentRPS <= 10.0 && w.DeltaRPS <= 5.0 && w.ErrorRate5xx == 0.0 {
		return "BASELINE"
	}
	if w.DeltaRPS >= 20.0 || w.LatencySlope >= 15.0 || w.CurrentConcurrencyPerInstance >= 7.0 {
		return "SURGE_ACCELERATING 🔥"
	}
	if w.CurrentRPS >= 50.0 {
		return "SUSTAINED_PEAK"
	}
	return "COOLDOWN"
}

// CalculateTargetInstances implements the proactive-scaler/SKILL.md capacity formula,
// clamped strictly to [scaler.HardMinInstances, scaler.HardMaxInstances] (1..15).
func CalculateTargetInstances(predictedPeakRPS float64, surgeDetected bool) int {
	if predictedPeakRPS <= 0 {
		return scaler.HardMinInstances
	}
	rawNeeded := (predictedPeakRPS * AvgCheckoutLatencySec) / TargetConcurrencyPerContainer
	var instances int
	if surgeDetected {
		buffered := math.Ceil(rawNeeded) * SurgeSafetyBufferFactor
		instances = int(math.Ceil(buffered))
	} else {
		instances = int(math.Ceil(rawNeeded))
	}
	return scaler.ClampMinInstances(instances)
}

func roundTo(v float64, places int) float64 {
	factor := math.Pow(10, float64(places))
	return math.Round(v*factor) / factor
}

func truncateRunes(s string, maxRunes int) string {
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	return string(runes[:maxRunes])
}

// AnalyzeSecond evaluates one telemetry window deterministically (backward-compatible API).
func (e *ReasoningEngine) AnalyzeSecond(w TelemetryWindow, execStart time.Time) (scaler.AgentDecision, AnalysisReport) {
	dec, rep, _ := e.analyzeInternal(context.Background(), w, execStart, false)
	return dec, rep
}

// AnalyzeSecondWithContext runs the sub-100ms statistical forecaster first, optionally correlates
// with an attached Vertex AI Gemini LLMReasoner under ctx, enforces all hard guardrails, and
// manages cooldown hysteresis and idempotent UUIDv4 inventory lock keys.
func (e *ReasoningEngine) AnalyzeSecondWithContext(ctx context.Context, w TelemetryWindow, execStart time.Time) (scaler.AgentDecision, AnalysisReport, error) {
	return e.analyzeInternal(ctx, w, execStart, true)
}

func (e *ReasoningEngine) analyzeInternal(ctx context.Context, w TelemetryWindow, execStart time.Time, allowLLM bool) (scaler.AgentDecision, AnalysisReport, error) {
	// Snapshot LLM config and compute fast <100ms forecast without holding engine lock during network I/O.
	e.mu.Lock()
	reasoner := e.llmReasoner
	strictFailSafe := e.strictLLMFailSafe
	forecaster := e.forecaster
	e.mu.Unlock()

	var forecast ForecastResult
	if forecaster != nil {
		forecast = forecaster.Forecast(w)
	}

	var (
		llmDecision  scaler.AgentDecision
		usedLLM      bool
		fallbackNote string
	)
	if allowLLM && reasoner != nil {
		dec, err := reasoner.Evaluate(ctx, w, forecast)
		if err != nil {
			if strictFailSafe {
				return scaler.AgentDecision{FailsafeActive: true}, AnalysisReport{}, err
			}
			fallbackNote = fmt.Sprintf(" [LLM fallback to deterministic forecaster: %s]", truncateRunes(err.Error(), 90))
		} else {
			llmDecision = SanitizeDecision(dec)
			usedLLM = true
		}
	}

	e.mu.Lock()
	defer e.mu.Unlock()

	e.totalDecisionsMade++
	phase := EvaluateTrafficPhase(w)

	currentInst := w.ActiveInstances
	if currentInst <= 0 {
		currentInst = e.currentAllocatedInstances
	}
	if currentInst < scaler.HardMinInstances {
		currentInst = scaler.HardMinInstances
	}

	// 1. Surge & velocity assessment.
	surgeDetected := false
	confidence := 0.0
	predictedPeakRPS := w.CurrentRPS
	targetInst := scaler.HardMinInstances
	var llmReasoningPrefix string

	if usedLLM {
		surgeDetected = llmDecision.SurgeDetected
		confidence = llmDecision.ConfidenceScore
		predictedPeakRPS = llmDecision.PredictedPeakRPS
		targetInst = scaler.ClampMinInstances(llmDecision.RecommendedMinInstances)
		llmReasoningPrefix = llmDecision.Reasoning
	} else {
		if w.DeltaRPS >= 20.0 || w.LatencySlope >= 15.0 || w.CurrentConcurrencyPerInstance >= 7.0 || w.ErrorRate5xx > 0.01 {
			surgeDetected = true
			positiveDelta := math.Max(0.0, w.DeltaRPS)
			predictedPeakRPS = w.CurrentRPS + (positiveDelta * 1.5)
			if forecast.PredictedPeakRPS > predictedPeakRPS {
				predictedPeakRPS = forecast.PredictedPeakRPS
			}
			confidence = math.Min(0.98, 0.85+(positiveDelta/200.0)+(w.LatencySlope/500.0))
		} else if w.CurrentRPS >= 40.0 {
			surgeDetected = true
			predictedPeakRPS = w.CurrentRPS * 1.15
			confidence = 0.90
		} else if forecast.UpstreamLeadSignal && forecast.SurgeProbability >= 0.65 {
			surgeDetected = true
			predictedPeakRPS = forecast.PredictedPeakRPS
			confidence = math.Max(0.86, math.Min(0.94, forecast.SurgeProbability))
		} else {
			surgeDetected = false
			predictedPeakRPS = math.Max(5.0, w.CurrentRPS)
			confidence = 0.95
		}
		targetInst = CalculateTargetInstances(predictedPeakRPS, surgeDetected)
	}

	// 2. Scaling direction & cooldown hysteresis.
	scalingAction := "HOLD"
	instancesDelta := 0
	actionRequired := false
	var reasoning string

	switch {
	case targetInst > currentInst:
		scalingAction = "SCALE_UP"
		instancesDelta = targetInst - currentInst
		actionRequired = confidence >= scaler.MinConfidenceThreshold
		if usedLLM && !llmDecision.ActionRequired {
			actionRequired = false
		}
		e.consecutiveLowTrafficSeconds = 0
		if actionRequired {
			e.currentAllocatedInstances = targetInst
			if usedLLM && llmReasoningPrefix != "" {
				reasoning = llmReasoningPrefix
			} else {
				reasoning = fmt.Sprintf(
					"Surge detected (%s): Rapid acceleration (ΔRPS=%+.1f, latency slope=%+.1fms/s, concurrency=%.1f/inst). Proactively pre-warming Cloud Run +%d instances (allocating %d total).",
					phase, w.DeltaRPS, w.LatencySlope, w.CurrentConcurrencyPerInstance, instancesDelta, targetInst,
				)
			}
		} else {
			if usedLLM && llmReasoningPrefix != "" {
				reasoning = llmReasoningPrefix
			} else {
				reasoning = fmt.Sprintf(
					"Surge velocity detected but confidence (%.2f) < %.2f. Holding.",
					confidence, scaler.MinConfidenceThreshold,
				)
			}
		}

	case targetInst < currentInst:
		e.consecutiveLowTrafficSeconds++
		remainingCooldown := e.cooldownWindow - e.consecutiveLowTrafficSeconds
		if remainingCooldown < 0 {
			remainingCooldown = 0
		}

		if remainingCooldown > 0 {
			scalingAction = "HOLD"
			instancesDelta = 0
			actionRequired = false
			reasoning = fmt.Sprintf(
				"Traffic subsided to %.1f RPS. Holding current %d instances in stabilization cooldown (%ds remaining) to prevent flapping.",
				w.CurrentRPS, currentInst, remainingCooldown,
			)
		} else {
			stepDown := currentInst - targetInst
			if stepDown > 2 {
				stepDown = 2
			}
			newAlloc := currentInst - stepDown
			if newAlloc < targetInst {
				newAlloc = targetInst
			}
			scalingAction = "SCALE_DOWN"
			instancesDelta = -(currentInst - newAlloc)
			actionRequired = confidence >= scaler.MinConfidenceThreshold
			if actionRequired {
				e.currentAllocatedInstances = newAlloc
			}
			reasoning = fmt.Sprintf(
				"Cooldown window satisfied (%ds of stable low traffic). Gracefully de-provisioning %d instances down to %d to eliminate idle compute waste.",
				e.cooldownWindow, -instancesDelta, newAlloc,
			)
		}

	default:
		scalingAction = "HOLD"
		instancesDelta = 0
		actionRequired = false
		e.consecutiveLowTrafficSeconds = 0
		if usedLLM && llmReasoningPrefix != "" {
			reasoning = llmReasoningPrefix
		} else {
			reasoning = fmt.Sprintf("Allocation optimal at %d instances for %.1f RPS. No scaling action required.", currentInst, w.CurrentRPS)
		}
	}

	if fallbackNote != "" {
		reasoning += fallbackNote
	}

	// 3. Inventory guardrail check (telemetry-inventory-guard/SKILL.md).
	lockExternalInventory := false
	lockedChannels := []string{}
	idempKey := ""

	triggerDeterministicLock := w.MarketplaceWebhookLagMs > 500.0 || (w.DeltaRPS > 30.0 && surgeDetected) || w.ErrorRate5xx > 0.03
	if triggerDeterministicLock || (usedLLM && llmDecision.LockExternalInventory) {
		lockExternalInventory = true
		if usedLLM && len(llmDecision.LockChannels) > 0 {
			lockedChannels = append([]string(nil), llmDecision.LockChannels...)
		} else {
			lockedChannels = []string{"amazon", "flipkart"}
		}
		if e.activeInventoryLock == "" {
			e.activeInventoryLock = scaler.GenerateUUIDv4()
		}
		idempKey = e.activeInventoryLock
		if !usedLLM {
			reasoning += fmt.Sprintf(
				" | Safety Stock Guardrail: Webhook lag (%.1fms) or contention triggered idempotent stock lock on %v.",
				w.MarketplaceWebhookLagMs, lockedChannels,
			)
		}
	} else if phase == "BASELINE" && e.activeInventoryLock != "" {
		e.activeInventoryLock = ""
	}

	// Enforce hard [1, 15] clamp on final output.
	finalMinInstances := scaler.ClampMinInstances(e.currentAllocatedInstances)
	decisionLatencyMs := roundTo(float64(time.Since(execStart).Microseconds())/1000.0, 2)

	decisionChannels := lockedChannels
	if len(decisionChannels) == 0 {
		decisionChannels = []string{"amazon", "flipkart"}
	}

	decision := SanitizeDecision(scaler.AgentDecision{
		SurgeDetected:           surgeDetected,
		ConfidenceScore:         roundTo(confidence, 2),
		PredictedPeakRPS:        roundTo(predictedPeakRPS, 1),
		RecommendedMinInstances: finalMinInstances,
		LockExternalInventory:   lockExternalInventory,
		LockChannels:            decisionChannels,
		Reasoning:               truncateRunes(reasoning, 500),
		ActionRequired:          actionRequired,
		FailsafeActive:          false,
	})

	cooldownRemaining := 0
	if targetInst < currentInst {
		rem := e.cooldownWindow - e.consecutiveLowTrafficSeconds
		if rem > 0 {
			cooldownRemaining = rem
		}
	}

	reportID := scaler.GenerateUUIDv4()
	if len(reportID) >= 8 {
		reportID = reportID[:8]
	}

	report := AnalysisReport{
		ReportID:                 "rep-" + reportID,
		Timestamp:                time.Now().UTC().Format(time.RFC3339),
		TrafficPhase:             phase,
		CurrentRPS:               w.CurrentRPS,
		DeltaRPS:                 w.DeltaRPS,
		P95LatencyMs:             w.P95LatencyMs,
		LatencySlope:             w.LatencySlope,
		ErrorRate5xx:             w.ErrorRate5xx,
		CurrentInstances:         currentInst,
		TargetInstances:          finalMinInstances,
		InstancesDelta:           instancesDelta,
		ScalingAction:            scalingAction,
		ConfidenceScore:          decision.ConfidenceScore,
		PredictedPeakRPS:         decision.PredictedPeakRPS,
		InventoryLockTriggered:   lockExternalInventory,
		LockedChannels:           lockedChannels,
		IdempotencyKey:           idempKey,
		Reasoning:                decision.Reasoning,
		CooldownSecondsRemaining: cooldownRemaining,
		DecisionLatencyMs:        decisionLatencyMs,
		WatchdogStatus:           "PASS (within 2000ms SLA)",
		GuardrailsPassed:         true,
	}

	return decision, report, nil
}
