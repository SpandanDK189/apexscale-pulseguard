package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/SpandanDK189/pulseguard/agent-core/engine"
)

type staticToken struct {
	token string
	err   error
	mode  string
}

func (s staticToken) Token(context.Context) (string, error) { return s.token, s.err }
func (s staticToken) ProjectID() string                     { return "pulseguard-apexscale" }
func (s staticToken) AuthMode() string                      { return s.mode }

func TestRunSingleTickDryRunDispatchesStoreMutations(t *testing.T) {
	var scaleCalls, lockCalls int32
	storeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/scale":
			atomic.AddInt32(&scaleCalls, 1)
			w.WriteHeader(http.StatusOK)
		case "/api/inventory/lock":
			atomic.AddInt32(&lockCalls, 1)
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))
	defer storeSrv.Close()

	agent := NewAgent(Config{
		StoreURL:        storeSrv.URL,
		CloudRunService: "pulseguard-store",
		DryRun:          true,
		LiveScale:       false,
	})

	window := engine.TelemetryWindow{
		Timestamp:                     time.Now().UTC().Format(time.RFC3339),
		WindowSeconds:                 15,
		CurrentRPS:                    60.0,
		DeltaRPS:                      50.0,
		P50LatencyMs:                  300.0,
		P95LatencyMs:                  490.0,
		LatencySlope:                  30.0,
		ErrorRate5xx:                  0.02,
		ActiveInstances:               1,
		CurrentConcurrencyPerInstance: 8.5,
		MarketplaceWebhookLagMs:       650.0,
	}

	dec, rep, res := agent.RunSingleTick(context.Background(), window)
	if !dec.ActionRequired || res.FailsafeEngaged {
		t.Fatalf("expected action required without failsafe, got dec=%+v res=%+v", dec, res)
	}
	if !strings.HasPrefix(rep.WatchdogStatus, "PASS") {
		t.Fatalf("expected PASS watchdog status, got %q", rep.WatchdogStatus)
	}
	if agent.CurrentInstances() <= 1 {
		t.Fatalf("expected instances scaled up > 1, got %d", agent.CurrentInstances())
	}
	if atomic.LoadInt32(&scaleCalls) != 1 || atomic.LoadInt32(&lockCalls) != 1 {
		t.Fatalf("expected 1 scale and 1 lock call, got scale=%d lock=%d", scaleCalls, lockCalls)
	}
}

func TestRunSingleTickLiveScalePatchesCloudRunV2(t *testing.T) {
	var (
		gotMethod string
		gotPath   string
		gotAuth   string
		gotMin    int
	)

	crSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		var body struct {
			Template struct {
				Scaling struct {
					MinInstanceCount int `json:"minInstanceCount"`
				} `json:"scaling"`
			} `json:"template"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		gotMin = body.Template.Scaling.MinInstanceCount
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"done":false}`))
	}))
	defer crSrv.Close()

	agent := NewAgent(Config{
		GCPProject:      "pulseguard-apexscale",
		GCPRegion:       "asia-south1",
		CloudRunService: "pulseguard-store",
		LiveScale:       true,
		CloudRunBaseURL: crSrv.URL,
		TokenProvider:   staticToken{token: "go-agent-tok", mode: "workload_identity"},
	})

	window := engine.TelemetryWindow{
		Timestamp:                     time.Now().UTC().Format(time.RFC3339),
		WindowSeconds:                 15,
		CurrentRPS:                    60.0,
		DeltaRPS:                      50.0,
		P50LatencyMs:                  300.0,
		P95LatencyMs:                  490.0,
		LatencySlope:                  30.0,
		ErrorRate5xx:                  0.02,
		ActiveInstances:               1,
		CurrentConcurrencyPerInstance: 8.5,
		MarketplaceWebhookLagMs:       150.0,
	}

	dec, rep, res := agent.RunSingleTick(context.Background(), window)
	if res.FailsafeEngaged || dec.FailsafeActive {
		t.Fatalf("unexpected failsafe: res=%+v rep=%+v", res, rep)
	}
	if gotMethod != http.MethodPatch {
		t.Fatalf("expected PATCH, got %s", gotMethod)
	}
	wantPath := "/v2/projects/pulseguard-apexscale/locations/asia-south1/services/pulseguard-store"
	if gotPath != wantPath {
		t.Fatalf("expected path %s, got %s", wantPath, gotPath)
	}
	if gotAuth != "Bearer go-agent-tok" {
		t.Fatalf("expected Bearer go-agent-tok, got %q", gotAuth)
	}
	if gotMin != agent.CurrentInstances() || gotMin <= 1 {
		t.Fatalf("expected scaled minInstanceCount == currentInstances (%d), got %d", agent.CurrentInstances(), gotMin)
	}
}

func TestRunSingleTickLiveScaleFailsafeKeepsInstances(t *testing.T) {
	crSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "api error", http.StatusInternalServerError)
	}))
	defer crSrv.Close()

	agent := NewAgent(Config{
		GCPProject:      "pulseguard-apexscale",
		GCPRegion:       "asia-south1",
		CloudRunService: "pulseguard-store",
		LiveScale:       true,
		CloudRunBaseURL: crSrv.URL,
		TokenProvider:   staticToken{token: "tok", mode: "workload_identity"},
	})

	window := engine.TelemetryWindow{
		Timestamp:                     time.Now().UTC().Format(time.RFC3339),
		WindowSeconds:                 15,
		CurrentRPS:                    60.0,
		DeltaRPS:                      50.0,
		P50LatencyMs:                  300.0,
		P95LatencyMs:                  490.0,
		LatencySlope:                  30.0,
		ErrorRate5xx:                  0.02,
		ActiveInstances:               1,
		CurrentConcurrencyPerInstance: 8.5,
	}

	dec, rep, res := agent.RunSingleTick(context.Background(), window)
	if !res.FailsafeEngaged || !dec.FailsafeActive {
		t.Fatalf("expected failsafe engaged on HTTP 500, got res=%+v dec=%+v", res, dec)
	}
	if rep.WatchdogStatus != "FAILSAFE_ENGAGED: Native Autoscaler Active" {
		t.Fatalf("unexpected watchdog status: %q", rep.WatchdogStatus)
	}
	if agent.CurrentInstances() != 1 {
		t.Fatalf("expected currentInstances to remain 1 on failsafe, got %d", agent.CurrentInstances())
	}
}
