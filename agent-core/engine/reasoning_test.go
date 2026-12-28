package engine

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/SpandanDK189/pulseguard/agent-core/scaler"
)

func TestBaselineTrafficHold(t *testing.T) {
	eng := NewReasoningEngine(ScaleDownCooldownSeconds)
	w := TelemetryWindow{
		Timestamp:                     time.Now().UTC().Format(time.RFC3339),
		WindowSeconds:                 15,
		CurrentRPS:                    5.0,
		DeltaRPS:                      0.0,
		P50LatencyMs:                  120.0,
		P95LatencyMs:                  140.0,
		LatencySlope:                  0.0,
		ErrorRate5xx:                  0.0,
		ActiveInstances:               1,
		CurrentConcurrencyPerInstance: 1.2,
		MarketplaceWebhookLagMs:       120.0,
	}

	decision, report := eng.AnalyzeSecond(w, time.Now())
	if decision.SurgeDetected {
		t.Fatalf("expected SurgeDetected=false, got true")
	}
	if decision.ActionRequired {
		t.Fatalf("expected ActionRequired=false, got true")
	}
	if decision.RecommendedMinInstances != 1 {
		t.Fatalf("expected RecommendedMinInstances=1, got %d", decision.RecommendedMinInstances)
	}
	if report.ScalingAction != "HOLD" || report.InstancesDelta != 0 {
		t.Fatalf("expected HOLD with delta 0, got %s (%d)", report.ScalingAction, report.InstancesDelta)
	}
}

func TestFlashSaleSurgeScaleUp(t *testing.T) {
	eng := NewReasoningEngine(ScaleDownCooldownSeconds)
	w := TelemetryWindow{
		Timestamp:                     time.Now().UTC().Format(time.RFC3339),
		WindowSeconds:                 15,
		CurrentRPS:                    45.0,
		DeltaRPS:                      55.0,
		P50LatencyMs:                  350.0,
		P95LatencyMs:                  480.0,
		LatencySlope:                  35.0,
		ErrorRate5xx:                  0.02,
		ActiveInstances:               1,
		CurrentConcurrencyPerInstance: 8.5,
		MarketplaceWebhookLagMs:       650.0,
	}

	decision, report := eng.AnalyzeSecond(w, time.Now())
	if !decision.SurgeDetected || !decision.ActionRequired {
		t.Fatalf("expected surge detected and action required, got %+v", decision)
	}
	if decision.ConfidenceScore < scaler.MinConfidenceThreshold {
		t.Fatalf("expected confidence >= %.2f, got %.2f", scaler.MinConfidenceThreshold, decision.ConfidenceScore)
	}
	if decision.RecommendedMinInstances < 4 || decision.RecommendedMinInstances > scaler.HardMaxInstances {
		t.Fatalf("expected instances in [4, 15], got %d", decision.RecommendedMinInstances)
	}
	if report.ScalingAction != "SCALE_UP" || report.InstancesDelta <= 0 {
		t.Fatalf("expected SCALE_UP with positive delta, got %s (%d)", report.ScalingAction, report.InstancesDelta)
	}
	if !decision.LockExternalInventory {
		t.Fatalf("expected LockExternalInventory=true")
	}
	if !slices.Contains(decision.LockChannels, "amazon") || !slices.Contains(decision.LockChannels, "flipkart") {
		t.Fatalf("expected amazon and flipkart in lock channels, got %v", decision.LockChannels)
	}
	if report.IdempotencyKey == "" {
		t.Fatalf("expected non-empty idempotency key")
	}
}

func TestHardInstanceBoundsClamping(t *testing.T) {
	eng := NewReasoningEngine(ScaleDownCooldownSeconds)
	w := TelemetryWindow{
		Timestamp:                     time.Now().UTC().Format(time.RFC3339),
		WindowSeconds:                 15,
		CurrentRPS:                    2000.0,
		DeltaRPS:                      800.0,
		P50LatencyMs:                  800.0,
		P95LatencyMs:                  2500.0,
		LatencySlope:                  120.0,
		ErrorRate5xx:                  0.25,
		ActiveInstances:               2,
		CurrentConcurrencyPerInstance: 25.0,
		MarketplaceWebhookLagMs:       1200.0,
	}

	decision, _ := eng.AnalyzeSecond(w, time.Now())
	if decision.RecommendedMinInstances != scaler.HardMaxInstances {
		t.Fatalf("expected strict clamp to %d, got %d", scaler.HardMaxInstances, decision.RecommendedMinInstances)
	}
}

func TestCooldownHysteresisPreventsFlapping(t *testing.T) {
	eng := NewReasoningEngine(3)
	eng.SetCurrentAllocatedInstances(8)

	w := TelemetryWindow{
		Timestamp:                     time.Now().UTC().Format(time.RFC3339),
		WindowSeconds:                 15,
		CurrentRPS:                    5.0,
		DeltaRPS:                      -80.0,
		P50LatencyMs:                  120.0,
		P95LatencyMs:                  140.0,
		LatencySlope:                  -20.0,
		ErrorRate5xx:                  0.0,
		ActiveInstances:               8,
		CurrentConcurrencyPerInstance: 0.2,
		MarketplaceWebhookLagMs:       110.0,
	}

	// Tick 1: HOLD (2s remaining)
	_, r1 := eng.AnalyzeSecond(w, time.Now())
	if r1.ScalingAction != "HOLD" || r1.CooldownSecondsRemaining != 2 {
		t.Fatalf("tick 1: expected HOLD (2s remaining), got %s (%ds)", r1.ScalingAction, r1.CooldownSecondsRemaining)
	}

	// Tick 2: HOLD (1s remaining)
	_, r2 := eng.AnalyzeSecond(w, time.Now())
	if r2.ScalingAction != "HOLD" || r2.CooldownSecondsRemaining != 1 {
		t.Fatalf("tick 2: expected HOLD (1s remaining), got %s (%ds)", r2.ScalingAction, r2.CooldownSecondsRemaining)
	}

	// Tick 3: Cooldown satisfied -> graceful SCALE_DOWN
	_, r3 := eng.AnalyzeSecond(w, time.Now())
	if r3.ScalingAction != "SCALE_DOWN" || r3.InstancesDelta >= 0 {
		t.Fatalf("tick 3: expected SCALE_DOWN with negative delta, got %s (%d)", r3.ScalingAction, r3.InstancesDelta)
	}
}

func TestWatchdogCircuitBreakerIntegration(t *testing.T) {
	s := scaler.NewCloudRunScaler(scaler.Config{
		ServiceName: "pulseguard-store",
		DryRun:      true,
	})
	wd := scaler.NewWatchdog(s)

	res := wd.ExecuteWithTimeout(context.Background(), func(ctx context.Context) (scaler.AgentDecision, error) {
		return scaler.AgentDecision{}, errors.New("simulated reasoning engine failure")
	})

	if !res.FailsafeEngaged {
		t.Fatalf("expected FailsafeEngaged=true")
	}
	if res.Status != "FAILSAFE_ENGAGED: Native Autoscaler Active" {
		t.Fatalf("unexpected status: %s", res.Status)
	}
	if res.MinInstances != 1 {
		t.Fatalf("expected fallback min instances 1, got %d", res.MinInstances)
	}
}
