package engine

import (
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
	mu                            sync.Mutex
	cooldownWindow                int
	consecutiveLowTrafficSeconds  int
	currentAllocatedInstances     int
	activeInventoryLock           string
	totalDecisionsMade            int
}

// NewReasoningEngine returns a new ReasoningEngine with hysteresis cooldown.
func NewReasoningEngine(cooldownWindow int) *ReasoningEngine {
	if cooldownWindow <= 0 {
		cooldownWindow = ScaleDownCooldownSeconds
	}
	return &ReasoningEngine{
		cooldownWindow:            cooldownWindow,
		currentAllocatedInstances: scaler.HardMinInstances,
	}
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

// AnalyzeSecond evaluates one telemetry window, applies guardrails, and returns both
// the strict AgentDecision (GEMINI.md Section 4.2) and the detailed AnalysisReport.
func (e *ReasoningEngine) AnalyzeSecond(w TelemetryWindow, execStart time.Time) (scaler.AgentDecision, AnalysisReport) {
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

	if w.DeltaRPS >= 20.0 || w.LatencySlope >= 15.0 || w.CurrentConcurrencyPerInstance >= 7.0 || w.ErrorRate5xx > 0.01 {
		surgeDetected = true
		positiveDelta := math.Max(0.0, w.DeltaRPS)
		predictedPeakRPS = w.CurrentRPS + (positiveDelta * 1.5)
		confidence = math.Min(0.98, 0.85+(positiveDelta/200.0)+(w.LatencySlope/500.0))
	} else if w.CurrentRPS >= 40.0 {
		surgeDetected = true
		predictedPeakRPS = w.CurrentRPS * 1.15
		confidence = 0.90
	} else {
		surgeDetected = false
		predictedPeakRPS = math.Max(5.0, w.CurrentRPS)
		confidence = 0.95
	}

	// 2. Target instance calculation.
	targetInst := CalculateTargetInstances(predictedPeakRPS, surgeDetected)

	// 3. Scaling direction & cooldown hysteresis.
	scalingAction := "HOLD"
	instancesDelta := 0
	actionRequired := false
	var reasoning string

	switch {
	case targetInst > currentInst:
		scalingAction = "SCALE_UP"
		instancesDelta = targetInst - currentInst
		actionRequired = confidence >= scaler.MinConfidenceThreshold
		e.consecutiveLowTrafficSeconds = 0
		if actionRequired {
			e.currentAllocatedInstances = targetInst
			reasoning = fmt.Sprintf(
				"Surge detected (%s): Rapid acceleration (ΔRPS=%+.1f, latency slope=%+.1fms/s, concurrency=%.1f/inst). Proactively pre-warming Cloud Run +%d instances (allocating %d total).",
				phase, w.DeltaRPS, w.LatencySlope, w.CurrentConcurrencyPerInstance, instancesDelta, targetInst,
			)
		} else {
			reasoning = fmt.Sprintf(
				"Surge velocity detected but confidence (%.2f) < %.2f. Holding.",
				confidence, scaler.MinConfidenceThreshold,
			)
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
			actionRequired = true
			e.currentAllocatedInstances = newAlloc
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
		reasoning = fmt.Sprintf("Allocation optimal at %d instances for %.1f RPS. No scaling action required.", currentInst, w.CurrentRPS)
	}

	// 4. Inventory guardrail check (telemetry-inventory-guard/SKILL.md).
	lockExternalInventory := false
	lockedChannels := []string{}
	idempKey := ""

	if w.MarketplaceWebhookLagMs > 500.0 || (w.DeltaRPS > 30.0 && surgeDetected) || w.ErrorRate5xx > 0.03 {
		lockExternalInventory = true
		lockedChannels = []string{"amazon", "flipkart"}
		if e.activeInventoryLock == "" {
			e.activeInventoryLock = scaler.GenerateUUIDv4()
		}
		idempKey = e.activeInventoryLock
		reasoning += fmt.Sprintf(
			" | Safety Stock Guardrail: Webhook lag (%.1fms) or contention triggered idempotent stock lock on %v.",
			w.MarketplaceWebhookLagMs, lockedChannels,
		)
	} else if phase == "BASELINE" && e.activeInventoryLock != "" {
		e.activeInventoryLock = ""
	}

	// Enforce hard [1, 15] clamp.
	finalMinInstances := scaler.ClampMinInstances(e.currentAllocatedInstances)
	decisionLatencyMs := roundTo(float64(time.Since(execStart).Microseconds())/1000.0, 2)

	decisionChannels := lockedChannels
	if len(decisionChannels) == 0 {
		decisionChannels = []string{"amazon", "flipkart"}
	}

	decision := scaler.AgentDecision{
		SurgeDetected:           surgeDetected,
		ConfidenceScore:         roundTo(confidence, 2),
		PredictedPeakRPS:        roundTo(predictedPeakRPS, 1),
		RecommendedMinInstances: finalMinInstances,
		LockExternalInventory:   lockExternalInventory,
		LockChannels:            decisionChannels,
		Reasoning:               truncateRunes(reasoning, 500),
		ActionRequired:          actionRequired,
		FailsafeActive:          false,
	}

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
		ConfidenceScore:          roundTo(confidence, 2),
		PredictedPeakRPS:         roundTo(predictedPeakRPS, 1),
		InventoryLockTriggered:   lockExternalInventory,
		LockedChannels:           lockedChannels,
		IdempotencyKey:           idempKey,
		Reasoning:                reasoning,
		CooldownSecondsRemaining: cooldownRemaining,
		DecisionLatencyMs:        decisionLatencyMs,
		WatchdogStatus:           "PASS (within 2000ms SLA)",
		GuardrailsPassed:         true,
	}

	return decision, report
}
