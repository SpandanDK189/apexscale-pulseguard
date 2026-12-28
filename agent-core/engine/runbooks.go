package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/SpandanDK189/pulseguard/agent-core/scaler"
)

// CampaignEvent represents a scheduled marketing drop, flash sale, or media event
// used for proactive pre-warming ahead of predictable spikes (MY-08 / Pivot Option A).
type CampaignEvent struct {
	EventID            string  `json:"event_id,omitempty"`
	Name               string  `json:"name"`
	Channel            string  `json:"channel,omitempty"`
	StartTime          string  `json:"start_time"`
	EndTime            string  `json:"end_time"`
	ExpectedMultiplier float64 `json:"expected_multiplier"`
	LeadTimeMinutes    int     `json:"lead_time_minutes"`
	Notes              string  `json:"notes,omitempty"`
}

// PreWarmRecommendation is the bounded capacity directive derived from active/imminent campaigns.
type PreWarmRecommendation struct {
	SchemaVersion           string          `json:"schema_version"`
	EvaluatedAt             string          `json:"evaluated_at"`
	PreWarmActive           bool            `json:"prewarm_active"`
	ActiveEvents            []CampaignEvent `json:"active_events"`
	PredictedPeakRPS        float64         `json:"predicted_peak_rps"`
	RecommendedMinInstances int             `json:"recommended_min_instances"`
	ConfidenceScore         float64         `json:"confidence_score"`
	LockChannels            []string        `json:"lock_channels"`
	Reasoning               string          `json:"reasoning"`
}

// IncidentRunbook matches contracts/marketing-calendar-runbook.v2.schema.json.
type IncidentRunbook struct {
	SchemaVersion        string   `json:"schema_version"`
	RunbookID            string   `json:"runbook_id"`
	ReportID             string   `json:"report_id,omitempty"`
	GeneratedAt          string   `json:"generated_at"`
	GeneratorSource      string   `json:"generator_source"` // "vertex_ai_gemini" | "deterministic_fallback"
	Severity             string   `json:"severity"`         // "SEV-1" | "SEV-2" | "SEV-3" | "INFO"
	Title                string   `json:"title"`
	Summary              string   `json:"summary"`
	RootCauseHypotheses  []string `json:"root_cause_hypotheses"`
	PreventedImpact      string   `json:"prevented_impact"`
	RemediationSteps     []string `json:"remediation_steps"`
	PreventiveGuardrails []string `json:"preventive_guardrails"`
	Markdown             string   `json:"markdown"`
}

// ParseCalendarJSON validates and parses a JSON array of CampaignEvent records.
func ParseCalendarJSON(data []byte) ([]CampaignEvent, error) {
	var events []CampaignEvent
	if err := json.Unmarshal(data, &events); err != nil {
		return nil, fmt.Errorf("invalid campaign calendar JSON: %w", err)
	}
	for i := range events {
		if err := validateCampaignEvent(&events[i]); err != nil {
			return nil, fmt.Errorf("event[%d]: %w", i, err)
		}
	}
	return events, nil
}

func validateCampaignEvent(ev *CampaignEvent) error {
	ev.Name = strings.TrimSpace(ev.Name)
	if ev.Name == "" {
		return errors.New("name is required")
	}
	start, err := time.Parse(time.RFC3339, strings.TrimSpace(ev.StartTime))
	if err != nil {
		return fmt.Errorf("invalid start_time (expected RFC3339): %w", err)
	}
	end, err := time.Parse(time.RFC3339, strings.TrimSpace(ev.EndTime))
	if err != nil {
		return fmt.Errorf("invalid end_time (expected RFC3339): %w", err)
	}
	if !end.After(start) {
		return errors.New("end_time must be after start_time")
	}
	if ev.ExpectedMultiplier <= 0 || math.IsNaN(ev.ExpectedMultiplier) || math.IsInf(ev.ExpectedMultiplier, 0) {
		return errors.New("expected_multiplier must be > 0")
	}
	if ev.LeadTimeMinutes <= 0 {
		ev.LeadTimeMinutes = 15
	}
	if ev.LeadTimeMinutes > 180 {
		ev.LeadTimeMinutes = 180
	}
	ch := strings.ToLower(strings.TrimSpace(ev.Channel))
	if ch == "" {
		ch = "all"
	}
	ev.Channel = ch
	if ev.EventID == "" {
		id := scaler.GenerateUUIDv4()
		if len(id) >= 8 {
			id = id[:8]
		}
		ev.EventID = "evt-" + id
	}
	return nil
}

var (
	multiplierRe = regexp.MustCompile(`(?i)(\d+(?:\.\d+)?)\s*x\b`)
	rfc3339Re    = regexp.MustCompile(`\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:Z|[+-]\d{2}:\d{2})`)
)

// ParseCampaignText parses free-form marketing campaign notes into CampaignEvent entries.
// Uses Vertex AI Gemini structured extraction when llm != nil, falling back deterministically
// to RFC3339 / multiplier extraction when offline or if Gemini errors.
func ParseCampaignText(ctx context.Context, text string, llm *VertexAIClient) ([]CampaignEvent, error) {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return nil, errors.New("campaign text is empty")
	}

	if llm != nil {
		schema := map[string]interface{}{
			"type": "ARRAY",
			"items": map[string]interface{}{
				"type": "OBJECT",
				"properties": map[string]interface{}{
					"name":                map[string]interface{}{"type": "STRING"},
					"channel":             map[string]interface{}{"type": "STRING"},
					"start_time":          map[string]interface{}{"type": "STRING"},
					"end_time":            map[string]interface{}{"type": "STRING"},
					"expected_multiplier": map[string]interface{}{"type": "NUMBER"},
					"lead_time_minutes":   map[string]interface{}{"type": "INTEGER"},
					"notes":               map[string]interface{}{"type": "STRING"},
				},
				"required": []string{"name", "start_time", "end_time", "expected_multiplier", "lead_time_minutes"},
			},
		}
		sysPrompt := "Extract scheduled marketing campaigns / flash sales from the text as a JSON array of CampaignEvent objects. " +
			"Use RFC3339 UTC timestamps for start_time and end_time, positive expected_multiplier, and lead_time_minutes between 1 and 180."
		if raw, err := llm.GenerateStructuredText(ctx, sysPrompt, trimmed, schema); err == nil {
			if events, parseErr := ParseCalendarJSON([]byte(raw)); parseErr == nil && len(events) > 0 {
				return events, nil
			}
		}
	}

	// Deterministic offline fallback for structured campaign announcements.
	timestamps := rfc3339Re.FindAllString(trimmed, 2)
	if len(timestamps) < 2 {
		return nil, errors.New("could not extract start_time and end_time (provide RFC3339 timestamps or enable Vertex AI Gemini)")
	}
	mult := 3.0
	if m := multiplierRe.FindStringSubmatch(trimmed); len(m) == 2 {
		if parsed, err := strconv.ParseFloat(m[1], 64); err == nil && parsed > 0 {
			mult = parsed
		}
	}
	low := strings.ToLower(trimmed)
	channel := "all"
	for _, ch := range []string{"amazon", "flipkart", "myntra", "ondc"} {
		if strings.Contains(low, ch) {
			channel = ch
			break
		}
	}
	name := truncateRunes(strings.Split(trimmed, "\n")[0], 80)
	ev := CampaignEvent{
		Name:               name,
		Channel:            channel,
		StartTime:          timestamps[0],
		EndTime:            timestamps[1],
		ExpectedMultiplier: mult,
		LeadTimeMinutes:    15,
		Notes:              "Parsed deterministically (offline fallback)",
	}
	if err := validateCampaignEvent(&ev); err != nil {
		return nil, err
	}
	return []CampaignEvent{ev}, nil
}

// EvaluatePreWarm checks whether now falls inside any campaign's lead-time pre-warm window
// (or active window) and returns a strictly clamped [1, 15] recommendation.
func EvaluatePreWarm(now time.Time, baselineRPS float64, events []CampaignEvent) PreWarmRecommendation {
	if baselineRPS <= 0 {
		baselineRPS = 10.0
	}
	active := make([]CampaignEvent, 0)
	peakRPS := baselineRPS
	channelSet := make(map[string]bool)
	lockChannels := make([]string, 0)

	for _, ev := range events {
		copyEv := ev
		if err := validateCampaignEvent(&copyEv); err != nil {
			continue
		}
		start, _ := time.Parse(time.RFC3339, copyEv.StartTime)
		end, _ := time.Parse(time.RFC3339, copyEv.EndTime)
		preWarmStart := start.Add(-time.Duration(copyEv.LeadTimeMinutes) * time.Minute)
		if !now.Before(preWarmStart) && !now.After(end) {
			active = append(active, copyEv)
			projected := baselineRPS * copyEv.ExpectedMultiplier
			if projected > peakRPS {
				peakRPS = projected
			}
			ch := copyEv.Channel
			if ch == "d2c" || ch == "all" {
				ch = "all"
			}
			if allowedLockChannels[ch] && !channelSet[ch] {
				channelSet[ch] = true
				lockChannels = append(lockChannels, ch)
			}
		}
	}

	preWarmActive := len(active) > 0
	recMin := scaler.HardMinInstances
	conf := 0.90
	reasoning := "No active or imminent marketing campaigns within pre-warm lead time."
	if preWarmActive {
		recMin = CalculateTargetInstances(peakRPS, true)
		conf = 0.92
		names := make([]string, 0, len(active))
		for _, ev := range active {
			names = append(names, fmt.Sprintf("%s (%.1fx)", ev.Name, ev.ExpectedMultiplier))
		}
		reasoning = truncateRunes(
			fmt.Sprintf(
				"Proactive campaign pre-warm triggered for %s: projected peak %.1f RPS from %.1f RPS baseline -> pre-warming to %d instances (clamped 1..15).",
				strings.Join(names, ", "), peakRPS, baselineRPS, recMin,
			),
			500,
		)
	}

	return PreWarmRecommendation{
		SchemaVersion:           "v2-prewarm",
		EvaluatedAt:             now.UTC().Format(time.RFC3339),
		PreWarmActive:           preWarmActive,
		ActiveEvents:            active,
		PredictedPeakRPS:        roundTo(peakRPS, 2),
		RecommendedMinInstances: scaler.ClampMinInstances(recMin),
		ConfidenceScore:         conf,
		LockChannels:            lockChannels,
		Reasoning:               reasoning,
	}
}

// RunbookGenerator produces structured + Markdown post-incident runbooks from ShadowReportV2.
type RunbookGenerator struct {
	llm *VertexAIClient
}

// NewRunbookGenerator constructs a RunbookGenerator optionally backed by Vertex AI Gemini.
func NewRunbookGenerator(llm *VertexAIClient) *RunbookGenerator {
	return &RunbookGenerator{llm: llm}
}

// GenerateFromShadowReport synthesizes an IncidentRunbook using Vertex AI Gemini structured output
// when configured, falling back deterministically if Gemini is absent, slow, or returns invalid JSON.
func (g *RunbookGenerator) GenerateFromShadowReport(ctx context.Context, report ShadowReportV2) IncidentRunbook {
	now := time.Now().UTC()
	idSuffix := scaler.GenerateUUIDv4()
	if len(idSuffix) >= 8 {
		idSuffix = idSuffix[:8]
	}

	if g != nil && g.llm != nil {
		schema := map[string]interface{}{
			"type": "OBJECT",
			"properties": map[string]interface{}{
				"severity":              map[string]interface{}{"type": "STRING"},
				"title":                 map[string]interface{}{"type": "STRING"},
				"summary":               map[string]interface{}{"type": "STRING"},
				"root_cause_hypotheses": map[string]interface{}{"type": "ARRAY", "items": map[string]interface{}{"type": "STRING"}},
				"prevented_impact":      map[string]interface{}{"type": "STRING"},
				"remediation_steps":     map[string]interface{}{"type": "ARRAY", "items": map[string]interface{}{"type": "STRING"}},
				"preventive_guardrails": map[string]interface{}{"type": "ARRAY", "items": map[string]interface{}{"type": "STRING"}},
			},
			"required": []string{"severity", "title", "summary", "root_cause_hypotheses", "remediation_steps", "preventive_guardrails"},
		}
		sysPrompt := "You are an SRE incident commander drafting a concise post-incident runbook from a PulseGuard Shadow Mode report. Return strict JSON."
		if repBytes, err := json.Marshal(report); err == nil {
			if raw, llmErr := g.llm.GenerateStructuredText(ctx, sysPrompt, string(repBytes), schema); llmErr == nil {
				var llmOut struct {
					Severity             string   `json:"severity"`
					Title                string   `json:"title"`
					Summary              string   `json:"summary"`
					RootCauseHypotheses  []string `json:"root_cause_hypotheses"`
					PreventedImpact      string   `json:"prevented_impact"`
					RemediationSteps     []string `json:"remediation_steps"`
					PreventiveGuardrails []string `json:"preventive_guardrails"`
				}
				if jsonErr := json.Unmarshal([]byte(raw), &llmOut); jsonErr == nil && llmOut.Title != "" {
					rb := IncidentRunbook{
						SchemaVersion:        "v2-runbook",
						RunbookID:            "rb-" + idSuffix,
						ReportID:             report.ReportID,
						GeneratedAt:          now.Format(time.RFC3339),
						GeneratorSource:      "vertex_ai_gemini",
						Severity:             normalizeSeverity(llmOut.Severity),
						Title:                llmOut.Title,
						Summary:              llmOut.Summary,
						RootCauseHypotheses:  llmOut.RootCauseHypotheses,
						PreventedImpact:      llmOut.PreventedImpact,
						RemediationSteps:     llmOut.RemediationSteps,
						PreventiveGuardrails: llmOut.PreventiveGuardrails,
					}
					rb.Markdown = renderRunbookMarkdown(rb, report)
					return rb
				}
			}
		}
	}

	return buildDeterministicRunbook("rb-"+idSuffix, now, report)
}

func normalizeSeverity(sev string) string {
	switch strings.ToUpper(strings.TrimSpace(sev)) {
	case "SEV-1", "SEV-2", "SEV-3", "INFO":
		return strings.ToUpper(strings.TrimSpace(sev))
	default:
		return "SEV-2"
	}
}

func floatPtrVal(p *float64) float64 {
	if p == nil {
		return 0
	}
	return *p
}

func buildDeterministicRunbook(id string, now time.Time, report ShadowReportV2) IncidentRunbook {
	peakRPS := floatPtrVal(report.Summary.PeakObservedRPS)
	peakP95 := floatPtrVal(report.Summary.PeakObservedP95Ms)
	prev503 := floatPtrVal(report.Summary.Counterfactual503sPrevented)
	avgLatDelta := floatPtrVal(report.Summary.AvgLatencyDeltaMs)
	netCost := floatPtrVal(report.Summary.NetComputeCostDeltaUSD)

	severity := "INFO"
	switch {
	case prev503 >= 500 || peakP95 >= 1500:
		severity = "SEV-1"
	case prev503 >= 50 || peakP95 >= 600 || report.Summary.PreScaleRecommendationsCount > 0:
		severity = "SEV-2"
	case report.Summary.InventoryLocksRecommendedCount > 0:
		severity = "SEV-3"
	}

	title := fmt.Sprintf("Flash-Spike Resilience Runbook — %s (%s)", report.PilotMetadata.ServiceName, report.PilotMetadata.Environment)
	summary := fmt.Sprintf(
		"Observed %d polls over %ds for %s (%s). Peak traffic reached %.1f RPS with %.0fms P95 latency; PulseGuard recommended %d pre-scale actions and %d marketplace inventory locks in passive read-only Shadow Mode.",
		report.ObservationWindow.TotalPolls,
		report.ObservationWindow.DurationSec,
		report.PilotMetadata.CustomerName,
		report.PilotMetadata.ServiceName,
		peakRPS,
		peakP95,
		report.Summary.PreScaleRecommendationsCount,
		report.Summary.InventoryLocksRecommendedCount,
	)

	preventedImpact := fmt.Sprintf(
		"Estimated %.0f HTTP 503 errors prevented, %.2fms avg P95 latency delta, net compute delta $%.6f.",
		prev503, avgLatDelta, netCost,
	)

	hypotheses := []string{
		fmt.Sprintf("Unscheduled traffic acceleration pushed peak RPS to %.1f ahead of reactive autoscaler warmup.", peakRPS),
		"Container cold-start lag (5–30s on Cloud Run) saturated concurrency slots during spike onset.",
	}
	if report.Summary.InventoryLocksRecommendedCount > 0 {
		hypotheses = append(hypotheses, "Elevated marketplace webhook latency created multi-channel oversell contention risk.")
	}

	remediation := []string{
		"Verify baseline Cloud Run / GKE warm capacity covers peak observed RPS with 20% headroom.",
		"Confirm upstream catalog/browse telemetry ingestion is wired to /ingest/* for maximum lead time.",
		"Enable guarded --live-scale only after reviewing Shadow Mode SLA breaches (must be 0).",
		"Verify instant manual kill switch (/admin/kill-switch/engage) and audit chain (/admin/audit) prior to pilot cutover.",
	}

	guardrails := []string{
		fmt.Sprintf("Hard min_instances clamp enforced: %s (max ceiling <= %d).", report.GuardrailCompliance.MinInstancesBounds, report.GuardrailCompliance.MaxInstancesCeiling),
		fmt.Sprintf("Confidence gate enforced: confidence_score >= %.2f.", report.GuardrailCompliance.ConfidenceThreshold),
		fmt.Sprintf("Fail-safe Watchdog budget: <= %dms (observed breaches: %d).", report.GuardrailCompliance.WatchdogBudgetMs, report.GuardrailCompliance.WatchdogSLABreaches),
		"Idempotent UUIDv4 inventory locks enforced across external marketplace channels.",
	}

	rb := IncidentRunbook{
		SchemaVersion:        "v2-runbook",
		RunbookID:            id,
		ReportID:             report.ReportID,
		GeneratedAt:          now.Format(time.RFC3339),
		GeneratorSource:      "deterministic_fallback",
		Severity:             severity,
		Title:                title,
		Summary:              summary,
		RootCauseHypotheses:  hypotheses,
		PreventedImpact:      preventedImpact,
		RemediationSteps:     remediation,
		PreventiveGuardrails: guardrails,
	}
	rb.Markdown = renderRunbookMarkdown(rb, report)
	return rb
}

func renderRunbookMarkdown(rb IncidentRunbook, report ShadowReportV2) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# %s\n\n", rb.Title)
	fmt.Fprintf(&b, "- **Runbook ID:** `%s`\n", rb.RunbookID)
	if rb.ReportID != "" {
		fmt.Fprintf(&b, "- **Shadow Report ID:** `%s`\n", rb.ReportID)
	}
	fmt.Fprintf(&b, "- **Severity:** `%s`\n", rb.Severity)
	fmt.Fprintf(&b, "- **Generated At:** `%s`\n", rb.GeneratedAt)
	fmt.Fprintf(&b, "- **Generator Source:** `%s`\n", rb.GeneratorSource)
	fmt.Fprintf(&b, "- **Service / Environment:** `%s` (`%s`, `%s`)\n\n", report.PilotMetadata.ServiceName, report.PilotMetadata.Environment, report.PilotMetadata.Region)
	fmt.Fprintf(&b, "## Summary\n\n%s\n\n", rb.Summary)
	fmt.Fprintf(&b, "## Prevented Impact\n\n%s\n\n", rb.PreventedImpact)
	b.WriteString("## Root Cause Hypotheses\n\n")
	for _, h := range rb.RootCauseHypotheses {
		fmt.Fprintf(&b, "- %s\n", h)
	}
	b.WriteString("\n## Remediation Steps\n\n")
	for i, step := range rb.RemediationSteps {
		fmt.Fprintf(&b, "%d. %s\n", i+1, step)
	}
	b.WriteString("\n## Preventive Guardrails\n\n")
	for _, g := range rb.PreventiveGuardrails {
		fmt.Fprintf(&b, "- %s\n", g)
	}
	return b.String()
}
