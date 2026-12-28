package scaler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"regexp"
	"sync/atomic"
	"testing"
	"time"
)

type fakeTokenProvider struct {
	token   string
	err     error
	project string
	mode    string
}

func (f fakeTokenProvider) Token(context.Context) (string, error) {
	if f.err != nil {
		return "", f.err
	}
	return f.token, nil
}
func (f fakeTokenProvider) ProjectID() string { return f.project }
func (f fakeTokenProvider) AuthMode() string  { return f.mode }

func TestClampingGuardrails(t *testing.T) {
	tests := []struct {
		input    int
		expected int
	}{
		{input: -5, expected: 1},
		{input: 0, expected: 1},
		{input: 1, expected: 1},
		{input: 8, expected: 8},
		{input: 15, expected: 15},
		{input: 25, expected: 15},
		{input: 100, expected: 15},
	}

	for _, tt := range tests {
		actual := ClampMinInstances(tt.input)
		if actual != tt.expected {
			t.Errorf("ClampMinInstances(%d) = %d; want %d", tt.input, actual, tt.expected)
		}
	}
}

func TestConfidenceGate(t *testing.T) {
	scaler := NewCloudRunScaler(Config{
		ServiceName: "target-store-service",
		DryRun:      true,
	})

	// Low confidence (< 0.85) should be ignored
	lowConfDecision := AgentDecision{
		SurgeDetected:           true,
		ConfidenceScore:         0.72,
		RecommendedMinInstances: 10,
		ActionRequired:          true,
	}

	res := scaler.ApplyDecision(context.Background(), lowConfDecision)
	if res.Status != "IGNORED_LOW_CONFIDENCE" {
		t.Fatalf("Expected IGNORED_LOW_CONFIDENCE, got %s", res.Status)
	}
	if res.MinInstances != 1 {
		t.Fatalf("Expected MinInstances to remain 1, got %d", res.MinInstances)
	}

	// High confidence (>= 0.85) should be applied and clamped
	highConfDecision := AgentDecision{
		SurgeDetected:           true,
		ConfidenceScore:         0.94,
		RecommendedMinInstances: 20, // should clamp to 15
		ActionRequired:          true,
		Reasoning:               "Flash sale traffic acceleration detected",
	}

	resHigh := scaler.ApplyDecision(context.Background(), highConfDecision)
	if resHigh.Status != "APPLIED" {
		t.Fatalf("Expected APPLIED, got %s", resHigh.Status)
	}
	if resHigh.MinInstances != 15 {
		t.Fatalf("Expected MinInstances clamped to 15, got %d", resHigh.MinInstances)
	}
}

func TestWatchdogTimeoutCircuitBreaker(t *testing.T) {
	scaler := NewCloudRunScaler(Config{
		ServiceName: "target-store-service",
		DryRun:      true,
	})
	watchdog := NewWatchdog(scaler)

	// Simulated slow agent call exceeding 2000ms
	slowDecisionFn := func(ctx context.Context) (AgentDecision, error) {
		select {
		case <-time.After(2500 * time.Millisecond):
			return AgentDecision{
				SurgeDetected:           true,
				ConfidenceScore:         0.95,
				RecommendedMinInstances: 8,
				ActionRequired:          true,
			}, nil
		case <-ctx.Done():
			return AgentDecision{}, ctx.Err()
		}
	}

	res := watchdog.ExecuteWithTimeout(context.Background(), slowDecisionFn)

	if !res.FailsafeEngaged {
		t.Fatalf("Expected FailsafeEngaged to be true on >2000ms call")
	}
	if res.Status != "FAILSAFE_ENGAGED: Native Autoscaler Active" {
		t.Fatalf("Expected FAILSAFE_ENGAGED status, got: %s", res.Status)
	}
}

func TestWatchdogErrorCircuitBreaker(t *testing.T) {
	scaler := NewCloudRunScaler(Config{
		ServiceName: "target-store-service",
		DryRun:      true,
	})
	watchdog := NewWatchdog(scaler)

	errDecisionFn := func(ctx context.Context) (AgentDecision, error) {
		return AgentDecision{}, errors.New("Gemini API connection error")
	}

	res := watchdog.ExecuteWithTimeout(context.Background(), errDecisionFn)

	if !res.FailsafeEngaged {
		t.Fatalf("Expected FailsafeEngaged to be true on error")
	}
	if res.Status != "FAILSAFE_ENGAGED: Native Autoscaler Active" {
		t.Fatalf("Expected FAILSAFE_ENGAGED status, got: %s", res.Status)
	}
}

func TestLiveScaleRequiresExplicitFlag(t *testing.T) {
	var hitCount int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hitCount, 1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	s := NewCloudRunScaler(Config{
		ProjectID:       "pulseguard-apexscale",
		Region:          "asia-south1",
		ServiceName:     "pulseguard-store",
		DryRun:          false,
		LiveScale:       false, // Must NOT issue HTTP PATCH
		CloudRunBaseURL: srv.URL,
		TokenProvider:   fakeTokenProvider{token: "tok", mode: "workload_identity"},
	})

	res := s.ApplyDecision(context.Background(), AgentDecision{
		SurgeDetected:           true,
		ConfidenceScore:         0.95,
		RecommendedMinInstances: 6,
		ActionRequired:          true,
		Reasoning:               "test guard",
	})
	if res.Status != "APPLIED" {
		t.Fatalf("expected APPLIED dry-run status, got %s", res.Status)
	}
	if atomic.LoadInt32(&hitCount) != 0 {
		t.Fatalf("expected 0 HTTP calls when LiveScale=false, got %d", hitCount)
	}
}

func TestLiveScalePatchesCloudRunV2WithAuthAndClamping(t *testing.T) {
	var (
		gotMethod string
		gotPath   string
		gotMask   string
		gotAuth   string
		gotMin    int
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.Path
		gotMask = r.URL.Query().Get("updateMask")
		gotAuth = r.Header.Get("Authorization")
		var body struct {
			Template struct {
				Scaling struct {
					MinInstanceCount int `json:"minInstanceCount"`
				} `json:"scaling"`
			} `json:"template"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode failed: %v", err)
		}
		gotMin = body.Template.Scaling.MinInstanceCount
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"done":false}`))
	}))
	defer srv.Close()

	s := NewCloudRunScaler(Config{
		ProjectID:       "pulseguard-apexscale",
		Region:          "asia-south1",
		ServiceName:     "pulseguard-store",
		DryRun:          false,
		LiveScale:       true,
		CloudRunBaseURL: srv.URL,
		TokenProvider:   fakeTokenProvider{token: "live-bearer-123", mode: "workload_identity"},
	})

	res := s.ApplyDecision(context.Background(), AgentDecision{
		SurgeDetected:           true,
		ConfidenceScore:         0.92,
		RecommendedMinInstances: 22, // Must clamp to 15
		ActionRequired:          true,
		Reasoning:               "Flash sale surge",
	})
	if res.Status != "APPLIED" || res.FailsafeEngaged {
		t.Fatalf("unexpected result: %+v", res)
	}
	if gotMethod != http.MethodPatch {
		t.Fatalf("expected PATCH, got %s", gotMethod)
	}
	wantPath := "/v2/projects/pulseguard-apexscale/locations/asia-south1/services/pulseguard-store"
	if gotPath != wantPath {
		t.Fatalf("expected path %s, got %s", wantPath, gotPath)
	}
	if gotMask != "template.scaling.minInstanceCount" {
		t.Fatalf("unexpected updateMask: %q", gotMask)
	}
	if gotAuth != "Bearer live-bearer-123" {
		t.Fatalf("unexpected Authorization header: %q", gotAuth)
	}
	if gotMin != 15 || s.CurrentMinInstances() != 15 {
		t.Fatalf("expected clamped minInstanceCount 15 (got body=%d, state=%d)", gotMin, s.CurrentMinInstances())
	}
}

func TestLiveScaleFailsafeOnAPIError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "internal error", http.StatusInternalServerError)
	}))
	defer srv.Close()

	s := NewCloudRunScaler(Config{
		ProjectID:       "pulseguard-apexscale",
		Region:          "asia-south1",
		ServiceName:     "pulseguard-store",
		DryRun:          false,
		LiveScale:       true,
		CloudRunBaseURL: srv.URL,
		TokenProvider:   fakeTokenProvider{token: "tok", mode: "workload_identity"},
	})

	res := s.ApplyDecision(context.Background(), AgentDecision{
		SurgeDetected:           true,
		ConfidenceScore:         0.95,
		RecommendedMinInstances: 7,
		ActionRequired:          true,
	})
	if !res.FailsafeEngaged || res.Status != "FAILSAFE_ENGAGED: Native Autoscaler Active" {
		t.Fatalf("expected FAILSAFE_ENGAGED, got %+v", res)
	}
	if s.CurrentMinInstances() != 1 || res.MinInstances != 1 {
		t.Fatalf("expected currentMin to remain 1, got state=%d result=%d", s.CurrentMinInstances(), res.MinInstances)
	}
}

func TestLiveScaleFailsafeOnAuthError(t *testing.T) {
	s := NewCloudRunScaler(Config{
		ProjectID:     "pulseguard-apexscale",
		Region:        "asia-south1",
		ServiceName:   "pulseguard-store",
		DryRun:        false,
		LiveScale:     true,
		TokenProvider: fakeTokenProvider{err: errors.New("metadata unreachable"), mode: "none"},
	})

	res := s.ApplyDecision(context.Background(), AgentDecision{
		SurgeDetected:           true,
		ConfidenceScore:         0.95,
		RecommendedMinInstances: 5,
		ActionRequired:          true,
	})
	if !res.FailsafeEngaged || res.Status != "FAILSAFE_ENGAGED: Native Autoscaler Active" {
		t.Fatalf("expected FAILSAFE_ENGAGED on auth failure, got %+v", res)
	}
}

func TestWatchdogCancelsSlowCloudRunPatch(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(3 * time.Second):
			w.WriteHeader(http.StatusOK)
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()

	s := NewCloudRunScaler(Config{
		ProjectID:       "pulseguard-apexscale",
		Region:          "asia-south1",
		ServiceName:     "pulseguard-store",
		DryRun:          false,
		LiveScale:       true,
		CloudRunBaseURL: srv.URL,
		TokenProvider:   fakeTokenProvider{token: "tok", mode: "workload_identity"},
		Timeout:         2500 * time.Millisecond,
	})
	watchdog := NewWatchdog(s)

	res := watchdog.ExecuteWithTimeout(context.Background(), func(ctx context.Context) (AgentDecision, error) {
		return AgentDecision{
			SurgeDetected:           true,
			ConfidenceScore:         0.96,
			RecommendedMinInstances: 8,
			ActionRequired:          true,
		}, nil
	})
	if !res.FailsafeEngaged || res.Status != "FAILSAFE_ENGAGED: Native Autoscaler Active" {
		t.Fatalf("expected watchdog failsafe on slow Cloud Run PATCH, got %+v", res)
	}
}

func TestGenerateUUIDv4Format(t *testing.T) {
	re := regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	id1 := generateUUIDv4()
	id2 := generateUUIDv4()
	if !re.MatchString(id1) {
		t.Fatalf("id1 %q is not a valid UUIDv4", id1)
	}
	if !re.MatchString(id2) {
		t.Fatalf("id2 %q is not a valid UUIDv4", id2)
	}
	if id1 == id2 {
		t.Fatalf("expected unique UUIDv4 values, got duplicate %q", id1)
	}
}
