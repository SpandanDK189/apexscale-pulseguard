package engine

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/SpandanDK189/pulseguard/agent-core/scaler"
)

func TestShadowModeCounterfactualAndReportContract(t *testing.T) {
	re := NewReasoningEngine(ScaleDownCooldownSeconds)
	se := NewShadowEngine(re, 100)

	// Observation 1: calm baseline.
	baseWin := TelemetryWindow{
		Timestamp:                     time.Now().UTC().Add(-15 * time.Second).Format(time.RFC3339),
		WindowSeconds:                 15,
		CurrentRPS:                    5,
		DeltaRPS:                      0,
		P50LatencyMs:                  110,
		P95LatencyMs:                  130,
		ActiveInstances:               1,
		CurrentConcurrencyPerInstance: 1.0,
		MarketplaceWebhookLagMs:       120,
	}
	sd1 := se.Observe(context.Background(), baseWin)
	if sd1.SchemaVersion != "v2" || !sd1.GuardrailsPassed {
		t.Fatalf("unexpected baseline shadow decision: %+v", sd1)
	}
	if sd1.Counterfactual.Prevented503s != 0 {
		t.Fatalf("expected 0 prevented 503s on baseline, got %v", sd1.Counterfactual.Prevented503s)
	}

	// Observation 2: flash-sale surge exceeding 1-instance capacity (40 RPS).
	surgeWin := TelemetryWindow{
		Timestamp:                     time.Now().UTC().Format(time.RFC3339),
		WindowSeconds:                 15,
		CurrentRPS:                    120,
		DeltaRPS:                      80,
		P50LatencyMs:                  450,
		P95LatencyMs:                  950,
		LatencySlope:                  40,
		ErrorRate5xx:                  0.12,
		ActiveInstances:               1,
		CurrentConcurrencyPerInstance: 9.5,
		MarketplaceWebhookLagMs:       780,
	}
	sd2 := se.Observe(context.Background(), surgeWin)
	if sd2.Counterfactual.PredictedMinInstances <= 1 || sd2.Counterfactual.PredictedMinInstances > scaler.HardMaxInstances {
		t.Fatalf("expected predicted min in (1, 15], got %d", sd2.Counterfactual.PredictedMinInstances)
	}
	if sd2.Counterfactual.Prevented503s <= 0 {
		t.Fatalf("expected positive prevented 503s on surge, got %v", sd2.Counterfactual.Prevented503s)
	}
	if sd2.Counterfactual.EstimatedLatencyDeltaMs >= 0 {
		t.Fatalf("expected negative (improved) latency delta, got %v", sd2.Counterfactual.EstimatedLatencyDeltaMs)
	}
	if sd2.Counterfactual.ComputeCostDeltaUSD <= 0 {
		t.Fatalf("expected positive compute cost delta for extra pre-warmed instances, got %v", sd2.Counterfactual.ComputeCostDeltaUSD)
	}

	latest, ok := se.Latest()
	if !ok || latest.Timestamp != sd2.Timestamp {
		t.Fatalf("expected Latest() to return surge observation")
	}

	rep := se.BuildReport(PilotMetadata{
		CustomerName: "Acme D2C",
		ServiceName:  "checkout-api",
		Environment:  "staging",
		Region:       "asia-south1",
	})
	if rep.SchemaVersion != "v2-shadow-report" || rep.DataProvenance != "AGENT_REPORT_API" {
		t.Fatalf("unexpected report header: %s / %s", rep.SchemaVersion, rep.DataProvenance)
	}
	if !rep.GuardrailCompliance.PassiveReadOnly {
		t.Fatalf("expected PassiveReadOnly=true")
	}
	if rep.ObservationWindow.TotalPolls != 2 || len(rep.Events) != 2 {
		t.Fatalf("expected 2 events, got polls=%d len=%d", rep.ObservationWindow.TotalPolls, len(rep.Events))
	}
	if rep.Summary.Counterfactual503sPrevented == nil || *rep.Summary.Counterfactual503sPrevented <= 0 {
		t.Fatalf("expected positive aggregate prevented 503s, got %+v", rep.Summary.Counterfactual503sPrevented)
	}

	// Verify JSON keys match demo-dashboard normalizeShadowReport contract.
	raw, err := json.Marshal(rep)
	if err != nil {
		t.Fatalf("marshal shadow report: %v", err)
	}
	var m map[string]interface{}
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("unmarshal shadow report: %v", err)
	}
	for _, key := range []string{"schema_version", "report_id", "generated_at", "data_provenance", "pilot_metadata", "observation_window", "summary", "guardrail_compliance", "events"} {
		if _, exists := m[key]; !exists {
			t.Fatalf("missing required ShadowReportV2 key %q", key)
		}
	}
}
