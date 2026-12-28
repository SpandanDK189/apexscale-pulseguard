package scaler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
)

func TestScalerADCWorkloadIdentityAndCaching(t *testing.T) {
	var calls int32
	metaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Metadata-Flavor") != "Google" {
			http.Error(w, "missing header", http.StatusForbidden)
			return
		}
		switch r.URL.Path {
		case "/computeMetadata/v1/instance/service-accounts/default/token":
			atomic.AddInt32(&calls, 1)
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"access_token": "scaler-wi-token",
				"expires_in":   3600,
			})
		case "/computeMetadata/v1/project/project-id":
			_, _ = w.Write([]byte("scaler-proj"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer metaSrv.Close()

	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", "")
	t.Setenv("GCP_PROJECT_ID", "")
	t.Setenv("GOOGLE_CLOUD_PROJECT", "")

	provider := NewADCTokenProvider(context.Background(), ADCConfig{
		MetadataBaseURL: metaSrv.URL,
		DefaultADCPath:  filepath.Join(t.TempDir(), "missing.json"),
	})

	if provider.AuthMode() != "workload_identity" {
		t.Fatalf("expected workload_identity, got %s", provider.AuthMode())
	}
	if provider.ProjectID() != "scaler-proj" {
		t.Fatalf("expected scaler-proj, got %s", provider.ProjectID())
	}

	tok1, err := provider.Token(context.Background())
	if err != nil || tok1 != "scaler-wi-token" {
		t.Fatalf("unexpected token: %q (err=%v)", tok1, err)
	}
	tok2, err := provider.Token(context.Background())
	if err != nil || tok2 != "scaler-wi-token" {
		t.Fatalf("unexpected cached token: %q (err=%v)", tok2, err)
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Fatalf("expected 1 metadata token call, got %d", got)
	}
}

func TestScalerADCAuthorizedUserRefreshToken(t *testing.T) {
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Errorf("parse form failed: %v", err)
		}
		if r.Form.Get("grant_type") != "refresh_token" {
			http.Error(w, "invalid grant", http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"access_token": "scaler-adc-token",
			"expires_in":   3600,
		})
	}))
	defer tokenSrv.Close()

	adcFile := filepath.Join(t.TempDir(), "adc.json")
	raw, _ := json.Marshal(map[string]string{
		"type":             "authorized_user",
		"client_id":        "cid",
		"client_secret":    "csecret",
		"refresh_token":    "rt-abc",
		"quota_project_id": "adc-scaler-proj",
	})
	if err := os.WriteFile(adcFile, raw, 0600); err != nil {
		t.Fatalf("failed to write adc file: %v", err)
	}

	deadMeta := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "not on gcp", http.StatusNotFound)
	}))
	defer deadMeta.Close()

	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", "")
	t.Setenv("GCP_PROJECT_ID", "")
	t.Setenv("GOOGLE_CLOUD_PROJECT", "")

	provider := NewADCTokenProvider(context.Background(), ADCConfig{
		MetadataBaseURL: deadMeta.URL,
		TokenEndpoint:   tokenSrv.URL,
		DefaultADCPath:  adcFile,
	})

	if provider.AuthMode() != "gcloud_adc" {
		t.Fatalf("expected gcloud_adc, got %s", provider.AuthMode())
	}
	tok, err := provider.Token(context.Background())
	if err != nil || tok != "scaler-adc-token" {
		t.Fatalf("expected scaler-adc-token, got %q (err=%v)", tok, err)
	}
}
