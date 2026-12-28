package engine

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestParseCalendarAndEvaluatePreWarm(t *testing.T) {
	raw := `[{"name":"Diwali Flash Drop","channel":"flipkart","start_time":"2026-11-20T12:00:00Z","end_time":"2026-11-20T13:00:00Z","expected_multiplier":8.0,"lead_time_minutes":15}]`
	events, err := ParseCalendarJSON([]byte(raw))
	if err != nil || len(events) != 1 {
		t.Fatalf("expected 1 valid event, got len=%d err=%v", len(events), err)
	}

	// Outside lead window -> inactive.
	farBefore, _ := time.Parse(time.RFC3339, "2026-11-20T10:00:00Z")
	recIdle := EvaluatePreWarm(farBefore, 20.0, events)
	if recIdle.PreWarmActive || recIdle.RecommendedMinInstances != 1 {
		t.Fatalf("expected inactive pre-warm outside window, got %+v", recIdle)
	}

	// Inside 15m lead window -> active and clamped to [1, 15].
	insideLead, _ := time.Parse(time.RFC3339, "2026-11-20T11:50:00Z")
	recActive := EvaluatePreWarm(insideLead, 30.0, events)
	if !recActive.PreWarmActive || recActive.RecommendedMinInstances <= 1 || recActive.RecommendedMinInstances > 15 {
		t.Fatalf("expected active pre-warm clamped [2,15], got %+v", recActive)
	}
	if recActive.ConfidenceScore < 0.85 {
		t.Fatalf("expected confidence >= 0.85, got %v", recActive.ConfidenceScore)
	}

	// Extreme multiplier clamped strictly to 15.
	events[0].ExpectedMultiplier = 500.0
	recMax := EvaluatePreWarm(insideLead, 100.0, events)
	if recMax.RecommendedMinInstances != 15 {
		t.Fatalf("expected clamp to 15, got %d", recMax.RecommendedMinInstances)
	}

	// Offline text parser fallback.
	parsedText, err := ParseCampaignText(context.Background(), "Amazon Great Sale 5x surge from 2026-11-21T10:00:00Z to 2026-11-21T12:00:00Z", nil)
	if err != nil || len(parsedText) != 1 || parsedText[0].Channel != "amazon" || parsedText[0].ExpectedMultiplier != 5.0 {
		t.Fatalf("unexpected fallback campaign text parse: events=%+v err=%v", parsedText, err)
	}
}

func TestRunbookGeneratorFallbackAndGeminiMock(t *testing.T) {
	se := NewShadowEngine(NewReasoningEngine(ScaleDownCooldownSeconds), 20)
	se.Observe(context.Background(), TelemetryWindow{
		Timestamp:               time.Now().UTC().Format(time.RFC3339),
		WindowSeconds:           15,
		CurrentRPS:              140,
		DeltaRPS:                90,
		P95LatencyMs:            1200,
		LatencySlope:            45,
		ErrorRate5xx:            0.1,
		ActiveInstances:         1,
		MarketplaceWebhookLagMs: 750,
	})
	report := se.BuildReport(PilotMetadata{
		CustomerName: "Acme Corp",
		ServiceName:  "checkout-service",
		Environment:  "staging",
		Region:       "asia-south1",
	})

	// 1. Deterministic offline fallback.
	det := NewRunbookGenerator(nil).GenerateFromShadowReport(context.Background(), report)
	if det.GeneratorSource != "deterministic_fallback" || det.SchemaVersion != "v2-runbook" {
		t.Fatalf("unexpected deterministic runbook: %+v", det)
	}
	if !strings.Contains(det.Markdown, "# Flash-Spike Resilience Runbook") || len(det.RemediationSteps) == 0 {
		t.Fatalf("expected complete markdown and remediation steps")
	}

	// 2. Gemini structured output mock.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		resp := map[string]interface{}{
			"candidates": []map[string]interface{}{
				{
					"content": map[string]interface{}{
						"parts": []map[string]interface{}{
							{
								"text": `{"severity":"SEV-1","title":"Gemini Flash Surge Postmortem","summary":"Sudden 140 RPS spike mitigated.","root_cause_hypotheses":["Cold start lag"],"prevented_impact":"Prevented 503 burst","remediation_steps":["Keep warm floor at 3"],"preventive_guardrails":["Keep 2000ms watchdog"]}`,
							},
						},
					},
				},
			},
		}
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer srv.Close()

	llm := NewVertexAIClient(VertexAIConfig{
		ProjectID:     "pulseguard-apexscale",
		BaseURL:       srv.URL,
		TokenProvider: fakeTokenProvider{token: "tok"},
	})
	rb := NewRunbookGenerator(llm).GenerateFromShadowReport(context.Background(), report)
	if rb.GeneratorSource != "vertex_ai_gemini" || rb.Severity != "SEV-1" || rb.Title != "Gemini Flash Surge Postmortem" {
		t.Fatalf("unexpected Gemini runbook: %+v", rb)
	}
}
