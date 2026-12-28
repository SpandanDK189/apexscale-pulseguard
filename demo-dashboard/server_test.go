package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func setupTestDist(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	assetsDir := filepath.Join(dir, "assets")
	if err := os.MkdirAll(assetsDir, 0755); err != nil {
		t.Fatalf("mkdir assets: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "index.html"), []byte("<html>SPA-INDEX</html>"), 0644); err != nil {
		t.Fatalf("write index: %v", err)
	}
	if err := os.WriteFile(filepath.Join(assetsDir, "app.js"), []byte("console.log('ok');"), 0644); err != nil {
		t.Fatalf("write asset: %v", err)
	}
	return dir
}

func TestHealthzEndpoint(t *testing.T) {
	h := NewSPAHandler(setupTestDist(t))
	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), `"status":"OK"`) {
		t.Fatalf("unexpected body: %s", rec.Body.String())
	}
}

func TestServesExistingAssetAnd404ForMissingAsset(t *testing.T) {
	h := NewSPAHandler(setupTestDist(t))

	reqOK := httptest.NewRequest(http.MethodGet, "/assets/app.js", nil)
	recOK := httptest.NewRecorder()
	h.ServeHTTP(recOK, reqOK)
	if recOK.Code != http.StatusOK || !strings.Contains(recOK.Body.String(), "console.log('ok')") {
		t.Fatalf("expected asset served, got code=%d body=%q", recOK.Code, recOK.Body.String())
	}

	reqMiss := httptest.NewRequest(http.MethodGet, "/assets/missing.js", nil)
	recMiss := httptest.NewRecorder()
	h.ServeHTTP(recMiss, reqMiss)
	if recMiss.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for missing asset, got %d", recMiss.Code)
	}
}

func TestSPAFallbackServesIndexHTML(t *testing.T) {
	h := NewSPAHandler(setupTestDist(t))
	req := httptest.NewRequest(http.MethodGet, "/shadow-report", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "SPA-INDEX") {
		t.Fatalf("expected SPA index.html fallback, got %q", rec.Body.String())
	}
}
