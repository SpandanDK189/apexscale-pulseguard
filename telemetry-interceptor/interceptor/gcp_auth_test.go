package interceptor

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

func generateEphemeralServiceAccountJSON(t *testing.T, tokenURI string) string {
	t.Helper()
	privKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("failed to generate RSA key: %v", err)
	}
	pkcs8Bytes, err := x509.MarshalPKCS8PrivateKey(privKey)
	if err != nil {
		t.Fatalf("failed to marshal PKCS8 key: %v", err)
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pkcs8Bytes})

	doc := map[string]string{
		"type":           "service_account",
		"project_id":     "test-sa-project",
		"private_key_id": "ephemeral-kid",
		"private_key":    string(pemBytes),
		"client_email":   "test-sa@test-sa-project.iam.gserviceaccount.com",
		"token_uri":      tokenURI,
	}
	data, err := json.Marshal(doc)
	if err != nil {
		t.Fatalf("failed to marshal SA JSON: %v", err)
	}
	filePath := filepath.Join(t.TempDir(), "sa.json")
	if err := os.WriteFile(filePath, data, 0600); err != nil {
		t.Fatalf("failed to write temp SA file: %v", err)
	}
	return filePath
}

func TestADCWorkloadIdentityAndCaching(t *testing.T) {
	var tokenCalls int32
	metaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Metadata-Flavor") != "Google" {
			t.Errorf("missing Metadata-Flavor: Google header")
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		switch r.URL.Path {
		case "/computeMetadata/v1/instance/service-accounts/default/token":
			atomic.AddInt32(&tokenCalls, 1)
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"access_token": "wi-test-token",
				"expires_in":   3600,
			})
		case "/computeMetadata/v1/project/project-id":
			_, _ = w.Write([]byte("wi-project-123"))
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
		DefaultADCPath:  filepath.Join(t.TempDir(), "nonexistent.json"),
	})

	if provider.AuthMode() != "workload_identity" {
		t.Fatalf("expected workload_identity, got %s", provider.AuthMode())
	}
	if provider.ProjectID() != "wi-project-123" {
		t.Fatalf("expected wi-project-123, got %s", provider.ProjectID())
	}

	tok1, err := provider.Token(context.Background())
	if err != nil || tok1 != "wi-test-token" {
		t.Fatalf("unexpected token: %q, err=%v", tok1, err)
	}
	tok2, err := provider.Token(context.Background())
	if err != nil || tok2 != "wi-test-token" {
		t.Fatalf("unexpected cached token: %q, err=%v", tok2, err)
	}
	if calls := atomic.LoadInt32(&tokenCalls); calls != 1 {
		t.Fatalf("expected 1 metadata token call (cached), got %d", calls)
	}
}

func TestADCServiceAccountJWTExchange(t *testing.T) {
	var sawAssertion bool
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Errorf("parse form failed: %v", err)
		}
		if r.Form.Get("grant_type") == "urn:ietf:params:oauth:grant-type:jwt-bearer" && r.Form.Get("assertion") != "" {
			sawAssertion = true
		}
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"access_token": "sa-jwt-token",
			"expires_in":   3600,
		})
	}))
	defer tokenSrv.Close()

	saPath := generateEphemeralServiceAccountJSON(t, tokenSrv.URL)
	t.Setenv("GCP_PROJECT_ID", "")
	t.Setenv("GOOGLE_CLOUD_PROJECT", "")

	provider := NewADCTokenProvider(context.Background(), ADCConfig{
		ExplicitCredentialsFile: saPath,
		TokenEndpoint:           tokenSrv.URL,
		MetadataBaseURL:         "http://127.0.0.1:1",
		DefaultADCPath:          filepath.Join(t.TempDir(), "nonexistent.json"),
	})

	if provider.AuthMode() != "env_credentials" {
		t.Fatalf("expected env_credentials, got %s", provider.AuthMode())
	}
	if provider.ProjectID() != "test-sa-project" {
		t.Fatalf("expected test-sa-project, got %s", provider.ProjectID())
	}

	tok, err := provider.Token(context.Background())
	if err != nil || tok != "sa-jwt-token" {
		t.Fatalf("expected sa-jwt-token, got %q (err=%v)", tok, err)
	}
	if !sawAssertion {
		t.Fatalf("expected signed JWT assertion in token request")
	}
}

func TestADCAuthorizedUserRefreshToken(t *testing.T) {
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Errorf("parse form failed: %v", err)
		}
		if r.Form.Get("grant_type") != "refresh_token" || r.Form.Get("refresh_token") != "rt-123" {
			http.Error(w, "bad grant", http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"access_token": "adc-user-token",
			"expires_in":   3600,
		})
	}))
	defer tokenSrv.Close()

	adcPath := filepath.Join(t.TempDir(), "application_default_credentials.json")
	doc := map[string]string{
		"type":             "authorized_user",
		"client_id":        "cid",
		"client_secret":    "csecret",
		"refresh_token":    "rt-123",
		"quota_project_id": "adc-proj",
	}
	raw, _ := json.Marshal(doc)
	if err := os.WriteFile(adcPath, raw, 0600); err != nil {
		t.Fatalf("failed to write temp ADC file: %v", err)
	}

	deadMeta := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "unavailable", http.StatusNotFound)
	}))
	defer deadMeta.Close()

	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", "")
	t.Setenv("GCP_PROJECT_ID", "")
	t.Setenv("GOOGLE_CLOUD_PROJECT", "")

	provider := NewADCTokenProvider(context.Background(), ADCConfig{
		MetadataBaseURL: deadMeta.URL,
		TokenEndpoint:   tokenSrv.URL,
		DefaultADCPath:  adcPath,
	})

	if provider.AuthMode() != "gcloud_adc" {
		t.Fatalf("expected gcloud_adc, got %s", provider.AuthMode())
	}
	if provider.ProjectID() != "adc-proj" {
		t.Fatalf("expected adc-proj, got %s", provider.ProjectID())
	}

	tok, err := provider.Token(context.Background())
	if err != nil || tok != "adc-user-token" {
		t.Fatalf("expected adc-user-token, got %q (err=%v)", tok, err)
	}
}

func TestADCGracefulNoneMode(t *testing.T) {
	deadMeta := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "no metadata", http.StatusNotFound)
	}))
	defer deadMeta.Close()

	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", "")

	provider := NewADCTokenProvider(context.Background(), ADCConfig{
		MetadataBaseURL: deadMeta.URL,
		DefaultADCPath:  filepath.Join(t.TempDir(), "missing.json"),
	})

	if provider.AuthMode() != "none" {
		t.Fatalf("expected none, got %s", provider.AuthMode())
	}
	if _, err := provider.Token(context.Background()); err == nil {
		t.Fatalf("expected error from Token() when AuthMode is none")
	}
}

type staticTestTokenProvider struct {
	token   string
	project string
	mode    string
}

func (s staticTestTokenProvider) Token(context.Context) (string, error) { return s.token, nil }
func (s staticTestTokenProvider) ProjectID() string                     { return s.project }
func (s staticTestTokenProvider) AuthMode() string                      { return s.mode }

func TestBigQueryStreamerUsesTokenProvider(t *testing.T) {
	var (
		gotAuth string
		gotPath string
		gotRows int
	)

	bqSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotPath = r.URL.Path
		var payload struct {
			Rows []struct {
				InsertID string                 `json:"insertId"`
				JSON     map[string]interface{} `json:"json"`
			} `json:"rows"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Errorf("decode body failed: %v", err)
		}
		gotRows = len(payload.Rows)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"kind": "bigquery#tableDataInsertAllResponse"})
	}))
	defer bqSrv.Close()

	t.Setenv("GCP_PROJECT_ID", "bq-test-proj")
	t.Setenv("BIGQUERY_DATASET", "ds_test")
	t.Setenv("BIGQUERY_TABLE", "tbl_test")

	streamer := NewBigQueryStreamerWithProvider(
		100,
		10,
		50*time.Millisecond,
		staticTestTokenProvider{token: "bq-bearer-xyz", project: "bq-test-proj", mode: "workload_identity"},
		bqSrv.URL,
	)

	streamer.Enqueue(TelemetryRecord{
		EventID:         "evt-1",
		Timestamp:       time.Now().UTC(),
		Endpoint:        "/api/checkout",
		HTTPMethod:      "POST",
		StatusCode:      200,
		LatencyMs:       123.4,
		QueueDepth:      2,
		ActiveInstances: 3,
		Channel:         "amazon",
	})
	streamer.Stop()

	if gotAuth != "Bearer bq-bearer-xyz" {
		t.Fatalf("expected Bearer bq-bearer-xyz, got %q", gotAuth)
	}
	wantPath := "/bigquery/v2/projects/bq-test-proj/datasets/ds_test/tables/tbl_test/insertAll"
	if gotPath != wantPath {
		t.Fatalf("expected path %s, got %s", wantPath, gotPath)
	}
	if gotRows != 1 {
		t.Fatalf("expected 1 streamed row, got %d", gotRows)
	}
}
