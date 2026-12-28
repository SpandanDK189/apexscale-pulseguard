package scaler

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"hash/crc32"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
)

func TestKillSwitchEnvFileAndAtomicToggle(t *testing.T) {
	var patchCalls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&patchCalls, 1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	sentinelPath := filepath.Join(t.TempDir(), "pulseguard.halt")
	ks := NewAtomicKillSwitch(sentinelPath)
	audit := NewImmutableAuditLogger("", 50)

	s := NewCloudRunScaler(Config{
		ProjectID:       "pulseguard-apexscale",
		Region:          "asia-south1",
		ServiceName:     "pulseguard-store",
		DryRun:          false,
		LiveScale:       true,
		CloudRunBaseURL: srv.URL,
		TokenProvider:   fakeTokenProvider{token: "tok", mode: "workload_identity"},
		KillSwitch:      ks,
		AuditLogger:     audit,
	})

	surge := AgentDecision{
		SurgeDetected:           true,
		ConfidenceScore:         0.95,
		RecommendedMinInstances: 6,
		ActionRequired:          true,
		Reasoning:               "surge test",
	}

	// 1. Atomic in-memory toggle
	ks.Engage("manual halt")
	r1 := s.ApplyDecision(context.Background(), surge)
	if !r1.FailsafeEngaged || !strings.HasPrefix(r1.Status, "KILL_SWITCH_ENGAGED") || s.CurrentMinInstances() != 1 {
		t.Fatalf("atomic kill switch failed: %+v", r1)
	}
	ks.Disengage()

	// 2. Environment variable trigger
	t.Setenv("PULSEGUARD_KILL_SWITCH", "true")
	r2 := s.ApplyDecision(context.Background(), surge)
	if !r2.FailsafeEngaged || !strings.HasPrefix(r2.Status, "KILL_SWITCH_ENGAGED") {
		t.Fatalf("env kill switch failed: %+v", r2)
	}
	t.Setenv("PULSEGUARD_KILL_SWITCH", "")

	// 3. Sentinel file trigger
	if err := os.WriteFile(sentinelPath, []byte("incident INC-42"), 0600); err != nil {
		t.Fatal(err)
	}
	r3 := s.ApplyDecision(context.Background(), surge)
	if !r3.FailsafeEngaged || !strings.Contains(r3.Reasoning, "INC-42") {
		t.Fatalf("file kill switch failed: %+v", r3)
	}

	if atomic.LoadInt32(&patchCalls) != 0 {
		t.Fatalf("expected 0 Cloud Run PATCH calls while kill switch engaged, got %d", patchCalls)
	}
	if err := audit.VerifyChain(); err != nil {
		t.Fatalf("audit chain should be valid: %v", err)
	}
	if len(audit.Entries()) != 3 {
		t.Fatalf("expected 3 audit entries, got %d", len(audit.Entries()))
	}
}

func TestImmutableAuditLogHashChainAndTamperDetection(t *testing.T) {
	auditPath := filepath.Join(t.TempDir(), "audit.jsonl")
	logger := NewImmutableAuditLogger(auditPath, 100)

	if _, err := logger.Record(AuditEvent{
		TargetService:   "pulseguard-store",
		Action:          "SCALE_UP",
		PreviousMin:     1,
		TargetMin:       5,
		ConfidenceScore: 0.93,
		Status:          "APPLIED",
		Mode:            "live",
		Reasoning:       "First surge",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := logger.Record(AuditEvent{
		TargetService:   "pulseguard-store",
		Action:          "HOLD",
		PreviousMin:     5,
		TargetMin:       5,
		ConfidenceScore: 0.95,
		Status:          "NO_ACTION_REQUIRED",
		Mode:            "live",
		Reasoning:       "Holding peak",
	}); err != nil {
		t.Fatal(err)
	}

	if err := logger.VerifyChain(); err != nil {
		t.Fatalf("expected valid hash chain, got: %v", err)
	}

	raw, err := os.ReadFile(auditPath)
	if err != nil {
		t.Fatalf("expected persisted audit JSONL file: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected 2 JSONL lines, got %d", len(lines))
	}

	// Tamper with entry 1 and verify detection.
	entries := logger.Entries()
	entries[0].TargetMin = 99
	if err := VerifyAuditEntries(entries); err == nil {
		t.Fatalf("expected tamper detection error on modified TargetMin")
	}
}

func TestSecretManagerAccessAndCRC32CVerification(t *testing.T) {
	secretPlain := "super-secret-token-value"
	validCRC := crc32.Checksum([]byte(secretPlain), castagnoliTable)
	badCRC := validCRC + 1

	var returnBadCRC int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer sm-tok" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if r.URL.Path != "/v1/projects/pulseguard-apexscale/secrets/my-secret/versions/latest:access" {
			http.NotFound(w, r)
			return
		}
		crcVal := validCRC
		if atomic.LoadInt32(&returnBadCRC) == 1 {
			crcVal = badCRC
		}
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"payload": map[string]string{
				"data":       base64.StdEncoding.EncodeToString([]byte(secretPlain)),
				"dataCrc32c": strconv.FormatUint(uint64(crcVal), 10),
			},
		})
	}))
	defer srv.Close()

	client := NewSecretManagerClient(
		fakeTokenProvider{token: "sm-tok", mode: "workload_identity"},
		srv.URL,
		srv.Client(),
	)

	// Valid CRC32C passes.
	got, err := client.AccessSecretVersion(context.Background(), "pulseguard-apexscale", "my-secret", "latest")
	if err != nil || got != secretPlain {
		t.Fatalf("expected %q, got %q (err=%v)", secretPlain, got, err)
	}

	// Corrupted CRC32C is rejected.
	atomic.StoreInt32(&returnBadCRC, 1)
	if _, err := client.AccessSecretVersion(context.Background(), "pulseguard-apexscale", "my-secret", "latest"); err == nil {
		t.Fatalf("expected CRC32C mismatch error")
	}

	// ResolveSecretOrEnv falls back to local env var when secret ref env is unset.
	t.Setenv("TEST_SECRET_REF", "")
	t.Setenv("TEST_SECRET_FALLBACK", "local-dev-val")
	fb, err := client.ResolveSecretOrEnv(context.Background(), "pulseguard-apexscale", "TEST_SECRET_REF", "TEST_SECRET_FALLBACK")
	if err != nil || fb != "local-dev-val" {
		t.Fatalf("expected fallback local-dev-val, got %q (err=%v)", fb, err)
	}
}
