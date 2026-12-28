package adapters

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"log"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/SpandanDK189/pulseguard/telemetry-interceptor/interceptor"
)

type promSample struct {
	name   string
	labels map[string]string
	value  float64
}

func parsePromLine(line string) (promSample, bool) {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" || strings.HasPrefix(trimmed, "#") {
		return promSample{}, false
	}

	var metricPart, valuePart string
	labels := make(map[string]string)

	if lBrace := strings.IndexByte(trimmed, '{'); lBrace >= 0 {
		rBrace := strings.IndexByte(trimmed, '}')
		if rBrace <= lBrace {
			return promSample{}, false
		}
		metricPart = strings.TrimSpace(trimmed[:lBrace])
		labelStr := trimmed[lBrace+1 : rBrace]
		rest := strings.TrimSpace(trimmed[rBrace+1:])
		fields := strings.Fields(rest)
		if len(fields) == 0 {
			return promSample{}, false
		}
		valuePart = fields[0]

		for _, pair := range splitLabels(labelStr) {
			eq := strings.IndexByte(pair, '=')
			if eq <= 0 {
				continue
			}
			k := strings.TrimSpace(pair[:eq])
			v := strings.TrimSpace(pair[eq+1:])
			v = strings.Trim(v, `"`)
			labels[k] = v
		}
	} else {
		fields := strings.Fields(trimmed)
		if len(fields) < 2 {
			return promSample{}, false
		}
		metricPart = fields[0]
		valuePart = fields[1]
	}

	val, err := strconv.ParseFloat(valuePart, 64)
	if err != nil {
		return promSample{}, false
	}
	return promSample{name: metricPart, labels: labels, value: val}, true
}

func splitLabels(raw string) []string {
	var parts []string
	var buf strings.Builder
	inQuote := false
	escaped := false
	for i := 0; i < len(raw); i++ {
		ch := raw[i]
		if escaped {
			buf.WriteByte(ch)
			escaped = false
			continue
		}
		if ch == '\\' {
			escaped = true
			continue
		}
		if ch == '"' {
			inQuote = !inQuote
			buf.WriteByte(ch)
			continue
		}
		if ch == ',' && !inQuote {
			if s := strings.TrimSpace(buf.String()); s != "" {
				parts = append(parts, s)
			}
			buf.Reset()
			continue
		}
		buf.WriteByte(ch)
	}
	if s := strings.TrimSpace(buf.String()); s != "" {
		parts = append(parts, s)
	}
	return parts
}

func seriesKey(name string, labels map[string]string) string {
	keys := make([]string, 0, len(labels))
	for k := range labels {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	b.WriteString(name)
	for _, k := range keys {
		b.WriteByte('|')
		b.WriteString(k)
		b.WriteByte('=')
		b.WriteString(labels[k])
	}
	return b.String()
}

func labelOr(labels map[string]string, fallback string, keys ...string) string {
	for _, k := range keys {
		if v := strings.TrimSpace(labels[k]); v != "" {
			return v
		}
	}
	return fallback
}

// PrometheusParser parses Prometheus text exposition payloads and tracks counter deltas
// across consecutive scrapes.
type PrometheusParser struct {
	mu           sync.Mutex
	prevCounters map[string]float64
	prevDurSum   map[string]float64
	prevDurCount map[string]float64
}

// NewPrometheusParser creates a stateful, thread-safe Prometheus exposition parser.
func NewPrometheusParser() *PrometheusParser {
	return &PrometheusParser{
		prevCounters: make(map[string]float64),
		prevDurSum:   make(map[string]float64),
		prevDurCount: make(map[string]float64),
	}
}

// Parse computes counter deltas and gauge snapshots into normalized TelemetryRecords.
func (p *PrometheusParser) Parse(body []byte, now time.Time) []interceptor.TelemetryRecord {
	p.mu.Lock()
	defer p.mu.Unlock()

	var samples []promSample
	scanner := bufio.NewScanner(bytes.NewReader(body))
	for scanner.Scan() {
		if s, ok := parsePromLine(scanner.Text()); ok {
			samples = append(samples, s)
		}
	}

	activeInstances := 1
	queueDepth := 0
	defaultLatencyMs := 0.0
	latByEndpoint := make(map[string]float64)

	durSum := make(map[string]float64)
	durCount := make(map[string]float64)

	// Pass 1: gauges and duration histogram totals.
	for _, s := range samples {
		switch s.name {
		case "cloud_run_active_instances", "active_instances":
			if s.value >= 1 {
				activeInstances = int(s.value)
			}
		case "http_requests_in_flight", "queue_depth":
			if s.value >= 0 {
				queueDepth = int(s.value)
			}
		case "http_request_duration_ms":
			ep := labelOr(s.labels, "", "route", "endpoint", "path", "handler")
			if ep != "" {
				latByEndpoint[ep] = s.value
			} else {
				defaultLatencyMs = s.value
			}
		case "http_request_duration_seconds_sum":
			ep := labelOr(s.labels, "/", "route", "endpoint", "path", "handler")
			durSum[ep] += s.value
		case "http_request_duration_seconds_count":
			ep := labelOr(s.labels, "/", "route", "endpoint", "path", "handler")
			durCount[ep] += s.value
		}
	}

	// Derive average latency (ms) per endpoint from duration sum/count deltas.
	for ep, sumVal := range durSum {
		cntVal := durCount[ep]
		prevS, hadS := p.prevDurSum[ep]
		prevC, hadC := p.prevDurCount[ep]
		p.prevDurSum[ep] = sumVal
		p.prevDurCount[ep] = cntVal

		var dSum, dCnt float64
		if hadS && hadC && sumVal >= prevS && cntVal >= prevC {
			dSum = sumVal - prevS
			dCnt = cntVal - prevC
		} else {
			dSum = sumVal
			dCnt = cntVal
		}
		if dCnt > 0 && dSum >= 0 {
			latByEndpoint[ep] = (dSum / dCnt) * 1000.0
		}
	}

	// Pass 2: expand counter deltas for request counters.
	var records []interceptor.TelemetryRecord
	for _, s := range samples {
		if s.name != "http_requests_total" && s.name != "http_server_requests_total" {
			continue
		}
		key := seriesKey(s.name, s.labels)
		prev, seen := p.prevCounters[key]
		p.prevCounters[key] = s.value

		var delta float64
		if !seen {
			if s.value > float64(MaxSyntheticPerSeries) {
				// First scrape of a large cumulative counter: seed baseline without flooding.
				continue
			}
			delta = s.value
		} else if s.value >= prev {
			delta = s.value - prev
		} else {
			// Counter reset.
			delta = s.value
		}

		cnt := capCount(int(delta))
		if cnt == 0 {
			continue
		}

		ep := labelOr(s.labels, "/", "route", "endpoint", "path", "handler")
		method := strings.ToUpper(labelOr(s.labels, "GET", "method", "http_method"))
		channel := labelOr(s.labels, defaultIngestChannel, "channel")
		statusCode := http.StatusOK
		if stRaw := labelOr(s.labels, "", "status", "status_code", "code"); stRaw != "" {
			if parsed, err := strconv.Atoi(stRaw); err == nil && parsed > 0 {
				statusCode = parsed
			}
		}

		latMs := defaultLatencyMs
		if epLat, ok := latByEndpoint[ep]; ok && epLat > 0 {
			latMs = epLat
		}

		for i := 0; i < cnt; i++ {
			records = append(records, interceptor.TelemetryRecord{
				EventID:         GenerateUUIDv4(),
				Timestamp:       now.UTC(),
				Endpoint:        ep,
				HTTPMethod:      method,
				StatusCode:      statusCode,
				LatencyMs:       latMs,
				QueueDepth:      queueDepth,
				ActiveInstances: activeInstances,
				Channel:         channel,
			})
		}
	}

	return records
}

// PrometheusPushHandler handles POST /ingest/prometheus.
func PrometheusPushHandler(sink TelemetrySink, parser *PrometheusParser) http.HandlerFunc {
	if parser == nil {
		parser = NewPrometheusParser()
	}
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, 10<<20))
		if err != nil {
			http.Error(w, "Failed to read body", http.StatusBadRequest)
			return
		}
		records := parser.Parse(body, time.Now().UTC())
		accepted := sink.Ingest("prometheus", records)
		writeJSON(w, http.StatusAccepted, map[string]interface{}{
			"status":   "INGESTED",
			"source":   "prometheus",
			"accepted": accepted,
		})
	}
}

// PrometheusScraper periodically pulls metrics from a Prometheus /metrics endpoint.
type PrometheusScraper struct {
	scrapeURL string
	interval  time.Duration
	sink      TelemetrySink
	parser    *PrometheusParser
	client    *http.Client

	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// NewPrometheusScraper creates a pull-based Prometheus scraper.
func NewPrometheusScraper(scrapeURL string, interval time.Duration, sink TelemetrySink, parser *PrometheusParser, client *http.Client) *PrometheusScraper {
	if interval <= 0 {
		interval = 5 * time.Second
	}
	if parser == nil {
		parser = NewPrometheusParser()
	}
	if client == nil {
		client = &http.Client{Timeout: 3 * time.Second}
	}
	return &PrometheusScraper{
		scrapeURL: scrapeURL,
		interval:  interval,
		sink:      sink,
		parser:    parser,
		client:    client,
	}
}

// ScrapeOnce fetches and ingests one Prometheus scrape snapshot.
func (ps *PrometheusScraper) ScrapeOnce(ctx context.Context) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ps.scrapeURL, nil)
	if err != nil {
		return 0, err
	}
	resp, err := ps.client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("prometheus scrape returned HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 10<<20))
	if err != nil {
		return 0, err
	}
	records := ps.parser.Parse(body, time.Now().UTC())
	return ps.sink.Ingest("prometheus", records), nil
}

// Start begins scraping periodically in the background.
func (ps *PrometheusScraper) Start(parentCtx context.Context) {
	ctx, cancel := context.WithCancel(parentCtx)
	ps.cancel = cancel
	ps.wg.Add(1)
	go func() {
		defer ps.wg.Done()
		ticker := time.NewTicker(ps.interval)
		defer ticker.Stop()
		for {
			if _, err := ps.ScrapeOnce(ctx); err != nil && ctx.Err() == nil {
				log.Printf("[PrometheusScraper] scrape error (%s): %v", ps.scrapeURL, err)
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
}

// Stop stops the background scraper and waits for exit.
func (ps *PrometheusScraper) Stop() {
	if ps.cancel != nil {
		ps.cancel()
	}
	ps.wg.Wait()
}
