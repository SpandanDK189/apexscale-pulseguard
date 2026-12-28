package adapters

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/SpandanDK189/pulseguard/telemetry-interceptor/interceptor"
)

type otlpAnyValue struct {
	StringValue string   `json:"stringValue,omitempty"`
	IntValue    flexInt  `json:"intValue,omitempty"`
	DoubleValue float64  `json:"doubleValue,omitempty"`
	BoolValue   *bool    `json:"boolValue,omitempty"`
	hasInt      bool
}

// flexInt decodes JSON integers or quoted integer strings (OTLP/HTTP JSON encodes int64 as strings).
type flexInt int64

func (fi *flexInt) UnmarshalJSON(data []byte) error {
	s := strings.TrimSpace(string(data))
	if s == "" || s == "null" {
		*fi = 0
		return nil
	}
	if strings.HasPrefix(s, `"`) && strings.HasSuffix(s, `"`) {
		unquoted, err := strconv.Unquote(s)
		if err != nil {
			return err
		}
		if unquoted == "" {
			*fi = 0
			return nil
		}
		v, err := strconv.ParseInt(unquoted, 10, 64)
		if err != nil {
			// Fall back to float string if needed
			f, ferr := strconv.ParseFloat(unquoted, 64)
			if ferr != nil {
				return err
			}
			*fi = flexInt(int64(f))
			return nil
		}
		*fi = flexInt(v)
		return nil
	}
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		f, ferr := strconv.ParseFloat(s, 64)
		if ferr != nil {
			return err
		}
		*fi = flexInt(int64(f))
		return nil
	}
	*fi = flexInt(v)
	return nil
}

type otlpKeyValue struct {
	Key   string       `json:"key"`
	Value otlpAnyValue `json:"value"`
}

func attrsToMap(attrs []otlpKeyValue) map[string]otlpAnyValue {
	m := make(map[string]otlpAnyValue, len(attrs))
	for _, kv := range attrs {
		m[kv.Key] = kv.Value
	}
	return m
}

func attrString(m map[string]otlpAnyValue, keys ...string) string {
	for _, k := range keys {
		if v, ok := m[k]; ok && strings.TrimSpace(v.StringValue) != "" {
			return strings.TrimSpace(v.StringValue)
		}
	}
	return ""
}

func attrInt(m map[string]otlpAnyValue, keys ...string) (int, bool) {
	for _, k := range keys {
		if v, ok := m[k]; ok {
			if v.IntValue != 0 {
				return int(v.IntValue), true
			}
			if v.DoubleValue != 0 {
				return int(v.DoubleValue), true
			}
			if s := strings.TrimSpace(v.StringValue); s != "" {
				if parsed, err := strconv.Atoi(s); err == nil {
					return parsed, true
				}
			}
		}
	}
	return 0, false
}

// --- OTLP Traces ---

type otlpTracesRequest struct {
	ResourceSpans []struct {
		Resource struct {
			Attributes []otlpKeyValue `json:"attributes"`
		} `json:"resource"`
		ScopeSpans []struct {
			Spans []struct {
				SpanID            string         `json:"spanId"`
				Name              string         `json:"name"`
				StartTimeUnixNano flexInt        `json:"startTimeUnixNano"`
				EndTimeUnixNano   flexInt        `json:"endTimeUnixNano"`
				Attributes        []otlpKeyValue `json:"attributes"`
				Status            struct {
					Code flexInt `json:"code"` // 0=UNSET, 1=OK, 2=ERROR
				} `json:"status"`
			} `json:"spans"`
		} `json:"scopeSpans"`
	} `json:"resourceSpans"`
}

// ParseOTLPTraces parses OTLP/HTTP JSON traces into normalized TelemetryRecords.
func ParseOTLPTraces(body []byte, now time.Time) ([]interceptor.TelemetryRecord, error) {
	var req otlpTracesRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, fmt.Errorf("invalid OTLP traces JSON: %w", err)
	}

	var records []interceptor.TelemetryRecord
	for _, rs := range req.ResourceSpans {
		resAttrs := attrsToMap(rs.Resource.Attributes)
		resChannel := attrString(resAttrs, "pulseguard.channel", "client.channel")
		resInstances, _ := attrInt(resAttrs, "pulseguard.active_instances")

		for _, ss := range rs.ScopeSpans {
			for _, sp := range ss.Spans {
				attrs := attrsToMap(sp.Attributes)

				endpoint := attrString(attrs, "http.route", "url.path", "http.target")
				if endpoint == "" {
					endpoint = strings.TrimSpace(sp.Name)
				}
				if endpoint == "" {
					endpoint = "/"
				}
				if !strings.HasPrefix(endpoint, "/") {
					if qIdx := strings.Index(endpoint, " "); qIdx >= 0 && strings.HasPrefix(endpoint[qIdx+1:], "/") {
						endpoint = strings.TrimSpace(endpoint[qIdx+1:])
					}
				}
				if q := strings.Index(endpoint, "?"); q >= 0 {
					endpoint = endpoint[:q]
				}

				method := strings.ToUpper(attrString(attrs, "http.request.method", "http.method"))
				if method == "" {
					method = "GET"
				}

				statusCode, ok := attrInt(attrs, "http.response.status_code", "http.status_code")
				if !ok {
					if sp.Status.Code == 2 {
						statusCode = http.StatusInternalServerError
					} else {
						statusCode = http.StatusOK
					}
				}

				channel := attrString(attrs, "pulseguard.channel", "client.channel")
				if channel == "" {
					channel = resChannel
				}
				if channel == "" {
					channel = defaultIngestChannel
				}

				activeInst, hasInst := attrInt(attrs, "pulseguard.active_instances")
				if !hasInst {
					activeInst = resInstances
				}
				if activeInst <= 0 {
					activeInst = 1
				}

				var latencyMs float64
				if sp.EndTimeUnixNano > sp.StartTimeUnixNano && sp.StartTimeUnixNano > 0 {
					latencyMs = float64(sp.EndTimeUnixNano-sp.StartTimeUnixNano) / 1e6
				}

				ts := now.UTC()
				if sp.EndTimeUnixNano > 0 {
					ts = time.Unix(0, int64(sp.EndTimeUnixNano)).UTC()
				} else if sp.StartTimeUnixNano > 0 {
					ts = time.Unix(0, int64(sp.StartTimeUnixNano)).UTC()
				}

				eventID := GenerateUUIDv4()
				if sp.SpanID != "" {
					eventID = "otel-" + sp.SpanID
				}

				records = append(records, interceptor.TelemetryRecord{
					EventID:         eventID,
					Timestamp:       ts,
					Endpoint:        endpoint,
					HTTPMethod:      method,
					StatusCode:      statusCode,
					LatencyMs:       latencyMs,
					ActiveInstances: activeInst,
					Channel:         channel,
				})
			}
		}
	}
	return records, nil
}

// --- OTLP Metrics ---

type otlpNumberDataPoint struct {
	TimeUnixNano flexInt        `json:"timeUnixNano"`
	AsInt        flexInt        `json:"asInt"`
	AsDouble     float64        `json:"asDouble"`
	Attributes   []otlpKeyValue `json:"attributes"`
}

type otlpHistogramDataPoint struct {
	TimeUnixNano flexInt        `json:"timeUnixNano"`
	Count        flexInt        `json:"count"`
	Sum          float64        `json:"sum"`
	Attributes   []otlpKeyValue `json:"attributes"`
}

type otlpMetricsRequest struct {
	ResourceMetrics []struct {
		Resource struct {
			Attributes []otlpKeyValue `json:"attributes"`
		} `json:"resource"`
		ScopeMetrics []struct {
			Metrics []struct {
				Name string `json:"name"`
				Unit string `json:"unit"`
				Sum  *struct {
					DataPoints []otlpNumberDataPoint `json:"dataPoints"`
				} `json:"sum,omitempty"`
				Gauge *struct {
					DataPoints []otlpNumberDataPoint `json:"dataPoints"`
				} `json:"gauge,omitempty"`
				Histogram *struct {
					DataPoints []otlpHistogramDataPoint `json:"dataPoints"`
				} `json:"histogram,omitempty"`
			} `json:"metrics"`
		} `json:"scopeMetrics"`
	} `json:"resourceMetrics"`
}

// ParseOTLPMetrics parses OTLP/HTTP JSON metrics (sum, histogram, gauge) into TelemetryRecords.
func ParseOTLPMetrics(body []byte, now time.Time) ([]interceptor.TelemetryRecord, error) {
	var req otlpMetricsRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, fmt.Errorf("invalid OTLP metrics JSON: %w", err)
	}

	var records []interceptor.TelemetryRecord
	activeInstances := 1
	queueDepth := 0
	avgLatencyMs := 0.0

	// First pass: gather gauge & histogram summary signals.
	for _, rm := range req.ResourceMetrics {
		for _, sm := range rm.ScopeMetrics {
			for _, m := range sm.Metrics {
				lowName := strings.ToLower(m.Name)
				if m.Gauge != nil {
					for _, dp := range m.Gauge.DataPoints {
						val := dp.AsDouble
						if val == 0 && dp.AsInt != 0 {
							val = float64(dp.AsInt)
						}
						if strings.Contains(lowName, "instance") && val >= 1 {
							activeInstances = int(val)
						} else if strings.Contains(lowName, "queue") || strings.Contains(lowName, "in_flight") {
							queueDepth = int(val)
						} else if strings.Contains(lowName, "latency") || strings.Contains(lowName, "duration") {
							if strings.ToLower(m.Unit) == "s" {
								avgLatencyMs = val * 1000.0
							} else {
								avgLatencyMs = val
							}
						}
					}
				}
				if m.Histogram != nil {
					for _, dp := range m.Histogram.DataPoints {
						if dp.Count > 0 && dp.Sum > 0 {
							mean := dp.Sum / float64(dp.Count)
							if strings.ToLower(m.Unit) == "s" || strings.Contains(lowName, "seconds") {
								mean *= 1000.0
							}
							avgLatencyMs = mean
						}
					}
				}
			}
		}
	}

	// Second pass: expand request count sums and histograms.
	for _, rm := range req.ResourceMetrics {
		resAttrs := attrsToMap(rm.Resource.Attributes)
		resChannel := attrString(resAttrs, "pulseguard.channel", "client.channel")

		for _, sm := range rm.ScopeMetrics {
			for _, m := range sm.Metrics {
				lowName := strings.ToLower(m.Name)
				if m.Sum != nil && (strings.Contains(lowName, "request") || strings.Contains(lowName, "http.server")) {
					for _, dp := range m.Sum.DataPoints {
						attrs := attrsToMap(dp.Attributes)
						cnt := int(dp.AsInt)
						if cnt == 0 && dp.AsDouble > 0 {
							cnt = int(dp.AsDouble)
						}
						cnt = capCount(cnt)
						if cnt == 0 {
							continue
						}
						endpoint := attrString(attrs, "http.route", "url.path", "endpoint")
						if endpoint == "" {
							endpoint = "/"
						}
						method := strings.ToUpper(attrString(attrs, "http.request.method", "http.method"))
						if method == "" {
							method = "GET"
						}
						statusCode, ok := attrInt(attrs, "http.response.status_code", "http.status_code")
						if !ok {
							statusCode = http.StatusOK
						}
						channel := attrString(attrs, "pulseguard.channel", "channel")
						if channel == "" {
							channel = resChannel
						}
						if channel == "" {
							channel = defaultIngestChannel
						}
						ts := now.UTC()
						if dp.TimeUnixNano > 0 {
							ts = time.Unix(0, int64(dp.TimeUnixNano)).UTC()
						}
						for i := 0; i < cnt; i++ {
							records = append(records, interceptor.TelemetryRecord{
								EventID:         GenerateUUIDv4(),
								Timestamp:       ts,
								Endpoint:        endpoint,
								HTTPMethod:      method,
								StatusCode:      statusCode,
								LatencyMs:       avgLatencyMs,
								QueueDepth:      queueDepth,
								ActiveInstances: activeInstances,
								Channel:         channel,
							})
						}
					}
				}

				if m.Histogram != nil && (strings.Contains(lowName, "duration") || strings.Contains(lowName, "latency")) {
					for _, dp := range m.Histogram.DataPoints {
						cnt := capCount(int(dp.Count))
						if cnt == 0 {
							continue
						}
						attrs := attrsToMap(dp.Attributes)
						endpoint := attrString(attrs, "http.route", "url.path", "endpoint")
						if endpoint == "" {
							endpoint = "/"
						}
						method := strings.ToUpper(attrString(attrs, "http.request.method", "http.method"))
						if method == "" {
							method = "GET"
						}
						statusCode, ok := attrInt(attrs, "http.response.status_code", "http.status_code")
						if !ok {
							statusCode = http.StatusOK
						}
						meanMs := avgLatencyMs
						if dp.Count > 0 && dp.Sum > 0 {
							meanMs = dp.Sum / float64(dp.Count)
							if strings.ToLower(m.Unit) == "s" || strings.Contains(lowName, "seconds") {
								meanMs *= 1000.0
							}
						}
						channel := attrString(attrs, "pulseguard.channel", "channel")
						if channel == "" {
							channel = resChannel
						}
						if channel == "" {
							channel = defaultIngestChannel
						}
						ts := now.UTC()
						if dp.TimeUnixNano > 0 {
							ts = time.Unix(0, int64(dp.TimeUnixNano)).UTC()
						}
						for i := 0; i < cnt; i++ {
							records = append(records, interceptor.TelemetryRecord{
								EventID:         GenerateUUIDv4(),
								Timestamp:       ts,
								Endpoint:        endpoint,
								HTTPMethod:      method,
								StatusCode:      statusCode,
								LatencyMs:       meanMs,
								QueueDepth:      queueDepth,
								ActiveInstances: activeInstances,
								Channel:         channel,
							})
						}
					}
				}
			}
		}
	}

	return records, nil
}

// OTLPTracesHandler handles POST /ingest/otlp/v1/traces.
func OTLPTracesHandler(sink TelemetrySink) http.HandlerFunc {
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
		records, err := ParseOTLPTraces(body, time.Now().UTC())
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		accepted := sink.Ingest("otel_traces", records)
		writeJSON(w, http.StatusAccepted, map[string]interface{}{
			"partialSuccess": map[string]interface{}{},
			"accepted":       accepted,
		})
	}
}

// OTLPMetricsHandler handles POST /ingest/otlp/v1/metrics.
func OTLPMetricsHandler(sink TelemetrySink) http.HandlerFunc {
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
		records, err := ParseOTLPMetrics(body, time.Now().UTC())
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		accepted := sink.Ingest("otel_metrics", records)
		writeJSON(w, http.StatusAccepted, map[string]interface{}{
			"partialSuccess": map[string]interface{}{},
			"accepted":       accepted,
		})
	}
}
