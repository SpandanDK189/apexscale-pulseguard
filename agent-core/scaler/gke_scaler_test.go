package scaler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestGKEScalerHPALivePatchAndClamping(t *testing.T) {
	var (
		gotMethod string
		gotPath   string
		gotCT     string
		gotAuth   string
		gotMin    int
		gotMax    int
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.Path
		gotCT = r.Header.Get("Content-Type")
		gotAuth = r.Header.Get("Authorization")
		var body struct {
			Spec struct {
				MinReplicas int `json:"minReplicas"`
				MaxReplicas int `json:"maxReplicas"`
			} `json:"spec"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode failed: %v", err)
		}
		gotMin = body.Spec.MinReplicas
		gotMax = body.Spec.MaxReplicas
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"kind":"HorizontalPodAutoscaler"}`))
	}))
	defer srv.Close()

	audit := NewImmutableAuditLogger("", 50)
	g := NewGKEScaler(GKEConfig{
		APIServer:          srv.URL,
		Namespace:          "prod",
		TargetName:         "checkout-hpa",
		Backend:            GKEBackendHPA,
		DryRun:             false,
		LiveScale:          true,
		MaxReplicasCeiling: 50, // Must clamp to 30
		TokenProvider:      fakeTokenProvider{token: "k8s-tok", mode: "k8s_service_account"},
		AuditLogger:        audit,
	})

	res := g.ApplyDecision(context.Background(), AgentDecision{
		SurgeDetected:           true,
		ConfidenceScore:         0.94,
		RecommendedMinInstances: 24, // Must clamp to 15
		ActionRequired:          true,
		Reasoning:               "GKE flash sale surge",
	})
	if res.Status != "APPLIED" || res.FailsafeEngaged {
		t.Fatalf("unexpected result: %+v", res)
	}
	if gotMethod != http.MethodPatch {
		t.Fatalf("expected PATCH, got %s", gotMethod)
	}
	wantPath := "/apis/autoscaling/v2/namespaces/prod/horizontalpodautoscalers/checkout-hpa"
	if gotPath != wantPath {
		t.Fatalf("expected path %s, got %s", wantPath, gotPath)
	}
	if gotCT != "application/merge-patch+json" {
		t.Fatalf("expected merge-patch+json, got %q", gotCT)
	}
	if gotAuth != "Bearer k8s-tok" {
		t.Fatalf("expected Bearer k8s-tok, got %q", gotAuth)
	}
	if gotMin != 15 || gotMax != 30 || g.CurrentMinInstances() != 15 {
		t.Fatalf("expected clamped min=15 max=30, got min=%d max=%d state=%d", gotMin, gotMax, g.CurrentMinInstances())
	}
	if err := audit.VerifyChain(); err != nil {
		t.Fatalf("audit chain invalid: %v", err)
	}
}

func TestGKEScalerKEDAScaledObjectPatch(t *testing.T) {
	var (
		gotPath string
		gotMin  int
		gotMax  int
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		var body struct {
			Spec struct {
				MinReplicaCount int `json:"minReplicaCount"`
				MaxReplicaCount int `json:"maxReplicaCount"`
			} `json:"spec"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode failed: %v", err)
		}
		gotMin = body.Spec.MinReplicaCount
		gotMax = body.Spec.MaxReplicaCount
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	g := NewGKEScaler(GKEConfig{
		APIServer:          srv.URL,
		Namespace:          "prod",
		TargetName:         "checkout-keda",
		Backend:            GKEBackendKEDA,
		DryRun:             false,
		LiveScale:          true,
		MaxReplicasCeiling: 40,
		TokenProvider:      fakeTokenProvider{token: "keda-tok", mode: "k8s_service_account"},
	})

	res := g.ApplyDecision(context.Background(), AgentDecision{
		SurgeDetected:           true,
		ConfidenceScore:         0.91,
		RecommendedMinInstances: 8,
		ActionRequired:          true,
		Reasoning:               "KEDA pre-warm",
	})
	if res.Status != "APPLIED" || res.FailsafeEngaged {
		t.Fatalf("unexpected KEDA result: %+v", res)
	}
	wantPath := "/apis/keda.sh/v1alpha1/namespaces/prod/scaledobjects/checkout-keda"
	if gotPath != wantPath {
		t.Fatalf("expected path %s, got %s", wantPath, gotPath)
	}
	if gotMin != 8 || gotMax != 30 {
		t.Fatalf("expected min=8 max=30, got min=%d max=%d", gotMin, gotMax)
	}
}

func TestGKEScalerInClusterSATokenFile(t *testing.T) {
	tokFile := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokFile, []byte("in-cluster-jwt-token\n"), 0600); err != nil {
		t.Fatal(err)
	}
	p := NewKubeFileTokenProvider(tokFile, "gke-proj")
	tok, err := p.Token(context.Background())
	if err != nil || tok != "in-cluster-jwt-token" {
		t.Fatalf("unexpected token: %q (err=%v)", tok, err)
	}
	if p.AuthMode() != "k8s_service_account" || p.ProjectID() != "gke-proj" {
		t.Fatalf("unexpected provider metadata: mode=%s proj=%s", p.AuthMode(), p.ProjectID())
	}
}

func TestGKEScalerDryRunGuardAndKillSwitch(t *testing.T) {
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	ks := NewAtomicKillSwitch("")
	g := NewGKEScaler(GKEConfig{
		APIServer:     srv.URL,
		Namespace:     "prod",
		TargetName:    "checkout-hpa",
		Backend:       GKEBackendHPA,
		DryRun:        false,
		LiveScale:     false,
		TokenProvider: fakeTokenProvider{token: "tok", mode: "k8s_service_account"},
		KillSwitch:    ks,
	})

	surge := AgentDecision{
		SurgeDetected:           true,
		ConfidenceScore:         0.95,
		RecommendedMinInstances: 6,
		ActionRequired:          true,
		Reasoning:               "guard test",
	}

	r1 := g.ApplyDecision(context.Background(), surge)
	if r1.Status != "APPLIED" || atomic.LoadInt32(&hits) != 0 {
		t.Fatalf("dry-run guard failed: res=%+v hits=%d", r1, hits)
	}

	ks.Engage("freeze GKE")
	r2 := g.ApplyDecision(context.Background(), surge)
	if !r2.FailsafeEngaged || !strings.HasPrefix(r2.Status, "KILL_SWITCH_ENGAGED") || atomic.LoadInt32(&hits) != 0 {
		t.Fatalf("kill switch failed: res=%+v hits=%d", r2, hits)
	}
}

func TestGKEScalerFailsafeOnAPIErrorAndWatchdogTimeout(t *testing.T) {
	errSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "k8s error", http.StatusInternalServerError)
	}))
	defer errSrv.Close()

	gErr := NewGKEScaler(GKEConfig{
		APIServer:     errSrv.URL,
		Namespace:     "prod",
		TargetName:    "checkout-hpa",
		LiveScale:     true,
		TokenProvider: fakeTokenProvider{token: "tok", mode: "k8s_service_account"},
	})
	resErr := gErr.ApplyDecision(context.Background(), AgentDecision{
		SurgeDetected:           true,
		ConfidenceScore:         0.95,
		RecommendedMinInstances: 7,
		ActionRequired:          true,
	})
	if !resErr.FailsafeEngaged || resErr.Status != "FAILSAFE_ENGAGED: Native Autoscaler Active" || gErr.CurrentMinInstances() != 1 {
		t.Fatalf("expected failsafe on HTTP 500, got %+v", resErr)
	}

	slowSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(3 * time.Second):
			w.WriteHeader(http.StatusOK)
		case <-r.Context().Done():
		}
	}))
	defer slowSrv.Close()

	gSlow := NewGKEScaler(GKEConfig{
		APIServer:     slowSrv.URL,
		Namespace:     "prod",
		TargetName:    "checkout-hpa",
		LiveScale:     true,
		TokenProvider: fakeTokenProvider{token: "tok", mode: "k8s_service_account"},
		Timeout:       2500 * time.Millisecond,
	})
	wd := NewWatchdog(gSlow)
	resTimeout := wd.ExecuteWithTimeout(context.Background(), func(ctx context.Context) (AgentDecision, error) {
		return AgentDecision{
			SurgeDetected:           true,
			ConfidenceScore:         0.95,
			RecommendedMinInstances: 7,
			ActionRequired:          true,
		}, nil
	})
	if !resTimeout.FailsafeEngaged || resTimeout.Status != "FAILSAFE_ENGAGED: Native Autoscaler Active" {
		t.Fatalf("expected watchdog failsafe on slow K8s PATCH, got %+v", resTimeout)
	}

	// Verify auth failure path too.
	gAuth := NewGKEScaler(GKEConfig{
		APIServer:     errSrv.URL,
		Namespace:     "prod",
		TargetName:    "checkout-hpa",
		LiveScale:     true,
		TokenProvider: fakeTokenProvider{err: errors.New("missing SA token"), mode: "k8s_service_account"},
	})
	resAuth := gAuth.ApplyDecision(context.Background(), AgentDecision{
		SurgeDetected:           true,
		ConfidenceScore:         0.95,
		RecommendedMinInstances: 4,
		ActionRequired:          true,
	})
	if !resAuth.FailsafeEngaged || resAuth.Status != "FAILSAFE_ENGAGED: Native Autoscaler Active" {
		t.Fatalf("expected failsafe on auth error, got %+v", resAuth)
	}
}
