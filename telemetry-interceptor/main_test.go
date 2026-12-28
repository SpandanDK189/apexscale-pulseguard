package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/SpandanDK189/pulseguard/telemetry-interceptor/interceptor"
)

func TestEndToEndNonProxyIngestionEndpoints(t *testing.T) {
	window := interceptor.NewSlidingWindow(15)
	handler, _ := NewServer(window, nil)
	srv := httptest.NewServer(handler)
	defer srv.Close()

	now := time.Now().UTC()

	// 1. OTLP trace
	otlpBody, _ := json.Marshal(map[string]interface{}{
		"resourceSpans": []map[string]interface{}{
			{
				"scopeSpans": []map[string]interface{}{
					{
						"spans": []map[string]interface{}{
							{
								"spanId":            "s1",
								"startTimeUnixNano": now.Add(-150 * time.Millisecond).UnixNano(),
								"endTimeUnixNano":   now.UnixNano(),
								"attributes": []map[string]interface{}{
									{"key": "http.route", "value": map[string]interface{}{"stringValue": "/api/checkout"}},
									{"key": "http.request.method", "value": map[string]interface{}{"stringValue": "POST"}},
									{"key": "http.response.status_code", "value": map[string]interface{}{"intValue": "200"}},
									{"key": "pulseguard.active_instances", "value": map[string]interface{}{"intValue": "4"}},
								},
							},
						},
					},
				},
			},
		},
	})
	resp, err := http.Post(srv.URL+"/ingest/otlp/v1/traces", "application/json", bytes.NewReader(otlpBody))
	if err != nil || resp.StatusCode != http.StatusAccepted {
		t.Fatalf("OTLP traces ingest failed: resp=%v err=%v", resp, err)
	}
	_ = resp.Body.Close()

	// 2. LB log (503)
	lbBody := `{"path":"/api/checkout","method":"POST","status_code":503,"latency_ms":520,"channel":"amazon","active_instances":4}`
	resp, err = http.Post(srv.URL+"/ingest/lb-logs", "application/json", bytes.NewBufferString(lbBody))
	if err != nil || resp.StatusCode != http.StatusAccepted {
		t.Fatalf("LB logs ingest failed: resp=%v err=%v", resp, err)
	}
	_ = resp.Body.Close()

	// 3. Prometheus push (2 requests)
	promBody := "http_requests_total{route=\"/api/products\",method=\"GET\",status=\"200\"} 2\nhttp_request_duration_ms{route=\"/api/products\"} 110\ncloud_run_active_instances 4\n"
	resp, err = http.Post(srv.URL+"/ingest/prometheus", "text/plain", bytes.NewBufferString(promBody))
	if err != nil || resp.StatusCode != http.StatusAccepted {
		t.Fatalf("Prometheus ingest failed: resp=%v err=%v", resp, err)
	}
	_ = resp.Body.Close()

	// 4. Cloud Monitoring push (1 request + instance_count=4)
	cmBody := `{"timeSeries":[{"metric":{"type":"run.googleapis.com/container/instance_count"},"points":[{"interval":{"endTime":"` + now.Format(time.RFC3339) + `"},"value":{"int64Value":"4"}}]},{"metric":{"type":"run.googleapis.com/request_count","labels":{"response_code_class":"2xx"}},"resource":{"type":"cloud_run_revision","labels":{"service_name":"pulseguard-store"}},"points":[{"interval":{"endTime":"` + now.Format(time.RFC3339) + `"},"value":{"int64Value":"1"}}]}]}`
	resp, err = http.Post(srv.URL+"/ingest/cloud-monitoring", "application/json", bytes.NewBufferString(cmBody))
	if err != nil || resp.StatusCode != http.StatusAccepted {
		t.Fatalf("Cloud Monitoring ingest failed: resp=%v err=%v", resp, err)
	}
	_ = resp.Body.Close()

	// 5. Query /telemetry/window
	wResp, err := http.Get(srv.URL + "/telemetry/window")
	if err != nil || wResp.StatusCode != http.StatusOK {
		t.Fatalf("window GET failed: resp=%v err=%v", wResp, err)
	}
	var summary interceptor.TelemetryPayload
	if err := json.NewDecoder(wResp.Body).Decode(&summary); err != nil {
		t.Fatalf("decode window failed: %v", err)
	}
	_ = wResp.Body.Close()

	if summary.CurrentRPS <= 0 {
		t.Fatalf("expected CurrentRPS > 0, got %f", summary.CurrentRPS)
	}
	if summary.P95LatencyMs <= 0 {
		t.Fatalf("expected P95LatencyMs > 0, got %f", summary.P95LatencyMs)
	}
	if summary.ErrorRate5xx <= 0 {
		t.Fatalf("expected ErrorRate5xx > 0 (from 503 LB log), got %f", summary.ErrorRate5xx)
	}
	if summary.ActiveInstances != 4 {
		t.Fatalf("expected ActiveInstances == 4, got %d", summary.ActiveInstances)
	}

	// 6. Query /ingest/status
	sResp, err := http.Get(srv.URL + "/ingest/status")
	if err != nil || sResp.StatusCode != http.StatusOK {
		t.Fatalf("ingest status GET failed: resp=%v err=%v", sResp, err)
	}
	var statusPayload struct {
		Sources map[string]int64 `json:"sources"`
	}
	if err := json.NewDecoder(sResp.Body).Decode(&statusPayload); err != nil {
		t.Fatalf("decode ingest status failed: %v", err)
	}
	_ = sResp.Body.Close()

	if statusPayload.Sources["otel_traces"] != 1 ||
		statusPayload.Sources["lb_logs"] != 1 ||
		statusPayload.Sources["prometheus"] != 2 ||
		statusPayload.Sources["cloud_monitoring"] != 1 {
		t.Fatalf("unexpected source counters: %+v", statusPayload.Sources)
	}
}
