package replay

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"sync/atomic"
	"testing"
)

func makeWaveEvents(durationSec int, upstreamStart, checkoutStart *int) []TraceEvent {
	baseUp, surgeUp := 2, 16
	baseCh, surgeCh := 1, 16
	var events []TraceEvent
	for sec := 0; sec < durationSec; sec++ {
		nUp := baseUp
		if upstreamStart != nil && sec >= *upstreamStart {
			nUp = surgeUp
		}
		nCh := baseCh
		if checkoutStart != nil && sec >= *checkoutStart {
			nCh = surgeCh
		}
		for i := 0; i < nUp; i++ {
			events = append(events, TraceEvent{
				OffsetSec: float64(sec) + (float64(i)/float64(nUp))*0.8,
				Endpoint:  "/api/products",
				Method:    "GET",
				Channel:   "amazon",
				SKU:       DefaultSKU,
				Quantity:  1,
				Stage:     "upstream",
			})
		}
		for i := 0; i < nCh; i++ {
			events = append(events, TraceEvent{
				OffsetSec: float64(sec) + (float64(i)/float64(nCh))*0.8,
				Endpoint:  "/api/checkout",
				Method:    "POST",
				Channel:   "d2c",
				SKU:       DefaultSKU,
				Quantity:  1,
				Stage:     "checkout",
			})
		}
	}
	sort.SliceStable(events, func(i, j int) bool { return events[i].OffsetSec < events[j].OffsetSec })
	return events
}

func intPtr(v int) *int { return &v }

func TestLoadCSVAndJSONLTimestampFormats(t *testing.T) {
	dir := t.TempDir()

	csvPath := filepath.Join(dir, "trace.csv")
	csvData := "timestamp,endpoint,method,channel,sku,quantity\n" +
		"2026-12-25T10:00:05Z,/api/checkout,POST,flipkart,PROD-FLASH-001,2\n" +
		"2026-12-25T10:00:00Z,/api/products,GET,amazon,PROD-FLASH-001,1\n" +
		"2026-12-25T10:00:02Z,/cart/add,,ondc,,\n"
	if err := os.WriteFile(csvPath, []byte(csvData), 0644); err != nil {
		t.Fatal(err)
	}
	csvEvents, err := LoadTrace(csvPath, "", nil, nil)
	if err != nil {
		t.Fatalf("LoadTrace CSV failed: %v", err)
	}
	if len(csvEvents) != 3 {
		t.Fatalf("expected 3 CSV events, got %d", len(csvEvents))
	}
	if csvEvents[0].OffsetSec != 0 || csvEvents[1].OffsetSec != 2 || csvEvents[2].OffsetSec != 5 {
		t.Fatalf("unexpected offsets: %+v", csvEvents)
	}
	if csvEvents[0].Stage != "upstream" || csvEvents[1].Stage != "upstream" || csvEvents[2].Stage != "checkout" {
		t.Fatalf("unexpected stages: %+v", csvEvents)
	}
	if csvEvents[2].Quantity != 2 || csvEvents[1].Method != "GET" {
		t.Fatalf("unexpected inferred fields: %+v", csvEvents)
	}

	jsonlPath := filepath.Join(dir, "trace.jsonl")
	l1, _ := json.Marshal(map[string]interface{}{"timestamp": 1700000010000, "endpoint": "/order/create", "channel": "myntra"})
	l2, _ := json.Marshal(map[string]interface{}{"timestamp": 1700000000000, "endpoint": "/catalog/phones", "channel": "d2c"})
	l3, _ := json.Marshal(map[string]interface{}{"timestamp": 1700000005000, "endpoint": "/static/logo.png"})
	if err := os.WriteFile(jsonlPath, []byte(string(l1)+"\n"+string(l2)+"\n"+string(l3)+"\n"), 0644); err != nil {
		t.Fatal(err)
	}
	jEvents, err := LoadTrace(jsonlPath, "", nil, nil)
	if err != nil {
		t.Fatalf("LoadTrace JSONL failed: %v", err)
	}
	if jEvents[0].OffsetSec != 0 || jEvents[1].OffsetSec != 5 || jEvents[2].OffsetSec != 10 {
		t.Fatalf("unexpected JSONL offsets: %+v", jEvents)
	}
	if jEvents[0].Stage != "upstream" || jEvents[1].Stage != "other" || jEvents[2].Stage != "checkout" {
		t.Fatalf("unexpected JSONL stages: %+v", jEvents)
	}
	if jEvents[2].Method != "POST" {
		t.Fatalf("expected inferred POST, got %s", jEvents[2].Method)
	}
}

func TestSampleEarlyBrowseSurgeValidatesCloudRunOnly(t *testing.T) {
	path := filepath.Join("..", "sample_traces", "sample_early_browse_surge.csv")
	events, err := LoadTrace(path, "", nil, nil)
	if err != nil {
		t.Fatalf("load sample failed: %v", err)
	}
	res := AnalyzeTraceEvents(events, DefaultConfig(), filepath.Base(path))
	if res.Verdict != "VALIDATED_CLOUD_RUN_ONLY" || !res.BeatsCloudRun || res.BeatsGKE {
		t.Fatalf("unexpected verdict: %+v", res)
	}
	if res.LeadTimeSec == nil || *res.LeadTimeSec < 35.0 || *res.LeadTimeSec > 55.0 {
		t.Fatalf("expected lead time in [35, 55], got %v", res.LeadTimeSec)
	}
}

func TestSampleInstantCheckoutDropRecommendsPivot(t *testing.T) {
	path := filepath.Join("..", "sample_traces", "sample_instant_checkout_drop.jsonl")
	events, err := LoadTrace(path, "", nil, nil)
	if err != nil {
		t.Fatalf("load sample failed: %v", err)
	}
	res := AnalyzeTraceEvents(events, DefaultConfig(), filepath.Base(path))
	if res.Verdict != "PIVOT_RECOMMENDED" || res.BeatsCloudRun || res.BeatsGKE {
		t.Fatalf("unexpected verdict: %+v", res)
	}
	if res.LeadTimeSec == nil || *res.LeadTimeSec > 15.0 {
		t.Fatalf("expected lead time <= 15s, got %v", res.LeadTimeSec)
	}
	if len(res.PivotOptions) != 2 {
		t.Fatalf("expected 2 pivot options, got %d", len(res.PivotOptions))
	}
}

func TestGKEValidationAndInsufficientSignal(t *testing.T) {
	gkeEvents := makeWaveEvents(140, intPtr(25), intPtr(95))
	gkeRes := AnalyzeTraceEvents(gkeEvents, DefaultConfig(), "gke_case")
	if gkeRes.Verdict != "VALIDATED_CLOUD_RUN_AND_GKE" || !gkeRes.BeatsCloudRun || !gkeRes.BeatsGKE {
		t.Fatalf("expected GKE validation, got %+v", gkeRes)
	}
	if gkeRes.LeadTimeSec == nil || *gkeRes.LeadTimeSec <= 60.0 {
		t.Fatalf("expected lead time > 60s, got %v", gkeRes.LeadTimeSec)
	}

	flatEvents := makeWaveEvents(60, nil, nil)
	flatRes := AnalyzeTraceEvents(flatEvents, DefaultConfig(), "flat_case")
	if flatRes.Verdict != "INSUFFICIENT_SIGNAL" || flatRes.LeadTimeSec != nil {
		t.Fatalf("expected INSUFFICIENT_SIGNAL, got %+v", flatRes)
	}
}

func TestMultiTraceMedianAggregation(t *testing.T) {
	dir := t.TempDir()
	specs := []struct {
		name      string
		dur       int
		upS, chS  int
	}{
		{"t1.jsonl", 100, 25, 35},
		{"t2.jsonl", 120, 25, 70},
		{"t3.jsonl", 140, 25, 95},
	}
	var paths []string
	for _, sp := range specs {
		evs := makeWaveEvents(sp.dur, intPtr(sp.upS), intPtr(sp.chS))
		p := filepath.Join(dir, sp.name)
		f, err := os.Create(p)
		if err != nil {
			t.Fatal(err)
		}
		enc := json.NewEncoder(f)
		for _, ev := range evs {
			_ = enc.Encode(map[string]interface{}{
				"offset_sec": ev.OffsetSec,
				"endpoint":   ev.Endpoint,
				"method":     ev.Method,
				"channel":    ev.Channel,
			})
		}
		_ = f.Close()
		paths = append(paths, p)
	}

	report, err := AnalyzeTraces(paths, DefaultConfig(), "")
	if err != nil {
		t.Fatalf("AnalyzeTraces failed: %v", err)
	}
	agg := report.Aggregate
	if agg.Count != 3 || agg.ValidCount != 3 {
		t.Fatalf("expected 3/3 valid, got %d/%d", agg.ValidCount, agg.Count)
	}
	if !agg.BeatsCloudRun || agg.BeatsGKE || agg.Verdict != "VALIDATED_CLOUD_RUN_ONLY" {
		t.Fatalf("unexpected aggregate verdict: %+v", agg)
	}
	if agg.MedianLeadTimeS == nil || *agg.MedianLeadTimeS < 35.0 || *agg.MedianLeadTimeS > 55.0 {
		t.Fatalf("expected median in [35, 55], got %v", agg.MedianLeadTimeS)
	}
}

func TestReplayTraceWithMockServer(t *testing.T) {
	var checkoutCalls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/products":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"products":[]}`))
		case "/api/checkout":
			n := atomic.AddInt32(&checkoutCalls, 1)
			switch n {
			case 1:
				w.WriteHeader(http.StatusServiceUnavailable)
			case 2:
				w.WriteHeader(http.StatusConflict)
			default:
				w.WriteHeader(http.StatusOK)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	events := []TraceEvent{
		{0.0, "/catalog/sale", "GET", "amazon", DefaultSKU, 1, "upstream"},
		{0.02, "/order/buy", "POST", "flipkart", DefaultSKU, 1, "checkout"},
		{0.04, "/order/buy", "POST", "ondc", DefaultSKU, 1, "checkout"},
		{0.06, "/order/buy", "POST", "d2c", DefaultSKU, 1, "checkout"},
	}

	res, err := ReplayTrace(context.Background(), events, ReplayOptions{
		TargetURL:          srv.URL,
		Speed:              2.0,
		UpstreamWarningSec: intPtr(0),
	})
	if err != nil {
		t.Fatalf("ReplayTrace failed: %v", err)
	}
	if res.TotalRequests != 4 {
		t.Fatalf("expected 4 requests, got %d", res.TotalRequests)
	}
	if res.Totals["200"] != 2 || res.Totals["503"] != 1 || res.Totals["409"] != 1 {
		t.Fatalf("unexpected totals: %+v", res.Totals)
	}
	if res.First503Sec == nil || res.LiveLeadTimeSec == nil {
		t.Fatalf("expected first_503_sec and live_lead_time_sec to be set: %+v", res)
	}
}
