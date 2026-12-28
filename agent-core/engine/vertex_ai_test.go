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

type fakeTokenProvider struct {
	token string
	err   error
}

func (f fakeTokenProvider) Token(context.Context) (string, error) { return f.token, f.err }
func (f fakeTokenProvider) ProjectID() string                     { return "pulseguard-apexscale" }
func (f fakeTokenProvider) AuthMode() string                      { return "workload_identity" }

func TestVertexAIClientStructuredOutputEvaluate(t *testing.T) {
	var (
		gotPath   string
		gotAuth   string
		gotMime   string
		hasSchema bool
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		var req map[string]interface{}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if gc, ok := req["generationConfig"].(map[string]interface{}); ok {
			gotMime, _ = gc["responseMimeType"].(string)
			_, hasSchema = gc["responseSchema"]
		}
		resp := map[string]interface{}{
			"candidates": []map[string]interface{}{
				{
					"content": map[string]interface{}{
						"parts": []map[string]interface{}{
							{
								"text": `{"surge_detected":true,"confidence_score":0.93,"predicted_peak_rps":210.5,"recommended_min_instances":7,"lock_external_inventory":true,"lock_channels":["amazon","flipkart"],"reasoning":"Correlated ΔRPS and webhook lag indicate flash-sale surge.","action_required":true,"failsafe_active":false}`,
							},
						},
					},
				},
			},
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer srv.Close()

	client := NewVertexAIClient(VertexAIConfig{
		ProjectID:     "pulseguard-apexscale",
		Region:        "asia-south1",
		Model:         "gemini-2.5-flash",
		BaseURL:       srv.URL,
		TokenProvider: fakeTokenProvider{token: "vertex-bearer-tok"},
		Timeout:       1200 * time.Millisecond,
	})

	dec, err := client.Evaluate(context.Background(), TelemetryWindow{
		WindowSeconds: 15,
		CurrentRPS:    110,
		DeltaRPS:      55,
		P95LatencyMs:  480,
	}, ForecastResult{PredictedPeakRPS: 210, SurgeProbability: 0.94})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	wantPath := "/v1/projects/pulseguard-apexscale/locations/asia-south1/publishers/google/models/gemini-2.5-flash:generateContent"
	if gotPath != wantPath {
		t.Fatalf("expected path %s, got %s", wantPath, gotPath)
	}
	if gotAuth != "Bearer vertex-bearer-tok" {
		t.Fatalf("expected Bearer auth header, got %q", gotAuth)
	}
	if gotMime != "application/json" || !hasSchema {
		t.Fatalf("expected responseMimeType=application/json and responseSchema, got mime=%q hasSchema=%v", gotMime, hasSchema)
	}
	if !dec.SurgeDetected || !dec.ActionRequired || dec.RecommendedMinInstances != 7 || dec.ConfidenceScore != 0.93 {
		t.Fatalf("unexpected parsed decision: %+v", dec)
	}
}

func TestVertexAIClientErrorAndTimeout(t *testing.T) {
	errSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "upstream quota exceeded", http.StatusTooManyRequests)
	}))
	defer errSrv.Close()

	client := NewVertexAIClient(VertexAIConfig{
		ProjectID:     "pulseguard-apexscale",
		BaseURL:       errSrv.URL,
		TokenProvider: fakeTokenProvider{token: "tok"},
		Timeout:       500 * time.Millisecond,
	})
	if _, err := client.Evaluate(context.Background(), TelemetryWindow{}, ForecastResult{}); err == nil || !strings.Contains(err.Error(), "429") {
		t.Fatalf("expected HTTP 429 error, got %v", err)
	}

	slowSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(350 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
	}))
	defer slowSrv.Close()

	fastClient := NewVertexAIClient(VertexAIConfig{
		ProjectID:     "pulseguard-apexscale",
		BaseURL:       slowSrv.URL,
		TokenProvider: fakeTokenProvider{token: "tok"},
		Timeout:       80 * time.Millisecond,
	})
	if _, err := fastClient.Evaluate(context.Background(), TelemetryWindow{}, ForecastResult{}); err == nil {
		t.Fatalf("expected timeout error from slow Vertex AI server")
	}
}
