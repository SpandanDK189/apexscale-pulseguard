package engine

import (
	"context"
	"fmt"
	"math"
	"sync"
	"time"

	"github.com/SpandanDK189/pulseguard/agent-core/scaler"
)

const (
	// CapacityPerInstanceRPS matches TargetConcurrencyPerContainer / AvgCheckoutLatencySec = 10 / 0.25.
	CapacityPerInstanceRPS = TargetConcurrencyPerContainer / AvgCheckoutLatencySec
	// CloudRunCostPerInstanceSec is the conservative per-instance-second USD estimate (1 vCPU + 512MiB).
	CloudRunCostPerInstanceSec = 0.000033
	defaultShadowMaxEvents     = 1000
)

// ShadowCounterfactual quantifies the modeled impact if PulseGuard had acted proactively.
type ShadowCounterfactual struct {
	NativeInstances         int     `json:"native_instances"`
	PredictedMinInstances   int     `json:"predicted_min_instances"`
	Prevented503s           float64 `json:"prevented_503s"`
	EstimatedLatencyDeltaMs float64 `json:"estimated_latency_delta_ms"`
	ComputeCostDeltaUSD     float64 `json:"compute_cost_delta_usd"`
}

// ShadowDecisionV2 matches contracts/shadow-decision.v2.schema.json and demo-dashboard normalizeShadowDecision.
type ShadowDecisionV2 struct {
	SchemaVersion     string               `json:"schema_version"`
	Timestamp         string               `json:"timestamp"`
	Decision          scaler.AgentDecision `json:"decision"`
	Counterfactual    ShadowCounterfactual `json:"counterfactual"`
	CurrentInstances  int                  `json:"current_instances"`
	ScalingAction     string               `json:"scaling_action"`
	IdempotencyKey    string               `json:"idempotency_key,omitempty"`
	DecisionLatencyMs float64              `json:"decision_latency_ms"`
	WatchdogStatus    string               `json:"watchdog_status"`
	GuardrailsPassed  bool                 `json:"guardrails_passed"`
}

// PilotMetadata identifies the design partner and environment for a Shadow Mode report.
type PilotMetadata struct {
	CustomerName string `json:"customer_name"`
	ServiceName  string `json:"service_name"`
	Environment  string `json:"environment"`
	Region       string `json:"region"`
	Notes        string `json:"notes,omitempty"`
}

// ShadowObservationWindow describes the captured polling interval.
type ShadowObservationWindow struct {
	StartedAt           *string `json:"started_at"`
	EndedAt             *string `json:"ended_at"`
	DurationSec         int     `json:"duration_sec"`
	TotalPolls          int     `json:"total_polls"`
	AgentDecisionsCount int     `json:"agent_decisions_count"`
}

// ShadowReportSummary aggregates counterfactual impact metrics across the observation window.
type ShadowReportSummary struct {
	PeakObservedRPS                *float64 `json:"peak_observed_rps"`
	PeakObservedP95Ms              *float64 `json:"peak_observed_p95_ms"`
	Observed503Errors              *float64 `json:"observed_503_errors"`
	OversellsPreventedMeasured     *float64 `json:"oversells_prevented_measured"`
	Counterfactual503sPrevented    *float64 `json:"counterfactual_503s_prevented"`
	AvgLatencyDeltaMs              *float64 `json:"avg_latency_delta_ms"`
	NetComputeCostDeltaUSD         *float64 `json:"net_compute_cost_delta_usd"`
	PreScaleRecommendationsCount   int      `json:"pre_scale_recommendations_count"`
	InventoryLocksRecommendedCount int      `json:"inventory_locks_recommended_count"`
}

// ShadowGuardrailCompliance proves deterministic bounds were preserved throughout passive observation.
type ShadowGuardrailCompliance struct {
	MinInstancesBounds      string   `json:"min_instances_bounds"`
	MaxInstancesCeiling     int      `json:"max_instances_ceiling"`
	ConfidenceThreshold     float64  `json:"confidence_threshold"`
	WatchdogBudgetMs        int      `json:"watchdog_budget_ms"`
	AllWithinInstanceBounds *bool    `json:"all_within_instance_bounds"`
	ConfidenceGateRespected *bool    `json:"confidence_gate_respected"`
	WatchdogSLABreaches     int      `json:"watchdog_sla_breaches"`
	MaxDecisionLatencyMs    *float64 `json:"max_decision_latency_ms"`
	PassiveReadOnly         bool     `json:"passive_read_only"`
}

// ShadowReportEvent represents one auditable timeline row in ShadowReportV2.
type ShadowReportEvent struct {
	Timestamp               string   `json:"timestamp"`
	ObservedRPS             *float64 `json:"observed_rps"`
	DeltaRPS                *float64 `json:"delta_rps"`
	ObservedP95Ms           *float64 `json:"observed_p95_ms"`
	NativeInstances         *int     `json:"native_instances"`
	RecommendedMinInstances *int     `json:"recommended_min_instances"`
	ConfidenceScore         *float64 `json:"confidence_score"`
	ActionRequired          bool     `json:"action_required"`
	Prevented503s           *float64 `json:"prevented_503s"`
	EstimatedLatencyDeltaMs *float64 `json:"estimated_latency_delta_ms"`
	ComputeCostDeltaUSD     *float64 `json:"compute_cost_delta_usd"`
	LockRecommended         bool     `json:"lock_recommended"`
	LockChannels            []string `json:"lock_channels"`
	FailsafeActive          bool     `json:"failsafe_active"`
	WatchdogStatus          *string  `json:"watchdog_status"`
	DecisionLatencyMs       *float64 `json:"decision_latency_ms"`
	Reasoning               string   `json:"reasoning"`
}

// ShadowReportV2 matches contracts/shadow-report.v2.schema.json and demo-dashboard normalizeShadowReport.
type ShadowReportV2 struct {
	SchemaVersion       string                    `json:"schema_version"`
	ReportID            string                    `json:"report_id"`
	GeneratedAt         string                    `json:"generated_at"`
	DataProvenance      string                    `json:"data_provenance"`
	PilotMetadata       PilotMetadata             `json:"pilot_metadata"`
	ObservationWindow   ShadowObservationWindow   `json:"observation_window"`
	Summary             ShadowReportSummary       `json:"summary"`
	GuardrailCompliance ShadowGuardrailCompliance `json:"guardrail_compliance"`
	Events              []ShadowReportEvent       `json:"events"`
}

// ComputeCounterfactual deterministically estimates prevented 503s, latency delta, and
// compute cost delta comparing native active instances against PulseGuard's recommendation.
func ComputeCounterfactual(w TelemetryWindow, dec scaler.AgentDecision) ShadowCounterfactual {
	nativeInst := w.ActiveInstances
	if nativeInst < scaler.HardMinInstances {
		nativeInst = scaler.HardMinInstances
	}
	predInst := scaler.ClampMinInstances(dec.RecommendedMinInstances)

	winSec := float64(w.WindowSeconds)
	if winSec <= 0 {
		winSec = 15.0
	}

	nativeCap := float64(nativeInst) * CapacityPerInstanceRPS
	prewarmCap := float64(predInst) * CapacityPerInstanceRPS

	prevented503s := 0.0
	latencyDeltaMs := 0.0
	costDelta := float64(predInst-nativeInst) * CloudRunCostPerInstanceSec * winSec

	if predInst > nativeInst {
		// Overflow RPS above native capacity that pre-warmed instances absorb.
		overflowAbsorbed := 0.0
		if w.CurrentRPS > nativeCap {
			effectiveCap := math.Min(w.CurrentRPS, prewarmCap)
			overflowAbsorbed = math.Max(0, effectiveCap-nativeCap)
		}
		// Observed 5xx errors during saturation that extra capacity mitigates.
		observed5xxRate := math.Max(0, w.CurrentRPS*clamp01(w.ErrorRate5xx))
		scaleFactor := 1.0 - (float64(nativeInst) / float64(predInst))
		preventedFromErrors := observed5xxRate * scaleFactor

		prevented503s = roundTo((overflowAbsorbed+preventedFromErrors)*winSec, 0)

		// Modeled P95 queueing latency reduction when headroom grows.
		if w.P95LatencyMs > 150.0 {
			maxSavings := (w.P95LatencyMs - 150.0) * 0.75
			latencyDeltaMs = -roundTo(maxSavings*scaleFactor, 2)
		}
	}

	return ShadowCounterfactual{
		NativeInstances:         nativeInst,
		PredictedMinInstances:   predInst,
		Prevented503s:           prevented503s,
		EstimatedLatencyDeltaMs: latencyDeltaMs,
		ComputeCostDeltaUSD:     roundTo(costDelta, 6),
	}
}

type shadowEntry struct {
	observedAt time.Time
	window     TelemetryWindow
	decision   ShadowDecisionV2
}

// ShadowEngine passively observes telemetry windows, computes counterfactual savings,
// and retains a bounded ring buffer for executive pilot reports.
// Guarantee: ShadowEngine NEVER invokes any Cloud Run, GKE, or store mutating actuator.
type ShadowEngine struct {
	mu        sync.Mutex
	reasoner  *ReasoningEngine
	maxEvents int
	entries   []shadowEntry
}

// NewShadowEngine constructs a passive read-only ShadowEngine.
func NewShadowEngine(reasoner *ReasoningEngine, maxEvents int) *ShadowEngine {
	if reasoner == nil {
		reasoner = NewReasoningEngine(ScaleDownCooldownSeconds)
	}
	if maxEvents <= 0 {
		maxEvents = defaultShadowMaxEvents
	}
	return &ShadowEngine{
		reasoner:  reasoner,
		maxEvents: maxEvents,
		entries:   make([]shadowEntry, 0, 64),
	}
}

// Observe evaluates a telemetry window passively (zero scaling or stock mutations)
// and appends the resulting ShadowDecisionV2 to the ring buffer.
func (s *ShadowEngine) Observe(ctx context.Context, w TelemetryWindow) ShadowDecisionV2 {
	start := time.Now()
	dec, rep, err := s.reasoner.AnalyzeSecondWithContext(ctx, w, start)
	if err != nil {
		elapsed := roundTo(float64(time.Since(start).Microseconds())/1000.0, 2)
		nativeInst := w.ActiveInstances
		if nativeInst < scaler.HardMinInstances {
			nativeInst = scaler.HardMinInstances
		}
		dec = scaler.AgentDecision{
			RecommendedMinInstances: nativeInst,
			Reasoning:               truncateRunes(fmt.Sprintf("Failsafe engaged during shadow observation: %v", err), 500),
			ActionRequired:          false,
			FailsafeActive:          true,
		}
		rep = AnalysisReport{
			Timestamp:         time.Now().UTC().Format(time.RFC3339),
			CurrentInstances:  nativeInst,
			TargetInstances:   nativeInst,
			ScalingAction:     "HOLD",
			DecisionLatencyMs: elapsed,
			WatchdogStatus:    "FAILSAFE_ENGAGED: Native Autoscaler Active",
			GuardrailsPassed:  true,
		}
	}
	return s.RecordObservation(w, dec, rep)
}

// RecordObservation records an already-computed decision and report into the Shadow Mode ring buffer.
func (s *ShadowEngine) RecordObservation(w TelemetryWindow, dec scaler.AgentDecision, rep AnalysisReport) ShadowDecisionV2 {
	now := time.Now().UTC()
	ts := rep.Timestamp
	if ts == "" {
		ts = now.Format(time.RFC3339)
	}
	parsedTS := now
	if t, err := time.Parse(time.RFC3339, ts); err == nil {
		parsedTS = t
	}

	cf := ComputeCounterfactual(w, dec)
	action := rep.ScalingAction
	if action != "SCALE_UP" && action != "SCALE_DOWN" {
		action = "HOLD"
	}
	withinBounds := dec.RecommendedMinInstances >= scaler.HardMinInstances && dec.RecommendedMinInstances <= scaler.HardMaxInstances
	confOK := !dec.ActionRequired || dec.ConfidenceScore >= scaler.MinConfidenceThreshold
	wdStatus := rep.WatchdogStatus
	if wdStatus == "" {
		if dec.FailsafeActive {
			wdStatus = "FAILSAFE_ENGAGED: Native Autoscaler Active"
		} else {
			wdStatus = "PASS (within 2000ms SLA)"
		}
	}

	sd := ShadowDecisionV2{
		SchemaVersion:     "v2",
		Timestamp:         ts,
		Decision:          dec,
		Counterfactual:    cf,
		CurrentInstances:  cf.NativeInstances,
		ScalingAction:     action,
		IdempotencyKey:    rep.IdempotencyKey,
		DecisionLatencyMs: rep.DecisionLatencyMs,
		WatchdogStatus:    wdStatus,
		GuardrailsPassed:  withinBounds && confOK,
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.entries) >= s.maxEvents {
		copy(s.entries, s.entries[1:])
		s.entries = s.entries[:len(s.entries)-1]
	}
	s.entries = append(s.entries, shadowEntry{
		observedAt: parsedTS,
		window:     w,
		decision:   sd,
	})
	return sd
}

// Latest returns the most recent ShadowDecisionV2 observation, if any.
func (s *ShadowEngine) Latest() (ShadowDecisionV2, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.entries) == 0 {
		return ShadowDecisionV2{}, false
	}
	return s.entries[len(s.entries)-1].decision, true
}

// BuildReport produces a complete ShadowReportV2 aligned with demo-dashboard's normalizeShadowReport.
func (s *ShadowEngine) BuildReport(meta PilotMetadata) ShadowReportV2 {
	if meta.CustomerName == "" {
		meta.CustomerName = "Unnamed Design Partner"
	}
	if meta.ServiceName == "" {
		meta.ServiceName = "target-store-service"
	}
	if meta.Environment == "" {
		meta.Environment = "staging"
	}
	if meta.Region == "" {
		meta.Region = "asia-south1"
	}

	s.mu.Lock()
	snapshot := make([]shadowEntry, len(s.entries))
	copy(snapshot, s.entries)
	s.mu.Unlock()

	now := time.Now().UTC()
	report := ShadowReportV2{
		SchemaVersion:  "v2-shadow-report",
		ReportID:       "pg-shadow-" + now.Format("20060102-150405"),
		GeneratedAt:    now.Format(time.RFC3339),
		DataProvenance: "AGENT_REPORT_API",
		PilotMetadata:  meta,
		GuardrailCompliance: ShadowGuardrailCompliance{
			MinInstancesBounds:  "1..15",
			MaxInstancesCeiling: scaler.HardCeilingMaxInstance,
			ConfidenceThreshold: scaler.MinConfidenceThreshold,
			WatchdogBudgetMs:    int(scaler.HardWatchdogTimeout.Milliseconds()),
			PassiveReadOnly:     true,
		},
		Events: make([]ShadowReportEvent, 0, len(snapshot)),
	}

	if len(snapshot) == 0 {
		return report
	}

	startedStr := snapshot[0].decision.Timestamp
	endedStr := snapshot[len(snapshot)-1].decision.Timestamp
	dur := int(math.Max(0, snapshot[len(snapshot)-1].observedAt.Sub(snapshot[0].observedAt).Seconds()))
	report.ObservationWindow = ShadowObservationWindow{
		StartedAt:           &startedStr,
		EndedAt:             &endedStr,
		DurationSec:         dur,
		TotalPolls:          len(snapshot),
		AgentDecisionsCount: len(snapshot),
	}

	var (
		peakRPS         float64
		peakP95         float64
		sumPrevented503 float64
		sumLatDelta     float64
		sumCostDelta    float64
		maxDecLat       float64
		preScaleCount   int
		lockCount       int
		wdBreaches      int
	)
	allWithinBounds := true
	confGateOK := true

	for _, entry := range snapshot {
		w := entry.window
		sd := entry.decision
		d := sd.Decision
		cf := sd.Counterfactual

		if w.CurrentRPS > peakRPS {
			peakRPS = w.CurrentRPS
		}
		if w.P95LatencyMs > peakP95 {
			peakP95 = w.P95LatencyMs
		}
		if sd.DecisionLatencyMs > maxDecLat {
			maxDecLat = sd.DecisionLatencyMs
		}
		if sd.DecisionLatencyMs > float64(scaler.HardWatchdogTimeout.Milliseconds()) || d.FailsafeActive {
			wdBreaches++
		}
		if d.RecommendedMinInstances < scaler.HardMinInstances || d.RecommendedMinInstances > scaler.HardMaxInstances {
			allWithinBounds = false
		}
		if d.ActionRequired && d.ConfidenceScore < scaler.MinConfidenceThreshold {
			confGateOK = false
		}
		if d.ActionRequired && d.ConfidenceScore >= scaler.MinConfidenceThreshold {
			preScaleCount++
		}
		if d.LockExternalInventory {
			lockCount++
		}

		sumPrevented503 += cf.Prevented503s
		sumLatDelta += cf.EstimatedLatencyDeltaMs
		sumCostDelta += cf.ComputeCostDeltaUSD

		rpsVal := w.CurrentRPS
		deltaVal := w.DeltaRPS
		p95Val := w.P95LatencyMs
		natInst := cf.NativeInstances
		recInst := cf.PredictedMinInstances
		confVal := d.ConfidenceScore
		prev503Val := cf.Prevented503s
		latDeltaVal := cf.EstimatedLatencyDeltaMs
		costDeltaVal := cf.ComputeCostDeltaUSD
		wdVal := sd.WatchdogStatus
		decLatVal := sd.DecisionLatencyMs
		channels := d.LockChannels
		if channels == nil {
			channels = []string{}
		}

		report.Events = append(report.Events, ShadowReportEvent{
			Timestamp:               sd.Timestamp,
			ObservedRPS:             &rpsVal,
			DeltaRPS:                &deltaVal,
			ObservedP95Ms:           &p95Val,
			NativeInstances:         &natInst,
			RecommendedMinInstances: &recInst,
			ConfidenceScore:         &confVal,
			ActionRequired:          d.ActionRequired,
			Prevented503s:           &prev503Val,
			EstimatedLatencyDeltaMs: &latDeltaVal,
			ComputeCostDeltaUSD:     &costDeltaVal,
			LockRecommended:         d.LockExternalInventory,
			LockChannels:            channels,
			FailsafeActive:          d.FailsafeActive,
			WatchdogStatus:          &wdVal,
			DecisionLatencyMs:       &decLatVal,
			Reasoning:               d.Reasoning,
		})
	}

	avgLat := roundTo(sumLatDelta/float64(len(snapshot)), 2)
	totPrev := roundTo(sumPrevented503, 0)
	totCost := roundTo(sumCostDelta, 6)
	peakRPSRounded := roundTo(peakRPS, 2)
	peakP95Rounded := roundTo(peakP95, 2)
	maxDecRounded := roundTo(maxDecLat, 2)

	report.Summary = ShadowReportSummary{
		PeakObservedRPS:                &peakRPSRounded,
		PeakObservedP95Ms:              &peakP95Rounded,
		Counterfactual503sPrevented:    &totPrev,
		AvgLatencyDeltaMs:              &avgLat,
		NetComputeCostDeltaUSD:         &totCost,
		PreScaleRecommendationsCount:   preScaleCount,
		InventoryLocksRecommendedCount: lockCount,
	}
	report.GuardrailCompliance.AllWithinInstanceBounds = &allWithinBounds
	report.GuardrailCompliance.ConfidenceGateRespected = &confGateOK
	report.GuardrailCompliance.WatchdogSLABreaches = wdBreaches
	report.GuardrailCompliance.MaxDecisionLatencyMs = &maxDecRounded
	return report
}
