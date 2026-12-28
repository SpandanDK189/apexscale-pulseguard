// Package replay implements the PulseGuard real traffic trace replay runner
// and cold-start lead-time analyzer (SN-04 / Phase 1 Validation Gate).
package replay

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Default classification patterns and fixture defaults.
var (
	DefaultUpstreamPatterns = []string{
		"/products",
		"/catalog",
		"/browse",
		"/search",
		"/cart",
		"/home",
		"/category",
	}
	DefaultCheckoutPatterns = []string{
		"/checkout",
		"/order",
		"/payment",
		"/pay",
		"/purchase",
	}
	PivotOptions = []string{
		"Option A (ROADMAP.md): Pre-warm from marketing calendars, webhook events, or campaign signals.",
		"Option B (ROADMAP.md): Focus strictly on high-concurrency inventory contention & multi-channel stock locking.",
	}
)

const (
	DefaultSKU     = "PROD-FLASH-001"
	DefaultChannel = "d2c"
)

// TraceEvent is a normalized traffic event sorted by OffsetSec.
type TraceEvent struct {
	OffsetSec float64 `json:"offset_sec"`
	Endpoint  string  `json:"endpoint"`
	Method    string  `json:"method"`
	Channel   string  `json:"channel"`
	SKU       string  `json:"sku"`
	Quantity  int     `json:"quantity"`
	Stage     string  `json:"stage"` // "upstream" | "checkout" | "other"
}

// AnalysisConfig configures lead-time detection thresholds.
type AnalysisConfig struct {
	BaselineWindowSec    int      `json:"baseline_window_sec,omitempty"`
	RollingWindowSec     int      `json:"rolling_window_sec"`
	UpstreamMultiplier   float64  `json:"upstream_multiplier"`
	CheckoutMultiplier   float64  `json:"checkout_multiplier"`
	MinDeltaRPS          float64  `json:"min_delta_rps"`
	CapacityRPS          *float64 `json:"capacity_rps,omitempty"`
	CloudRunColdStartSec float64  `json:"cloud_run_cold_start_sec"`
	GKEColdStartSec      float64  `json:"gke_cold_start_sec"`
	UpstreamPatterns     []string `json:"upstream_patterns"`
	CheckoutPatterns     []string `json:"checkout_patterns"`
}

// DefaultConfig returns standard Phase 1 validation defaults.
func DefaultConfig() AnalysisConfig {
	return AnalysisConfig{
		RollingWindowSec:     3,
		UpstreamMultiplier:   2.5,
		CheckoutMultiplier:   2.5,
		MinDeltaRPS:          10.0,
		CloudRunColdStartSec: 30.0,
		GKEColdStartSec:      60.0,
		UpstreamPatterns:     append([]string(nil), DefaultUpstreamPatterns...),
		CheckoutPatterns:     append([]string(nil), DefaultCheckoutPatterns...),
	}
}

// TraceAnalysis contains the empirical analysis result for a single trace file.
type TraceAnalysis struct {
	Source                string         `json:"source"`
	TotalEvents           int            `json:"total_events"`
	DurationSec           int            `json:"duration_sec"`
	BaselineWindowSec     int            `json:"baseline_window_sec"`
	StageCounts           map[string]int `json:"stage_counts"`
	UpstreamBaselineRPS   float64        `json:"upstream_baseline_rps"`
	CheckoutBaselineRPS   float64        `json:"checkout_baseline_rps"`
	UpstreamThresholdRPS  float64        `json:"upstream_threshold_rps"`
	CheckoutThresholdRPS  float64        `json:"checkout_threshold_rps"`
	UpstreamWarningSec    *int           `json:"upstream_warning_sec"`
	CheckoutSaturationSec *int           `json:"checkout_saturation_sec"`
	LeadTimeSec           *float64       `json:"lead_time_sec"`
	UpstreamPeakSec       *int           `json:"upstream_peak_sec"`
	UpstreamPeakRPS       float64        `json:"upstream_peak_rps"`
	CheckoutPeakSec       *int           `json:"checkout_peak_sec"`
	CheckoutPeakRPS       float64        `json:"checkout_peak_rps"`
	PeakLagSec            *float64       `json:"peak_lag_sec"`
	XCorrLagSec           int            `json:"xcorr_lag_sec"`
	XCorrScore            float64        `json:"xcorr_score"`
	CloudRunColdStartSec  float64        `json:"cloud_run_cold_start_sec"`
	GKEColdStartSec       float64        `json:"gke_cold_start_sec"`
	BeatsCloudRun         bool           `json:"beats_cloud_run"`
	BeatsGKE              bool           `json:"beats_gke"`
	Verdict               string         `json:"verdict"`
	PivotOptions          []string       `json:"pivot_options"`
}

// AggregateStats summarizes lead times across multiple trace files.
type AggregateStats struct {
	Count            int      `json:"count"`
	ValidCount       int      `json:"valid_count"`
	MedianLeadTimeS  *float64 `json:"median_lead_time_sec"`
	MinLeadTimeS     *float64 `json:"min_lead_time_sec"`
	MaxLeadTimeS     *float64 `json:"max_lead_time_sec"`
	P25LeadTimeS     *float64 `json:"p25_lead_time_sec"`
	P75LeadTimeS     *float64 `json:"p75_lead_time_sec"`
	BeatsCloudRun    bool     `json:"beats_cloud_run"`
	BeatsGKE         bool     `json:"beats_gke"`
	Verdict          string   `json:"verdict"`
	PivotOptions     []string `json:"pivot_options"`
}

// FullReport is the JSON-serializable multi-trace Phase 1 validation report.
type FullReport struct {
	GeneratedAt string          `json:"generated_at"`
	Config      AnalysisConfig  `json:"config"`
	Traces      []TraceAnalysis `json:"traces"`
	Aggregate   AggregateStats  `json:"aggregate"`
	Replay      []ReplayResult  `json:"replay,omitempty"`
}

// ReplayOptions controls live HTTP replay execution.
type ReplayOptions struct {
	TargetURL          string
	Speed              float64
	PreservePaths      bool
	ConcurrencyLimit   int
	RequestTimeout     time.Duration
	UpstreamWarningSec *int
	HTTPClient         *http.Client
	ProgressCb         func(string)
}

// ReplaySecondStats holds per-second latency and status counters.
type ReplaySecondStats struct {
	S200  int     `json:"200"`
	S503  int     `json:"503"`
	S409  int     `json:"409"`
	S400  int     `json:"400"`
	Other int     `json:"other"`
	P50Ms float64 `json:"p50_ms"`
	P95Ms float64 `json:"p95_ms"`
}

// ReplayResult reports live HTTP replay outcomes.
type ReplayResult struct {
	Source             string                       `json:"source,omitempty"`
	TargetURL          string                       `json:"target_url"`
	Speed              float64                      `json:"speed"`
	PreservePaths      bool                         `json:"preserve_paths"`
	TotalRequests      int                          `json:"total_requests"`
	Totals             map[string]int               `json:"totals"`
	P50LatencyMs       float64                      `json:"p50_latency_ms"`
	P95LatencyMs       float64                      `json:"p95_latency_ms"`
	First503Sec        *float64                     `json:"first_503_sec"`
	UpstreamWarningSec *int                         `json:"upstream_warning_sec"`
	LiveLeadTimeSec    *float64                     `json:"live_lead_time_sec"`
	PerSecond          map[string]ReplaySecondStats `json:"per_second"`
}

// ClassifyStage maps an endpoint path into "checkout", "upstream", or "other".
func ClassifyStage(endpoint string, upstreamPatterns, checkoutPatterns []string) string {
	low := strings.ToLower(strings.TrimSpace(endpoint))
	for _, p := range checkoutPatterns {
		if strings.Contains(low, strings.ToLower(p)) {
			return "checkout"
		}
	}
	for _, p := range upstreamPatterns {
		if strings.Contains(low, strings.ToLower(p)) {
			return "upstream"
		}
	}
	return "other"
}

func parseNumericTimestamp(val interface{}) (float64, bool) {
	var num float64
	switch v := val.(type) {
	case bool:
		return 0, false
	case float64:
		num = v
	case float32:
		num = float64(v)
	case int:
		num = float64(v)
	case int64:
		num = float64(v)
	case json.Number:
		parsed, err := v.Float64()
		if err != nil {
			return 0, false
		}
		num = parsed
	case string:
		raw := strings.TrimSpace(v)
		if raw == "" {
			return 0, false
		}
		parsed, err := strconv.ParseFloat(raw, 64)
		if err != nil {
			return 0, false
		}
		num = parsed
	default:
		return 0, false
	}

	if math.IsNaN(num) || math.IsInf(num, 0) {
		return 0, false
	}
	if math.Abs(num) > 1e11 {
		num /= 1000.0
	}
	return num, true
}

func parseTimestampValue(row map[string]interface{}) (float64, error) {
	for _, key := range []string{"offset_sec", "t"} {
		if raw, ok := row[key]; ok && raw != nil && strings.TrimSpace(fmt.Sprint(raw)) != "" {
			if num, okNum := parseNumericTimestamp(raw); okNum {
				return num, nil
			}
			return 0, fmt.Errorf("invalid numeric %s: %v", key, raw)
		}
	}

	tsRaw, ok := row["timestamp"]
	if !ok || tsRaw == nil || strings.TrimSpace(fmt.Sprint(tsRaw)) == "" {
		return 0, fmt.Errorf("row missing timestamp / offset_sec / t: %v", row)
	}
	if num, okNum := parseNumericTimestamp(tsRaw); okNum {
		return num, nil
	}

	iso := strings.TrimSpace(fmt.Sprint(tsRaw))
	layouts := []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02T15:04:05.999999999",
		"2006-01-02T15:04:05",
		"2006-01-02 15:04:05.999999999",
		"2006-01-02 15:04:05",
	}
	for _, layout := range layouts {
		if dt, err := time.Parse(layout, iso); err == nil {
			return float64(dt.UnixNano()) / 1e9, nil
		}
	}
	return 0, fmt.Errorf("unsupported timestamp value: %q", iso)
}

func strField(row map[string]interface{}, keys ...string) string {
	for _, k := range keys {
		if v, ok := row[k]; ok && v != nil {
			s := strings.TrimSpace(fmt.Sprint(v))
			if s != "" {
				return s
			}
		}
	}
	return ""
}

func rowToRawEvent(row map[string]interface{}, upstreamPatterns, checkoutPatterns []string) (float64, TraceEvent, error) {
	ts, err := parseTimestampValue(row)
	if err != nil {
		return 0, TraceEvent{}, err
	}

	endpoint := strField(row, "endpoint", "path", "url")
	if endpoint == "" {
		endpoint = "/"
	}
	if !strings.HasPrefix(endpoint, "/") {
		endpoint = "/" + endpoint
	}

	stage := ClassifyStage(endpoint, upstreamPatterns, checkoutPatterns)
	method := strings.ToUpper(strField(row, "method", "http_method"))
	if method == "" {
		if stage == "checkout" {
			method = http.MethodPost
		} else {
			method = http.MethodGet
		}
	}

	channel := strField(row, "channel")
	if channel == "" {
		channel = DefaultChannel
	}
	sku := strField(row, "sku", "product_id")
	if sku == "" {
		sku = DefaultSKU
	}

	quantity := 1
	if qRaw, ok := row["quantity"]; ok && qRaw != nil && strings.TrimSpace(fmt.Sprint(qRaw)) != "" {
		if parsed, err := strconv.Atoi(strings.TrimSpace(fmt.Sprint(qRaw))); err == nil {
			quantity = parsed
		}
	}
	if quantity < 1 {
		quantity = 1
	} else if quantity > 5 {
		quantity = 5
	}

	return ts, TraceEvent{
		Endpoint: endpoint,
		Method:   method,
		Channel:  channel,
		SKU:      sku,
		Quantity: quantity,
		Stage:    stage,
	}, nil
}

func detectFormat(path string, fmtOverride string) (string, error) {
	if fmtOverride != "" {
		norm := strings.ToLower(strings.TrimSpace(fmtOverride))
		switch norm {
		case "csv":
			return "csv", nil
		case "jsonl", "ndjson":
			return "jsonl", nil
		default:
			return "", fmt.Errorf("unsupported trace format %q (expected csv or jsonl)", fmtOverride)
		}
	}
	ext := strings.ToLower(filepath.Ext(path))
	switch ext {
	case ".csv":
		return "csv", nil
	case ".jsonl", ".ndjson":
		return "jsonl", nil
	default:
		return "", fmt.Errorf("cannot infer format from extension %q for %s; pass -format csv|jsonl", ext, path)
	}
}

// LoadTrace loads and normalizes a CSV or JSONL/NDJSON trace sorted chronologically.
func LoadTrace(path string, fmtOverride string, upstreamPatterns, checkoutPatterns []string) ([]TraceEvent, error) {
	if len(upstreamPatterns) == 0 {
		upstreamPatterns = DefaultUpstreamPatterns
	}
	if len(checkoutPatterns) == 0 {
		checkoutPatterns = DefaultCheckoutPatterns
	}

	resolvedFmt, err := detectFormat(path, fmtOverride)
	if err != nil {
		return nil, err
	}

	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	var rawRows []map[string]interface{}
	if resolvedFmt == "csv" {
		reader := csv.NewReader(f)
		reader.FieldsPerRecord = -1
		header, err := reader.Read()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil, nil
			}
			return nil, err
		}
		for i := range header {
			header[i] = strings.TrimSpace(header[i])
		}
		for {
			rec, err := reader.Read()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				return nil, err
			}
			row := make(map[string]interface{}, len(header))
			nonEmpty := false
			for i, col := range header {
				val := ""
				if i < len(rec) {
					val = rec[i]
				}
				if strings.TrimSpace(val) != "" {
					nonEmpty = true
				}
				row[col] = val
			}
			if nonEmpty {
				rawRows = append(rawRows, row)
			}
		}
	} else {
		scanner := bufio.NewScanner(f)
		scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
		lineNo := 0
		for scanner.Scan() {
			lineNo++
			line := strings.TrimSpace(scanner.Text())
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			dec := json.NewDecoder(strings.NewReader(line))
			dec.UseNumber()
			var obj map[string]interface{}
			if err := dec.Decode(&obj); err != nil {
				return nil, fmt.Errorf("%s:%d: invalid JSON object: %w", path, lineNo, err)
			}
			rawRows = append(rawRows, obj)
		}
		if err := scanner.Err(); err != nil {
			return nil, err
		}
	}

	if len(rawRows) == 0 {
		return nil, nil
	}

	type rawItem struct {
		ts float64
		ev TraceEvent
	}
	items := make([]rawItem, 0, len(rawRows))
	minTS := math.Inf(1)
	for _, row := range rawRows {
		ts, ev, err := rowToRawEvent(row, upstreamPatterns, checkoutPatterns)
		if err != nil {
			return nil, err
		}
		if ts < minTS {
			minTS = ts
		}
		items = append(items, rawItem{ts: ts, ev: ev})
	}

	events := make([]TraceEvent, len(items))
	for i, it := range items {
		ev := it.ev
		ev.OffsetSec = roundTo(it.ts-minTS, 6)
		events[i] = ev
	}
	sort.SliceStable(events, func(i, j int) bool {
		return events[i].OffsetSec < events[j].OffsetSec
	})
	return events, nil
}

// ExpandTracePaths expands files and directories (matching .csv, .jsonl, .ndjson) into ordered paths.
func ExpandTracePaths(targets []string) ([]string, error) {
	var resolved []string
	for _, target := range targets {
		info, err := os.Stat(target)
		if err != nil {
			return nil, fmt.Errorf("trace path not found: %s", target)
		}
		if info.IsDir() {
			entries, err := os.ReadDir(target)
			if err != nil {
				return nil, err
			}
			var children []string
			for _, e := range entries {
				if e.IsDir() {
					continue
				}
				ext := strings.ToLower(filepath.Ext(e.Name()))
				if ext == ".csv" || ext == ".jsonl" || ext == ".ndjson" {
					children = append(children, filepath.Join(target, e.Name()))
				}
			}
			sort.Strings(children)
			resolved = append(resolved, children...)
		} else {
			resolved = append(resolved, target)
		}
	}
	return resolved, nil
}

func roundTo(v float64, places int) float64 {
	factor := math.Pow(10, float64(places))
	return math.Round(v*factor) / factor
}

func rollingMean(series []float64, window int) []float64 {
	if len(series) == 0 {
		return nil
	}
	if window < 1 {
		window = 1
	}
	out := make([]float64, len(series))
	running := 0.0
	for i, val := range series {
		running += val
		if i >= window {
			running -= series[i-window]
			out[i] = running / float64(window)
		} else {
			out[i] = running / float64(i+1)
		}
	}
	return out
}

func pearson(xs, ys []float64) float64 {
	n := len(xs)
	if n < 2 {
		return 0.0
	}
	var mx, my float64
	for i := 0; i < n; i++ {
		mx += xs[i]
		my += ys[i]
	}
	mx /= float64(n)
	my /= float64(n)

	var num, dx, dy float64
	for i := 0; i < n; i++ {
		ax := xs[i] - mx
		by := ys[i] - my
		num += ax * by
		dx += ax * ax
		dy += by * by
	}
	if dx == 0.0 || dy == 0.0 {
		return 0.0
	}
	return num / (math.Sqrt(dx) * math.Sqrt(dy))
}

func computeXCorrLag(upstream, checkout []float64, durationSec int) (int, float64) {
	maxLag := durationSec / 2
	if maxLag > 300 {
		maxLag = 300
	}
	bestLag := 0
	bestScore := 0.0
	for lag := 0; lag <= maxLag; lag++ {
		var x, y []float64
		if lag == 0 {
			x, y = upstream, checkout
		} else {
			x, y = upstream[:len(upstream)-lag], checkout[lag:]
		}
		if len(x) < 3 {
			break
		}
		score := pearson(x, y)
		if score > bestScore {
			bestScore = score
			bestLag = lag
		}
	}
	return bestLag, roundTo(bestScore, 4)
}

func classifyVerdict(leadTime *float64, cloudRunSec, gkeSec float64) (string, bool, bool, []string) {
	if leadTime == nil {
		return "INSUFFICIENT_SIGNAL", false, false, []string{}
	}
	beatsCR := *leadTime > cloudRunSec
	beatsGKE := *leadTime > gkeSec
	if beatsCR && beatsGKE {
		return "VALIDATED_CLOUD_RUN_AND_GKE", true, true, []string{}
	}
	if beatsCR {
		return "VALIDATED_CLOUD_RUN_ONLY", true, false, []string{}
	}
	return "PIVOT_RECOMMENDED", false, false, append([]string(nil), PivotOptions...)
}

func percentile(sortedVals []float64, pct float64) float64 {
	if len(sortedVals) == 0 {
		return 0.0
	}
	if len(sortedVals) == 1 {
		return sortedVals[0]
	}
	pos := float64(len(sortedVals)-1) * (pct / 100.0)
	lo := int(math.Floor(pos))
	hi := int(math.Ceil(pos))
	if lo == hi {
		return sortedVals[lo]
	}
	frac := pos - float64(lo)
	return sortedVals[lo] + (sortedVals[hi]-sortedVals[lo])*frac
}

func median(sortedVals []float64) float64 {
	n := len(sortedVals)
	if n == 0 {
		return 0
	}
	if n%2 == 1 {
		return sortedVals[n/2]
	}
	return (sortedVals[n/2-1] + sortedVals[n/2]) / 2.0
}

// AnalyzeTraceEvents computes empirical upstream-to-checkout lead time and Phase 1 verdict.
func AnalyzeTraceEvents(events []TraceEvent, cfg AnalysisConfig, sourceName string) TraceAnalysis {
	if cfg.RollingWindowSec <= 0 {
		cfg.RollingWindowSec = 3
	}
	if cfg.CloudRunColdStartSec <= 0 {
		cfg.CloudRunColdStartSec = 30.0
	}
	if cfg.GKEColdStartSec <= 0 {
		cfg.GKEColdStartSec = 60.0
	}
	if len(events) == 0 {
		return TraceAnalysis{
			Source:       sourceName,
			StageCounts:  map[string]int{"upstream": 0, "checkout": 0, "other": 0},
			Verdict:      "INSUFFICIENT_SIGNAL",
			PivotOptions: []string{},
		}
	}

	maxOffset := 0.0
	for _, ev := range events {
		if ev.OffsetSec > maxOffset {
			maxOffset = ev.OffsetSec
		}
	}
	durationSec := int(math.Floor(maxOffset)) + 1

	upstreamRPS := make([]float64, durationSec)
	checkoutRPS := make([]float64, durationSec)
	stageCounts := map[string]int{"upstream": 0, "checkout": 0, "other": 0}

	for _, ev := range events {
		bucket := int(math.Floor(ev.OffsetSec))
		if bucket < 0 {
			bucket = 0
		}
		if bucket >= durationSec {
			bucket = durationSec - 1
		}
		stageCounts[ev.Stage]++
		if ev.Stage == "upstream" {
			upstreamRPS[bucket]++
		} else if ev.Stage == "checkout" {
			checkoutRPS[bucket]++
		}
	}

	var baselineEnd int
	if cfg.BaselineWindowSec > 0 {
		maxBase := durationSec - 1
		if maxBase < 1 {
			maxBase = 1
		}
		baselineEnd = cfg.BaselineWindowSec
		if baselineEnd > maxBase {
			baselineEnd = maxBase
		}
	} else {
		baselineEnd = durationSec / 5
		if baselineEnd < 5 {
			baselineEnd = 5
		}
		if baselineEnd > 30 {
			baselineEnd = 30
		}
	}
	if baselineEnd > durationSec {
		baselineEnd = durationSec
	}

	var upSum, chSum float64
	for i := 0; i < baselineEnd; i++ {
		upSum += upstreamRPS[i]
		chSum += checkoutRPS[i]
	}
	upBase := upSum / float64(baselineEnd)
	chBase := chSum / float64(baselineEnd)

	upThreshold := math.Max(upBase*cfg.UpstreamMultiplier, upBase+cfg.MinDeltaRPS)
	var chThreshold float64
	if cfg.CapacityRPS != nil {
		chThreshold = *cfg.CapacityRPS
	} else {
		chThreshold = math.Max(chBase*cfg.CheckoutMultiplier, chBase+cfg.MinDeltaRPS)
	}

	upRoll := rollingMean(upstreamRPS, cfg.RollingWindowSec)
	chRoll := rollingMean(checkoutRPS, cfg.RollingWindowSec)

	var upWarning, chSaturation *int
	for sec := baselineEnd; sec < durationSec; sec++ {
		if upWarning == nil && upRoll[sec] >= upThreshold {
			v := sec
			upWarning = &v
		}
		if chSaturation == nil && chRoll[sec] >= chThreshold {
			v := sec
			chSaturation = &v
		}
	}

	var leadTime *float64
	if upWarning != nil && chSaturation != nil {
		v := float64(*chSaturation - *upWarning)
		leadTime = &v
	}

	upPeakVal, chPeakVal := 0.0, 0.0
	upPeakIdx, chPeakIdx := 0, 0
	for i := 0; i < durationSec; i++ {
		if upstreamRPS[i] > upPeakVal {
			upPeakVal = upstreamRPS[i]
			upPeakIdx = i
		}
		if checkoutRPS[i] > chPeakVal {
			chPeakVal = checkoutRPS[i]
			chPeakIdx = i
		}
	}
	var upPeakSec, chPeakSec *int
	var peakLag *float64
	if upPeakVal > 0 {
		v := upPeakIdx
		upPeakSec = &v
	}
	if chPeakVal > 0 {
		v := chPeakIdx
		chPeakSec = &v
	}
	if upPeakSec != nil && chPeakSec != nil {
		v := float64(*chPeakSec - *upPeakSec)
		peakLag = &v
	}

	xcorrLag, xcorrScore := computeXCorrLag(upstreamRPS, checkoutRPS, durationSec)
	verdict, beatsCR, beatsGKE, pivots := classifyVerdict(leadTime, cfg.CloudRunColdStartSec, cfg.GKEColdStartSec)

	return TraceAnalysis{
		Source:                sourceName,
		TotalEvents:           len(events),
		DurationSec:           durationSec,
		BaselineWindowSec:     baselineEnd,
		StageCounts:           stageCounts,
		UpstreamBaselineRPS:   roundTo(upBase, 2),
		CheckoutBaselineRPS:   roundTo(chBase, 2),
		UpstreamThresholdRPS:  roundTo(upThreshold, 2),
		CheckoutThresholdRPS:  roundTo(chThreshold, 2),
		UpstreamWarningSec:    upWarning,
		CheckoutSaturationSec: chSaturation,
		LeadTimeSec:           leadTime,
		UpstreamPeakSec:       upPeakSec,
		UpstreamPeakRPS:       roundTo(upPeakVal, 2),
		CheckoutPeakSec:       chPeakSec,
		CheckoutPeakRPS:       roundTo(chPeakVal, 2),
		PeakLagSec:            peakLag,
		XCorrLagSec:           xcorrLag,
		XCorrScore:            xcorrScore,
		CloudRunColdStartSec:  cfg.CloudRunColdStartSec,
		GKEColdStartSec:       cfg.GKEColdStartSec,
		BeatsCloudRun:         beatsCR,
		BeatsGKE:              beatsGKE,
		Verdict:               verdict,
		PivotOptions:          pivots,
	}
}

// AnalyzeTraces analyzes multiple trace files and computes the Phase 1 median verdict.
func AnalyzeTraces(paths []string, cfg AnalysisConfig, fmtOverride string) (FullReport, error) {
	traces := make([]TraceAnalysis, 0, len(paths))
	var validLeads []float64

	for _, p := range paths {
		events, err := LoadTrace(p, fmtOverride, cfg.UpstreamPatterns, cfg.CheckoutPatterns)
		if err != nil {
			return FullReport{}, err
		}
		res := AnalyzeTraceEvents(events, cfg, p)
		traces = append(traces, res)
		if res.LeadTimeSec != nil {
			validLeads = append(validLeads, *res.LeadTimeSec)
		}
	}

	sort.Float64s(validLeads)
	var medP, minP, maxP, p25P, p75P *float64
	if len(validLeads) > 0 {
		m := roundTo(median(validLeads), 2)
		mn := roundTo(validLeads[0], 2)
		mx := roundTo(validLeads[len(validLeads)-1], 2)
		q1 := roundTo(percentile(validLeads, 25), 2)
		q3 := roundTo(percentile(validLeads, 75), 2)
		medP, minP, maxP, p25P, p75P = &m, &mn, &mx, &q1, &q3
	}

	verdict, beatsCR, beatsGKE, pivots := classifyVerdict(medP, cfg.CloudRunColdStartSec, cfg.GKEColdStartSec)

	return FullReport{
		GeneratedAt: time.Now().UTC().Format(time.RFC3339),
		Config:      cfg,
		Traces:      traces,
		Aggregate: AggregateStats{
			Count:           len(traces),
			ValidCount:      len(validLeads),
			MedianLeadTimeS: medP,
			MinLeadTimeS:    minP,
			MaxLeadTimeS:    maxP,
			P25LeadTimeS:    p25P,
			P75LeadTimeS:    p75P,
			BeatsCloudRun:   beatsCR,
			BeatsGKE:        beatsGKE,
			Verdict:         verdict,
			PivotOptions:    pivots,
		},
	}, nil
}

func randomHex3() string {
	var b [3]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// ReplayTrace replays events concurrently against an HTTP target.
func ReplayTrace(ctx context.Context, events []TraceEvent, opts ReplayOptions) (ReplayResult, error) {
	if opts.Speed <= 0 {
		opts.Speed = 1.0
	}
	if opts.ConcurrencyLimit <= 0 {
		opts.ConcurrencyLimit = 300
	}
	if opts.RequestTimeout <= 0 {
		opts.RequestTimeout = 5 * time.Second
	}
	baseURL := strings.TrimRight(opts.TargetURL, "/")
	client := opts.HTTPClient
	if client == nil {
		client = &http.Client{
			Timeout: opts.RequestTimeout,
			Transport: &http.Transport{
				MaxIdleConns:        opts.ConcurrencyLimit,
				MaxIdleConnsPerHost: opts.ConcurrencyLimit,
				MaxConnsPerHost:     opts.ConcurrencyLimit + 50,
			},
		}
	}

	type secBucket struct {
		s200, s503, s409, s400, other int
		lats                          []float64
	}

	var (
		mu          sync.Mutex
		wg          sync.WaitGroup
		first503Sec *float64
		allLats     []float64
		totals      = map[string]int{"200": 0, "503": 0, "409": 0, "400": 0, "other": 0}
		buckets     = make(map[int]*secBucket)
	)

	sem := make(chan struct{}, opts.ConcurrencyLimit)
	startMono := time.Now()

	for _, ev := range events {
		wg.Add(1)
		go func(ev TraceEvent) {
			defer wg.Done()

			targetDelay := time.Duration((ev.OffsetSec / opts.Speed) * float64(time.Second))
			wait := targetDelay - time.Since(startMono)
			if wait > 0 {
				timer := time.NewTimer(wait)
				select {
				case <-ctx.Done():
					timer.Stop()
					return
				case <-timer.C:
				}
			}

			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				return
			}

			var reqURL, method string
			switch {
			case opts.PreservePaths:
				reqURL = baseURL + ev.Endpoint
				method = ev.Method
			case ev.Stage == "checkout":
				reqURL = baseURL + "/api/checkout"
				method = http.MethodPost
			default:
				reqURL = baseURL + "/api/products"
				method = http.MethodGet
			}

			var bodyReader io.Reader
			if method == http.MethodPost {
				payload := map[string]interface{}{
					"sku":         ev.SKU,
					"product_id":  ev.SKU,
					"quantity":    ev.Quantity,
					"channel":     ev.Channel,
					"customer_id": "trace-" + randomHex3(),
				}
				b, _ := json.Marshal(payload)
				bodyReader = bytes.NewReader(b)
			}

			reqCtx, cancel := context.WithTimeout(ctx, opts.RequestTimeout)
			req, err := http.NewRequestWithContext(reqCtx, method, reqURL, bodyReader)
			statusCode := 599
			reqStart := time.Now()
			if err == nil {
				req.Header.Set("X-Client-Channel", ev.Channel)
				if method == http.MethodPost {
					req.Header.Set("Content-Type", "application/json")
				}
				resp, doErr := client.Do(req)
				if doErr != nil {
					if errors.Is(doErr, context.DeadlineExceeded) {
						statusCode = 504
					} else {
						statusCode = 599
					}
				} else {
					statusCode = resp.StatusCode
					_, _ = io.Copy(io.Discard, resp.Body)
					_ = resp.Body.Close()
				}
			}
			cancel()

			latMs := roundTo(float64(time.Since(reqStart).Microseconds())/1000.0, 2)
			traceElapsed := time.Since(startMono).Seconds() * opts.Speed
			sec := int(math.Floor(ev.OffsetSec))

			mu.Lock()
			allLats = append(allLats, latMs)
			b, ok := buckets[sec]
			if !ok {
				b = &secBucket{}
				buckets[sec] = b
			}
			b.lats = append(b.lats, latMs)
			switch statusCode {
			case 200:
				b.s200++
				totals["200"]++
			case 503:
				b.s503++
				totals["503"]++
				if first503Sec == nil || traceElapsed < *first503Sec {
					v := traceElapsed
					first503Sec = &v
				}
			case 409:
				b.s409++
				totals["409"]++
			case 400:
				b.s400++
				totals["400"]++
			default:
				b.other++
				totals["other"]++
			}
			mu.Unlock()
		}(ev)
	}

	wg.Wait()

	sort.Float64s(allLats)
	perSec := make(map[string]ReplaySecondStats, len(buckets))
	for sec, b := range buckets {
		sort.Float64s(b.lats)
		perSec[strconv.Itoa(sec)] = ReplaySecondStats{
			S200:  b.s200,
			S503:  b.s503,
			S409:  b.s409,
			S400:  b.s400,
			Other: b.other,
			P50Ms: roundTo(percentile(b.lats, 50), 2),
			P95Ms: roundTo(percentile(b.lats, 95), 2),
		}
	}

	var first503Rounded, liveLead *float64
	if first503Sec != nil {
		v := roundTo(*first503Sec, 2)
		first503Rounded = &v
		if opts.UpstreamWarningSec != nil {
			ll := roundTo(*first503Sec-float64(*opts.UpstreamWarningSec), 2)
			liveLead = &ll
		}
	}

	res := ReplayResult{
		TargetURL:          baseURL,
		Speed:              opts.Speed,
		PreservePaths:      opts.PreservePaths,
		TotalRequests:      len(events),
		Totals:             totals,
		P50LatencyMs:       roundTo(percentile(allLats, 50), 2),
		P95LatencyMs:       roundTo(percentile(allLats, 95), 2),
		First503Sec:        first503Rounded,
		UpstreamWarningSec: opts.UpstreamWarningSec,
		LiveLeadTimeSec:    liveLead,
		PerSecond:          perSec,
	}

	if opts.ProgressCb != nil {
		opts.ProgressCb(fmt.Sprintf(
			"Replayed %d requests -> 200=%d 503=%d 409=%d 400=%d P95=%.2fms first_503_sec=%s",
			len(events), totals["200"], totals["503"], totals["409"], totals["400"],
			res.P95LatencyMs, fmtFloatPtr(res.First503Sec, "s"),
		))
	}
	return res, nil
}

func fmtIntPtr(v *int, suffix string) string {
	if v == nil {
		return "—"
	}
	return fmt.Sprintf("%d%s", *v, suffix)
}

func fmtFloatPtr(v *float64, suffix string) string {
	if v == nil {
		return "—"
	}
	return fmt.Sprintf("%.1f%s", *v, suffix)
}

// PrintReport prints a formatted table of the Phase 1 validation report.
func PrintReport(w io.Writer, report FullReport) {
	line := strings.Repeat("=", 108)
	dash := strings.Repeat("-", 108)
	fmt.Fprintln(w, line)
	fmt.Fprintln(w, "PulseGuard Traffic Trace Lead-Time Validation Report (SN-04 / Phase 1 Gate)")
	fmt.Fprintln(w, line)
	fmt.Fprintf(w, "%-34s | %5s | %5s | %5s | %6s | %5s | %11s | %s\n",
		"TRACE", "DUR", "UP_W", "CH_S", "LEAD", "PK_LG", "XCORR", "VERDICT")
	fmt.Fprintln(w, dash)
	for _, tr := range report.Traces {
		name := filepath.Base(tr.Source)
		if len(name) > 34 {
			name = "..." + name[len(name)-31:]
		}
		xcorr := fmt.Sprintf("%ds(%.2f)", tr.XCorrLagSec, tr.XCorrScore)
		fmt.Fprintf(w, "%-34s | %5s | %5s | %5s | %6s | %5s | %11s | %s\n",
			name,
			fmt.Sprintf("%ds", tr.DurationSec),
			fmtIntPtr(tr.UpstreamWarningSec, "s"),
			fmtIntPtr(tr.CheckoutSaturationSec, "s"),
			fmtFloatPtr(tr.LeadTimeSec, "s"),
			fmtFloatPtr(tr.PeakLagSec, "s"),
			xcorr,
			tr.Verdict,
		)
	}
	fmt.Fprintln(w, dash)
	agg := report.Aggregate
	fmt.Fprintf(w, "Aggregate (%d/%d valid): median=%s  min=%s  p25=%s  p75=%s  max=%s\n",
		agg.ValidCount, agg.Count,
		fmtFloatPtr(agg.MedianLeadTimeS, "s"),
		fmtFloatPtr(agg.MinLeadTimeS, "s"),
		fmtFloatPtr(agg.P25LeadTimeS, "s"),
		fmtFloatPtr(agg.P75LeadTimeS, "s"),
		fmtFloatPtr(agg.MaxLeadTimeS, "s"),
	)
	fmt.Fprintf(w, "Thresholds: Cloud Run > %.1fs | GKE > %.1fs\n",
		report.Config.CloudRunColdStartSec, report.Config.GKEColdStartSec)
	fmt.Fprintf(w, "Overall Phase 1 Verdict: %s\n", agg.Verdict)
	if len(agg.PivotOptions) > 0 {
		fmt.Fprintln(w, "Recommended Pivot Options:")
		for _, opt := range agg.PivotOptions {
			fmt.Fprintf(w, "  - %s\n", opt)
		}
	}
	fmt.Fprintln(w, line)
}
