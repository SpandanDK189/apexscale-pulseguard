package main

import (
	"bytes"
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

func TestAdminKillSwitchAndAuditEndpoints(t *testing.T) {
	agent := NewAgent(Config{
		CloudRunService: "pulseguard-store",
		DryRun:          true,
	})
	srv := httptest.NewServer(NewAdminHandler(agent.KillSwitch(), agent.AuditLogger()))
	defer srv.Close()

	// 1. Engage kill switch via admin endpoint
	resp, err := http.Post(srv.URL+"/admin/kill-switch/engage", "application/json", bytes.NewBufferString(`{"reason":"emergency freeze"}`))
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("engage failed: resp=%v err=%v", resp, err)
	}
	_ = resp.Body.Close()

	// 2. Verify GET /admin/kill-switch reports engaged=true
	resp, err = http.Get(srv.URL + "/admin/kill-switch")
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("get kill-switch failed: resp=%v err=%v", resp, err)
	}
	var ksState struct {
		Engaged bool   `json:"engaged"`
		Reason  string `json:"reason"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&ksState)
	_ = resp.Body.Close()
	if !ksState.Engaged || ksState.Reason != "emergency freeze" {
		t.Fatalf("unexpected kill-switch state: %+v", ksState)
	}

	// 3. Scaling tick must be halted while engaged
	surge := engine.TelemetryWindow{
		Timestamp:                     time.Now().UTC().Format(time.RFC3339),
		WindowSeconds:                 15,
		CurrentRPS:                    80.0,
		DeltaRPS:                      60.0,
		P50LatencyMs:                  300.0,
		P95LatencyMs:                  500.0,
		LatencySlope:                  35.0,
		ErrorRate5xx:                  0.03,
		ActiveInstances:               1,
		CurrentConcurrencyPerInstance: 9.0,
	}
	_, rep, res := agent.RunSingleTick(context.Background(), surge)
	if !res.FailsafeEngaged || !strings.HasPrefix(rep.WatchdogStatus, "KILL_SWITCH_ENGAGED") || agent.CurrentInstances() != 1 {
		t.Fatalf("expected kill switch to halt scaling, got res=%+v rep=%+v inst=%d", res, rep, agent.CurrentInstances())
	}

	// 4. Disengage kill switch
	resp, err = http.Post(srv.URL+"/admin/kill-switch/disengage", "application/json", nil)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("disengage failed: resp=%v err=%v", resp, err)
	}
	_ = resp.Body.Close()

	// 5. Verify audit chain endpoint reports valid chain with recorded entry
	resp, err = http.Get(srv.URL + "/admin/audit")
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("get audit failed: resp=%v err=%v", resp, err)
	}
	var auditResp struct {
		Count      int  `json:"count"`
		ChainValid bool `json:"chain_valid"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&auditResp)
	_ = resp.Body.Close()
	if auditResp.Count < 1 || !auditResp.ChainValid {
		t.Fatalf("unexpected audit response: %+v", auditResp)
	}
}

func TestRunSingleTickGKETargetHPAPatch(t *testing.T) {
	var (
		gotPath string
		gotAuth string
		gotMin  int
	)
	k8sSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		var body struct {
			Spec struct {
				MinReplicas int `json:"minReplicas"`
			} `json:"spec"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		gotMin = body.Spec.MinReplicas
		w.WriteHeader(http.StatusOK)
	}))
	defer k8sSrv.Close()

	agent := NewAgent(Config{
		Target:        "gke",
		GKEBackend:    "hpa",
		K8sAPIServer:  k8sSrv.URL,
		K8sNamespace:  "prod",
		K8sTargetName: "checkout-hpa",
		LiveScale:     true,
		TokenProvider: staticToken{token: "gke-agent-tok", mode: "k8s_service_account"},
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
	wantPath := "/apis/autoscaling/v2/namespaces/prod/horizontalpodautoscalers/checkout-hpa"
	if gotPath != wantPath {
		t.Fatalf("expected path %s, got %s", wantPath, gotPath)
	}
	if gotAuth != "Bearer gke-agent-tok" {
		t.Fatalf("expected Bearer gke-agent-tok, got %q", gotAuth)
	}
	if gotMin != agent.CurrentInstances() || gotMin <= 1 {
		t.Fatalf("expected scaled minReplicas == currentInstances (%d), got %d", agent.CurrentInstances(), gotMin)
	}
}

func TestShadowModeZeroMutationsAndHTTPEndpoints(t *testing.T) {
	var mutations int32
	storeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&mutations, 1)
		w.WriteHeader(http.StatusOK)
	}))
	defer storeSrv.Close()

	agent := NewAgent(Config{
		StoreURL:        storeSrv.URL,
		CloudRunService: "pulseguard-store",
		ShadowMode:      true,
		LiveScale:       true, // Must STILL execute zero mutations when ShadowMode=true!
		PilotCustomer:   "Pilot D2C",
		PilotEnv:        "staging",
	})

	apiSrv := httptest.NewServer(agent.HTTPHandler())
	defer apiSrv.Close()

	// Before first tick -> /shadow/latest returns 404.
	resp, err := http.Get(apiSrv.URL + "/shadow/latest")
	if err != nil || resp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 before first shadow tick, got resp=%v err=%v", resp, err)
	}
	if resp.Header.Get("Access-Control-Allow-Origin") != "*" {
		t.Fatalf("expected CORS header *, got %q", resp.Header.Get("Access-Control-Allow-Origin"))
	}
	_ = resp.Body.Close()

	// Run surge tick in Shadow Mode.
	surge := engine.TelemetryWindow{
		Timestamp:                     time.Now().UTC().Format(time.RFC3339),
		WindowSeconds:                 15,
		CurrentRPS:                    120.0,
		DeltaRPS:                      75.0,
		P50LatencyMs:                  380.0,
		P95LatencyMs:                  820.0,
		LatencySlope:                  35.0,
		ErrorRate5xx:                  0.08,
		ActiveInstances:               1,
		CurrentConcurrencyPerInstance: 9.0,
		MarketplaceWebhookLagMs:       700.0,
	}
	_, rep, res := agent.RunSingleTick(context.Background(), surge)
	if !strings.HasPrefix(rep.WatchdogStatus, "SHADOW_READ_ONLY") || !strings.HasPrefix(res.Status, "SHADOW_OBSERVED") {
		t.Fatalf("unexpected shadow status: rep=%q res=%q", rep.WatchdogStatus, res.Status)
	}
	if atomic.LoadInt32(&mutations) != 0 {
		t.Fatalf("shadow mode must execute ZERO mutations, got %d", mutations)
	}

	// GET /shadow/latest returns 200 v2 ShadowDecision.
	resp, err = http.Get(apiSrv.URL + "/shadow/latest")
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on /shadow/latest, got resp=%v err=%v", resp, err)
	}
	var latest engine.ShadowDecisionV2
	if err := json.NewDecoder(resp.Body).Decode(&latest); err != nil {
		t.Fatalf("decode /shadow/latest: %v", err)
	}
	_ = resp.Body.Close()
	if latest.SchemaVersion != "v2" || latest.Counterfactual.Prevented503s <= 0 {
		t.Fatalf("unexpected latest shadow decision: %+v", latest)
	}

	// GET /shadow/report returns 200 v2-shadow-report.
	resp, err = http.Get(apiSrv.URL + "/shadow/report")
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on /shadow/report, got resp=%v err=%v", resp, err)
	}
	var shadowRep engine.ShadowReportV2
	if err := json.NewDecoder(resp.Body).Decode(&shadowRep); err != nil {
		t.Fatalf("decode /shadow/report: %v", err)
	}
	_ = resp.Body.Close()
	if shadowRep.SchemaVersion != "v2-shadow-report" || shadowRep.DataProvenance != "AGENT_REPORT_API" || shadowRep.PilotMetadata.CustomerName != "Pilot D2C" {
		t.Fatalf("unexpected shadow report: %+v", shadowRep)
	}

	// POST /admin/calendar/evaluate.
	calBody := `{"baseline_rps":25,"now":"2026-11-20T11:50:00Z","events":[{"name":"Flash Drop","channel":"amazon","start_time":"2026-11-20T12:00:00Z","end_time":"2026-11-20T13:00:00Z","expected_multiplier":6,"lead_time_minutes":15}]}`
	resp, err = http.Post(apiSrv.URL+"/admin/calendar/evaluate", "application/json", bytes.NewBufferString(calBody))
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on /admin/calendar/evaluate, got resp=%v err=%v", resp, err)
	}
	var prewarm engine.PreWarmRecommendation
	if err := json.NewDecoder(resp.Body).Decode(&prewarm); err != nil {
		t.Fatalf("decode prewarm: %v", err)
	}
	_ = resp.Body.Close()
	if !prewarm.PreWarmActive || prewarm.RecommendedMinInstances <= 1 || prewarm.RecommendedMinInstances > 15 {
		t.Fatalf("unexpected prewarm response: %+v", prewarm)
	}

	// POST /admin/runbook.
	resp, err = http.Post(apiSrv.URL+"/admin/runbook", "application/json", bytes.NewBufferString(`{}`))
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on /admin/runbook, got resp=%v err=%v", resp, err)
	}
	var rb engine.IncidentRunbook
	if err := json.NewDecoder(resp.Body).Decode(&rb); err != nil {
		t.Fatalf("decode runbook: %v", err)
	}
	_ = resp.Body.Close()
	if rb.SchemaVersion != "v2-runbook" || rb.Markdown == "" {
		t.Fatalf("unexpected runbook response: %+v", rb)
	}
}
