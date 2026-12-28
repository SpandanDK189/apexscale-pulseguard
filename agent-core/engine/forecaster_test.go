package engine

import (
	"testing"
	"time"

	"github.com/SpandanDK189/pulseguard/agent-core/scaler"
)

func TestForecasterBaselineAndFlashSurge(t *testing.T) {
	f := NewTrafficForecaster(DefaultTrafficForecasterConfig())

	base := TelemetryWindow{
		Timestamp:                     time.Now().UTC().Format(time.RFC3339),
		WindowSeconds:                 15,
		CurrentRPS:                    5.0,
		DeltaRPS:                      0.0,
		P50LatencyMs:                  100.0,
		P95LatencyMs:                  130.0,
		LatencySlope:                  0.0,
		ErrorRate5xx:                  0.0,
		ActiveInstances:               1,
		CurrentConcurrencyPerInstance: 1.0,
		MarketplaceWebhookLagMs:       110.0,
	}
	resBase := f.Forecast(base)
	if resBase.SurgeProbability >= 0.5 {
		t.Fatalf("expected calm baseline surge probability < 0.5, got %v", resBase.SurgeProbability)
	}
	if resBase.RecommendedMinInstances != 1 {
		t.Fatalf("expected baseline RecommendedMinInstances=1, got %d", resBase.RecommendedMinInstances)
	}

	surge := TelemetryWindow{
		Timestamp:                     time.Now().UTC().Format(time.RFC3339),
		WindowSeconds:                 15,
		CurrentRPS:                    65.0,
		DeltaRPS:                      55.0,
		P50LatencyMs:                  320.0,
		P95LatencyMs:                  520.0,
		LatencySlope:                  32.0,
		ErrorRate5xx:                  0.03,
		ActiveInstances:               1,
		CurrentConcurrencyPerInstance: 8.5,
		MarketplaceWebhookLagMs:       700.0,
	}
	resSurge := f.Forecast(surge)
	if resSurge.SurgeProbability < 0.85 {
		t.Fatalf("expected high surge probability >= 0.85, got %v", resSurge.SurgeProbability)
	}
	if resSurge.RecommendedMinInstances <= 1 || resSurge.RecommendedMinInstances > scaler.HardMaxInstances {
		t.Fatalf("expected bounded surge scale recommendation in (1, 15], got %d", resSurge.RecommendedMinInstances)
	}
	if resSurge.RPSAcceleration <= 0 {
		t.Fatalf("expected positive AR(2) RPSAcceleration, got %v", resSurge.RPSAcceleration)
	}
}

func TestForecasterUpstreamLeadSignal(t *testing.T) {
	f := NewTrafficForecaster(DefaultTrafficForecasterConfig())

	// Seed initial endpoint baseline.
	f.Forecast(TelemetryWindow{
		WindowSeconds:   15,
		CurrentRPS:      15,
		DeltaRPS:        0,
		ActiveInstances: 1,
		MonitoredEndpoints: []EndpointMetric{
			{Endpoint: "/api/products", RPS: 10, P95Ms: 90},
			{Endpoint: "/api/checkout", RPS: 5, P95Ms: 120},
		},
	})

	// Catalog/browse surges strongly before checkout moves.
	res := f.Forecast(TelemetryWindow{
		WindowSeconds:   15,
		CurrentRPS:      40,
		DeltaRPS:        18,
		ActiveInstances: 1,
		MonitoredEndpoints: []EndpointMetric{
			{Endpoint: "/api/products", RPS: 35, P95Ms: 180},
			{Endpoint: "/api/checkout", RPS: 7, P95Ms: 140},
		},
	})
	if !res.UpstreamLeadSignal {
		t.Fatalf("expected UpstreamLeadSignal=true when /api/products surges ahead of /api/checkout, got %+v", res)
	}
}

func TestForecasterClampAndSub100msBudget(t *testing.T) {
	f := NewTrafficForecaster(DefaultTrafficForecasterConfig())
	start := time.Now()
	var last ForecastResult
	for i := 0; i < 500; i++ {
		last = f.Forecast(TelemetryWindow{
			WindowSeconds:                 15,
			CurrentRPS:                    1500.0 + float64(i),
			DeltaRPS:                      250.0,
			P95LatencyMs:                  1800.0,
			LatencySlope:                  60.0,
			ErrorRate5xx:                  0.2,
			ActiveInstances:               2,
			CurrentConcurrencyPerInstance: 20.0,
			MarketplaceWebhookLagMs:       900.0,
		})
		if last.RecommendedMinInstances < 1 || last.RecommendedMinInstances > scaler.HardMaxInstances {
			t.Fatalf("tick %d violated [1,15] clamp: %d", i, last.RecommendedMinInstances)
		}
		if last.ComputeLatencyMs >= 100.0 {
			t.Fatalf("tick %d exceeded 100ms budget: %.3fms", i, last.ComputeLatencyMs)
		}
	}
	totalElapsed := time.Since(start)
	if totalElapsed >= 100*time.Millisecond {
		t.Fatalf("expected 500 sequential forecasts under 100ms total, took %v", totalElapsed)
	}
}
