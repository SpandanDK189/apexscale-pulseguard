package engine

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/SpandanDK189/pulseguard/agent-core/scaler"
)

func TestSanitizeDecisionBlocksHallucinations(t *testing.T) {
	// 1. Out-of-bounds instances, injected channels, NaN/Inf, oversized reasoning.
	hugeReasoning := strings.Repeat("x", 720)
	high := SanitizeDecision(scaler.AgentDecision{
		SurgeDetected:           true,
		ConfidenceScore:         1.7,
		PredictedPeakRPS:        math.Inf(1),
		RecommendedMinInstances: 999,
		LockExternalInventory:   true,
		LockChannels:            []string{"AMAZON", "ebay", "DROP TABLE", "ondc", "amazon"},
		Reasoning:               hugeReasoning,
		ActionRequired:          true,
	})
	if high.RecommendedMinInstances != scaler.HardMaxInstances {
		t.Fatalf("expected clamp to 15, got %d", high.RecommendedMinInstances)
	}
	if high.ConfidenceScore != 1.0 {
		t.Fatalf("expected confidence clamped to 1.0, got %v", high.ConfidenceScore)
	}
	if high.PredictedPeakRPS != 0 {
		t.Fatalf("expected Inf peak RPS sanitized to 0, got %v", high.PredictedPeakRPS)
	}
	if utf8.RuneCountInString(high.Reasoning) != 500 {
		t.Fatalf("expected reasoning truncated to 500 runes, got %d", utf8.RuneCountInString(high.Reasoning))
	}
	if len(high.LockChannels) != 2 || high.LockChannels[0] != "amazon" || high.LockChannels[1] != "ondc" {
		t.Fatalf("expected strictly filtered channels [amazon ondc], got %v", high.LockChannels)
	}

	// 2. Zero / negative instances clamped to 1; low confidence blocks action_required.
	low := SanitizeDecision(scaler.AgentDecision{
		SurgeDetected:           true,
		ConfidenceScore:         0.62,
		PredictedPeakRPS:        -42,
		RecommendedMinInstances: -10,
		LockExternalInventory:   true,
		LockChannels:            []string{"unknown_marketplace"},
		ActionRequired:          true,
	})
	if low.RecommendedMinInstances != scaler.HardMinInstances {
		t.Fatalf("expected clamp to 1, got %d", low.RecommendedMinInstances)
	}
	if low.ActionRequired {
		t.Fatalf("expected ActionRequired=false when confidence 0.62 < 0.85")
	}
	if low.PredictedPeakRPS != 0 {
		t.Fatalf("expected negative peak RPS clamped to 0, got %v", low.PredictedPeakRPS)
	}
	if len(low.LockChannels) != 2 || low.LockChannels[0] != "amazon" || low.LockChannels[1] != "flipkart" {
		t.Fatalf("expected safe default channels [amazon flipkart], got %v", low.LockChannels)
	}

	// 3. NaN confidence -> 0, action blocked.
	nanDec := SanitizeDecision(scaler.AgentDecision{
		ConfidenceScore:         math.NaN(),
		RecommendedMinInstances: 0,
		ActionRequired:          true,
	})
	if nanDec.ConfidenceScore != 0 || nanDec.ActionRequired || nanDec.RecommendedMinInstances != 1 {
		t.Fatalf("expected NaN confidence sanitized safely, got %+v", nanDec)
	}
}

func TestWatchdog2000msFailSafeOnSlowOrMalformedGemini(t *testing.T) {
	// Malformed non-JSON Vertex response trips strict failsafe.
	badSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		resp := map[string]interface{}{
			"candidates": []map[string]interface{}{
				{"content": map[string]interface{}{"parts": []map[string]interface{}{{"text": "not valid json {{"}}}},
			},
		}
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer badSrv.Close()

	badClient := NewVertexAIClient(VertexAIConfig{
		ProjectID:     "pulseguard-apexscale",
		BaseURL:       badSrv.URL,
		TokenProvider: fakeTokenProvider{token: "tok"},
	})
	engBad := NewReasoningEngine(ScaleDownCooldownSeconds)
	engBad.SetLLMReasoner(badClient, true)

	cs := scaler.NewCloudRunScaler(scaler.Config{ServiceName: "pulseguard-store", DryRun: true})
	wd := scaler.NewWatchdog(cs)

	resBad := wd.ExecuteWithTimeout(context.Background(), func(ctx context.Context) (scaler.AgentDecision, error) {
		dec, _, err := engBad.AnalyzeSecondWithContext(ctx, TelemetryWindow{ActiveInstances: 1, CurrentRPS: 50}, time.Now())
		return dec, err
	})
	if !resBad.FailsafeEngaged || resBad.Status != "FAILSAFE_ENGAGED: Native Autoscaler Active" || cs.CurrentMinInstances() != 1 {
		t.Fatalf("expected failsafe on malformed JSON preserving instances=1, got %+v", resBad)
	}

	// Slow 2500ms Gemini response must trip Watchdog within ~2000ms budget.
	slowSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
			return
		case <-time.After(2500 * time.Millisecond):
		}
	}))
	defer slowSrv.Close()

	slowClient := NewVertexAIClient(VertexAIConfig{
		ProjectID:     "pulseguard-apexscale",
		BaseURL:       slowSrv.URL,
		TokenProvider: fakeTokenProvider{token: "tok"},
		Timeout:       2500 * time.Millisecond, // Intentionally capped by NewVertexAIClient to 1800ms.
	})
	engSlow := NewReasoningEngine(ScaleDownCooldownSeconds)
	engSlow.SetLLMReasoner(slowClient, true)

	start := time.Now()
	resSlow := wd.ExecuteWithTimeout(context.Background(), func(ctx context.Context) (scaler.AgentDecision, error) {
		dec, _, err := engSlow.AnalyzeSecondWithContext(ctx, TelemetryWindow{ActiveInstances: 1, CurrentRPS: 50}, time.Now())
		return dec, err
	})
	elapsed := time.Since(start)
	if !resSlow.FailsafeEngaged || resSlow.Status != "FAILSAFE_ENGAGED: Native Autoscaler Active" {
		t.Fatalf("expected failsafe on slow Gemini, got %+v", resSlow)
	}
	if elapsed >= 2100*time.Millisecond {
		t.Fatalf("expected watchdog to trip <= 2000ms (+100ms margin), took %v", elapsed)
	}
}
