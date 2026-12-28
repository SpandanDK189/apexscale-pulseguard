package adapters

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/SpandanDK189/pulseguard/telemetry-interceptor/interceptor"
)

type pubSubPushEnvelope struct {
	Message *struct {
		Data       string            `json:"data"`
		Attributes map[string]string `json:"attributes"`
	} `json:"message"`
}

type gcpHTTPRequest struct {
	RequestMethod string `json:"requestMethod"`
	RequestURL    string `json:"requestUrl"`
	Status        int    `json:"status"`
	Latency       string `json:"latency"`
}

type lbLogEntry struct {
	InsertID    string            `json:"insertId"`
	Timestamp   string            `json:"timestamp"`
	HTTPRequest *gcpHTTPRequest   `json:"httpRequest"`
	Labels      map[string]string `json:"labels"`

	// Generic LB / Envoy / NGINX fields
	Endpoint        string      `json:"endpoint"`
	Path            string      `json:"path"`
	RequestURL      string      `json:"request_url"`
	Method          string      `json:"method"`
	HTTPMethod      string      `json:"http_method"`
	Status          int         `json:"status"`
	StatusCode      int         `json:"status_code"`
	ResponseCode    int         `json:"response_code"`
	LatencyMs       float64     `json:"latency_ms"`
	DurationMs      float64     `json:"duration_ms"`
	Latency         interface{} `json:"latency"`
	Channel         string      `json:"channel"`
	ActiveInstances int         `json:"active_instances"`
	QueueDepth      int         `json:"queue_depth"`
}

func extractURLPath(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "/"
	}
	if strings.HasPrefix(s, "http://") || strings.HasPrefix(s, "https://") {
		if u, err := url.Parse(s); err == nil && u.Path != "" {
			return u.Path
		}
	}
	if q := strings.Index(s, "?"); q >= 0 {
		s = s[:q]
	}
	if !strings.HasPrefix(s, "/") {
		s = "/" + s
	}
	return s
}

func parseLatencyValueToMs(val interface{}) float64 {
	switch v := val.(type) {
	case float64:
		return v
	case int:
		return float64(v)
	case string:
		s := strings.TrimSpace(v)
		if s == "" {
			return 0
		}
		if d, err := time.ParseDuration(s); err == nil {
			return float64(d.Microseconds()) / 1000.0
		}
		if f, err := strconv.ParseFloat(s, 64); err == nil {
			return f
		}
	}
	return 0
}

func parseEntryTimestamp(raw string, fallback time.Time) time.Time {
	s := strings.TrimSpace(raw)
	if s == "" {
		return fallback.UTC()
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t.UTC()
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.UTC()
	}
	return fallback.UTC()
}

func convertLBLogEntry(entry lbLogEntry, now time.Time) (interceptor.TelemetryRecord, bool) {
	// Reject empty/unrelated JSON objects.
	if entry.HTTPRequest == nil && entry.Endpoint == "" && entry.Path == "" && entry.RequestURL == "" {
		return interceptor.TelemetryRecord{}, false
	}

	rec := interceptor.TelemetryRecord{
		EventID:         entry.InsertID,
		Timestamp:       parseEntryTimestamp(entry.Timestamp, now),
		ActiveInstances: entry.ActiveInstances,
		QueueDepth:      entry.QueueDepth,
		Channel:         strings.TrimSpace(entry.Channel),
	}

	if entry.HTTPRequest != nil {
		rec.Endpoint = extractURLPath(entry.HTTPRequest.RequestURL)
		rec.HTTPMethod = strings.ToUpper(strings.TrimSpace(entry.HTTPRequest.RequestMethod))
		rec.StatusCode = entry.HTTPRequest.Status
		rec.LatencyMs = parseLatencyValueToMs(entry.HTTPRequest.Latency)
	}

	if rec.Endpoint == "" || rec.Endpoint == "/" {
		for _, candidate := range []string{entry.Endpoint, entry.Path, entry.RequestURL} {
			if strings.TrimSpace(candidate) != "" {
				rec.Endpoint = extractURLPath(candidate)
				break
			}
		}
	}
	if rec.HTTPMethod == "" {
		if entry.Method != "" {
			rec.HTTPMethod = strings.ToUpper(strings.TrimSpace(entry.Method))
		} else if entry.HTTPMethod != "" {
			rec.HTTPMethod = strings.ToUpper(strings.TrimSpace(entry.HTTPMethod))
		}
	}
	if rec.StatusCode == 0 {
		switch {
		case entry.Status != 0:
			rec.StatusCode = entry.Status
		case entry.StatusCode != 0:
			rec.StatusCode = entry.StatusCode
		case entry.ResponseCode != 0:
			rec.StatusCode = entry.ResponseCode
		}
	}
	if rec.LatencyMs == 0 {
		switch {
		case entry.LatencyMs > 0:
			rec.LatencyMs = entry.LatencyMs
		case entry.DurationMs > 0:
			rec.LatencyMs = entry.DurationMs
		case entry.Latency != nil:
			rec.LatencyMs = parseLatencyValueToMs(entry.Latency)
		}
	}
	if rec.Channel == "" && entry.Labels != nil {
		rec.Channel = strings.TrimSpace(entry.Labels["channel"])
	}
	if rec.ActiveInstances <= 0 {
		rec.ActiveInstances = 1
	}

	return NormalizeRecord(rec, now), true
}

// ParseLBLogs parses Pub/Sub push envelopes, GCP Cloud Logging entries, JSON arrays, or NDJSON LB logs.
func ParseLBLogs(body []byte, now time.Time) ([]interceptor.TelemetryRecord, error) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return nil, nil
	}

	// 1. JSON array of log entries.
	if trimmed[0] == '[' {
		var entries []lbLogEntry
		if err := json.Unmarshal(trimmed, &entries); err != nil {
			return nil, fmt.Errorf("invalid LB logs JSON array: %w", err)
		}
		records := make([]interceptor.TelemetryRecord, 0, len(entries))
		for _, e := range entries {
			if rec, ok := convertLBLogEntry(e, now); ok {
				records = append(records, rec)
			}
		}
		return records, nil
	}

	// 2. Single JSON object: either Pub/Sub push envelope or single log entry.
	var env pubSubPushEnvelope
	if err := json.Unmarshal(trimmed, &env); err == nil {
		if env.Message != nil && strings.TrimSpace(env.Message.Data) != "" {
			decoded, decErr := base64.StdEncoding.DecodeString(strings.TrimSpace(env.Message.Data))
			if decErr != nil {
				return nil, fmt.Errorf("invalid base64 in Pub/Sub message.data: %w", decErr)
			}
			return ParseLBLogs(decoded, now)
		}
		var single lbLogEntry
		if err := json.Unmarshal(trimmed, &single); err != nil {
			return nil, fmt.Errorf("invalid LB log JSON object: %w", err)
		}
		if rec, ok := convertLBLogEntry(single, now); ok {
			return []interceptor.TelemetryRecord{rec}, nil
		}
		return nil, nil
	}

	// 3. Fallback: NDJSON (one JSON object per line).
	var records []interceptor.TelemetryRecord
	scanner := bufio.NewScanner(bytes.NewReader(trimmed))
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	lineNo := 0
	for scanner.Scan() {
		lineNo++
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var entry lbLogEntry
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			return nil, fmt.Errorf("invalid NDJSON at line %d: %w", lineNo, err)
		}
		if rec, ok := convertLBLogEntry(entry, now); ok {
			records = append(records, rec)
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return records, nil
}

// LBLogsHandler handles POST /ingest/lb-logs.
func LBLogsHandler(sink TelemetrySink) http.HandlerFunc {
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
		records, err := ParseLBLogs(body, time.Now().UTC())
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		accepted := sink.Ingest("lb_logs", records)
		writeJSON(w, http.StatusAccepted, map[string]interface{}{
			"status":   "INGESTED",
			"source":   "lb_logs",
			"accepted": accepted,
		})
	}
}
