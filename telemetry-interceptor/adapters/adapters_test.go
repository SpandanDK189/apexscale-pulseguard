package adapters

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/SpandanDK189/pulseguard/telemetry-interceptor/interceptor"
)

type fakeProvider struct {
	token   string
	project string
	mode    string
}

func (f fakeProvider) Token(context.Context) (string, error) { return f.token, nil }
func (f fakeProvider) ProjectID() string                     { return f.project }
func (f fakeProvider) AuthMode() string                      { return f.mode }

func TestOTLPTracesParsingAndLatency(t *testing.T) {
	now := time.Now().UTC()
	start := now.Add(-250 * time.Millisecond).UnixNano()
	end := now.UnixNano()

	payload, _ := json.Marshal(map[string]interface{}{
		"resourceSpans": []map[string]interface{}{
			{
				"resource": map[string]interface{}{
					"attributes": []map[string]interface{}{
						{"key": "pulseguard.active_instances", "value": map[string]interface{}{"intValue": "4"}},
					},
				},
				"scopeSpans": []map[string]interface{}{
					{
						"spans": []map[string]interface{}{
							{
								"spanId":            "abc123",
								"name":              "POST /api/checkout",
								"startTimeUnixNano": start,
								"endTimeUnixNano":   end,
								"attributes": []map[string]interface{}{
									{"key": "http.route", "value": map[string]interface{}{"stringValue": "/api/checkout"}},
									{"key": "http.request.method", "value": map[string]interface{}{"stringValue": "post"}},
									{"key": "http.response.status_code", "value": map[string]interface{}{"intValue": "200"}},
									{"key": "pulseguard.channel", "value": map[string]interface{}{"stringValue": "amazon"}},
								},
							},
							{
								"spanId":            "err456",
								"name":              "/api/pay",
								"startTimeUnixNano": start,
								"endTimeUnixNano":   end,
								"status":            map[string]interface{}{"code": 2},
							},
						},
					},
				},
			},
		},
	})

	records, err := ParseOTLPTraces(payload, now)
	if err != nil {
		t.Fatalf("ParseOTLPTraces failed: %v", err)
	}
	if len(records) != 2 {
		t.Fatalf("expected 2 records, got %d", len(records))
	}

	r0 := records[0]
	if r0.Endpoint != "/api/checkout" || r0.HTTPMethod != "POST" || r0.StatusCode != 200 || r0.Channel != "amazon" || r0.ActiveInstances != 4 {
		t.Fatalf("unexpected r0: %+v", r0)
	}
	if r0.LatencyMs < 240.0 || r0.LatencyMs > 260.0 {
		t.Fatalf("expected ~250ms latency, got %.2f", r0.LatencyMs)
	}

	r1 := records[1]
	if r1.StatusCode != 500 || r1.Endpoint != "/api/pay" {
		t.Fatalf("expected fallback 500 on status.code=2, got %+v", r1)
	}
}

func TestOTLPMetricsParsing(t *testing.T) {
	now := time.Now().UTC()
	payload := []byte(`{
		"resourceMetrics": [{
			"resource": {"attributes": [{"key": "pulseguard.channel", "value": {"stringValue": "flipkart"}}]},
			"scopeMetrics": [{
				"metrics": [
					{
						"name": "http.server.active_instances",
						"gauge": {"dataPoints": [{"asInt": "3"}]}
					},
					{
						"name": "http.server.request.duration",
						"unit": "s",
						"histogram": {"dataPoints": [{
							"count": "2",
							"sum": 0.6,
							"attributes": [{"key": "http.route", "value": {"stringValue": "/api/checkout"}}]
						}]}
					},
					{
						"name": "http.server.requests",
						"sum": {"dataPoints": [{
							"asInt": "3",
							"attributes": [
								{"key": "http.route", "value": {"stringValue": "/api/products"}},
								{"key": "http.request.method", "value": {"stringValue": "GET"}},
								{"key": "http.response.status_code", "value": {"intValue": "200"}}
							]
						}]}
					}
				]
			}]
		}]
	}`)

	records, err := ParseOTLPMetrics(payload, now)
	if err != nil {
		t.Fatalf("ParseOTLPMetrics failed: %v", err)
	}
	if len(records) != 5 {
		t.Fatalf("expected 5 records (3 sum + 2 histogram), got %d", len(records))
	}
	if records[0].ActiveInstances != 3 || records[0].Channel != "flipkart" {
		t.Fatalf("unexpected first record: %+v", records[0])
	}
	if records[0].LatencyMs < 299.0 || records[0].LatencyMs > 301.0 {
		t.Fatalf("expected ~300ms mean latency from histogram, got %.2f", records[0].LatencyMs)
	}
}

func TestLBLogsGCPCloudLoggingAndPubSubEnvelope(t *testing.T) {
	now := time.Now().UTC()

	// 1. Pub/Sub push envelope wrapping a Cloud Logging entry.
	inner := `{"insertId":"log-1","timestamp":"` + now.Format(time.RFC3339) + `","httpRequest":{"requestMethod":"POST","requestUrl":"https://api.example.com/api/checkout?x=1","status":503,"latency":"0.485s"},"labels":{"channel":"ondc"}}`
	env := `{"message":{"data":"` + base64.StdEncoding.EncodeToString([]byte(inner)) + `"}}`

	recs, err := ParseLBLogs([]byte(env), now)
	if err != nil {
		t.Fatalf("ParseLBLogs pubsub failed: %v", err)
	}
	if len(recs) != 1 {
		t.Fatalf("expected 1 record, got %d", len(recs))
	}
	if recs[0].Endpoint != "/api/checkout" || recs[0].HTTPMethod != "POST" || recs[0].StatusCode != 503 || recs[0].Channel != "ondc" {
		t.Fatalf("unexpected pubsub record: %+v", recs[0])
	}
	if recs[0].LatencyMs < 484.0 || recs[0].LatencyMs > 486.0 {
		t.Fatalf("expected 485ms latency, got %.2f", recs[0].LatencyMs)
	}

	// 2. NDJSON generic Envoy/NGINX batch.
	ndjson := strings.Join([]string{
		`{"path":"/api/products","method":"GET","status_code":200,"latency_ms":95,"channel":"d2c","active_instances":2}`,
		`{"endpoint":"/api/checkout","http_method":"POST","response_code":200,"duration_ms":210,"channel":"myntra"}`,
	}, "\n")
	ndRecs, err := ParseLBLogs([]byte(ndjson), now)
	if err != nil {
		t.Fatalf("ParseLBLogs NDJSON failed: %v", err)
	}
	if len(ndRecs) != 2 || ndRecs[0].ActiveInstances != 2 || ndRecs[1].Channel != "myntra" {
		t.Fatalf("unexpected NDJSON records: %+v", ndRecs)
	}
}

func TestPrometheusParserDeltasAndScraper(t *testing.T) {
	parser := NewPrometheusParser()
	now := time.Now().UTC()

	// Scrape 1: large counter (>200) seeds baseline without flooding.
	scrape1 := strings.Join([]string{
		`# HELP http_requests_total Total HTTP requests`,
		`http_requests_total{route="/api/checkout",method="POST",status="200",channel="amazon"} 1000`,
		`http_request_duration_seconds_sum{route="/api/checkout"} 100.0`,
		`http_request_duration_seconds_count{route="/api/checkout"} 1000`,
		`cloud_run_active_instances 2`,
		`http_requests_in_flight 5`,
	}, "\n")
	recs1 := parser.Parse([]byte(scrape1), now)
	if len(recs1) != 0 {
		t.Fatalf("expected 0 records on initial large baseline seed, got %d", len(recs1))
	}

	// Scrape 2: +4 requests taking +1.2s total => 300ms average each.
	scrape2 := strings.Join([]string{
		`http_requests_total{route="/api/checkout",method="POST",status="200",channel="amazon"} 1004`,
		`http_request_duration_seconds_sum{route="/api/checkout"} 101.2`,
		`http_request_duration_seconds_count{route="/api/checkout"} 1004`,
		`cloud_run_active_instances 5`,
		`http_requests_in_flight 8`,
	}, "\n")

	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		_, _ = w.Write([]byte(scrape2))
	}))
	defer srv.Close()

	window := interceptor.NewSlidingWindow(15)
	sink := NewInterceptorSink(window, nil)
	scraper := NewPrometheusScraper(srv.URL, time.Second, sink, parser, srv.Client())

	accepted, err := scraper.ScrapeOnce(context.Background())
	if err != nil {
		t.Fatalf("ScrapeOnce failed: %v", err)
	}
	if accepted != 4 || hits != 1 {
		t.Fatalf("expected 4 delta records from 1 scrape, got accepted=%d hits=%d", accepted, hits)
	}

	summary := window.ComputeSummary(time.Now().UTC())
	if summary.ActiveInstances != 5 {
		t.Fatalf("expected ActiveInstances=5, got %d", summary.ActiveInstances)
	}
	if summary.P95LatencyMs < 299.0 || summary.P95LatencyMs > 301.0 {
		t.Fatalf("expected ~300ms latency from delta, got %.2f", summary.P95LatencyMs)
	}
}

func TestCloudMonitoringTimeSeriesAndPoller(t *testing.T) {
	now := time.Now().UTC()
	endStr := now.Format(time.RFC3339)

	cmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer cm-token-123" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		filter := r.URL.Query().Get("filter")
		var resp string
		switch {
		case strings.Contains(filter, "request_count"):
			resp = `{"timeSeries":[{"metric":{"type":"run.googleapis.com/request_count","labels":{"response_code_class":"5xx"}},"resource":{"type":"cloud_run_revision","labels":{"service_name":"pulseguard-store"}},"points":[{"interval":{"endTime":"` + endStr + `"},"value":{"int64Value":"3"}}]}]}`
		case strings.Contains(filter, "request_latencies"):
			resp = `{"timeSeries":[{"metric":{"type":"run.googleapis.com/request_latencies"},"points":[{"interval":{"endTime":"` + endStr + `"},"value":{"distributionValue":{"count":"3","mean":420.5}}}]}]}`
		case strings.Contains(filter, "instance_count"):
			resp = `{"timeSeries":[{"metric":{"type":"run.googleapis.com/container/instance_count"},"points":[{"interval":{"endTime":"` + endStr + `"},"value":{"int64Value":"6"}}]}]}`
		default:
			resp = `{"timeSeries":[]}`
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(resp))
	}))
	defer cmSrv.Close()

	window := interceptor.NewSlidingWindow(15)
	sink := NewInterceptorSink(window, nil)
	poller := NewCloudMonitoringPoller(
		"pulseguard-apexscale",
		"pulseguard-store",
		15*time.Second,
		fakeProvider{token: "cm-token-123", project: "pulseguard-apexscale", mode: "workload_identity"},
		sink,
		cmSrv.URL,
		cmSrv.Client(),
	)

	accepted, err := poller.PollOnce(context.Background())
	if err != nil {
		t.Fatalf("PollOnce failed: %v", err)
	}
	if accepted != 3 {
		t.Fatalf("expected 3 records, got %d", accepted)
	}

	summary := window.ComputeSummary(time.Now().UTC())
	if summary.ActiveInstances != 6 || summary.ErrorRate5xx != 1.0 {
		t.Fatalf("unexpected summary: %+v", summary)
	}
	if summary.P95LatencyMs < 420.0 || summary.P95LatencyMs > 421.0 {
		t.Fatalf("expected ~420.5ms latency, got %.2f", summary.P95LatencyMs)
	}
}
