package adapters

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/SpandanDK189/pulseguard/telemetry-interceptor/interceptor"
)

const (
	defaultCloudMonitoringBaseURL = "https://monitoring.googleapis.com"
	cloudMonitoringReadScope      = "https://www.googleapis.com/auth/monitoring.read"
)

type cmTypedValue struct {
	Int64Value        flexInt  `json:"int64Value"`
	DoubleValue       float64  `json:"doubleValue"`
	DistributionValue *struct {
		Count flexInt `json:"count"`
		Mean  float64 `json:"mean"`
	} `json:"distributionValue,omitempty"`
}

type cmTimeSeriesResponse struct {
	TimeSeries []struct {
		Metric struct {
			Type   string            `json:"type"`
			Labels map[string]string `json:"labels"`
		} `json:"metric"`
		Resource struct {
			Type   string            `json:"type"`
			Labels map[string]string `json:"labels"`
		} `json:"resource"`
		Points []struct {
			Interval struct {
				EndTime string `json:"endTime"`
			} `json:"interval"`
			Value cmTypedValue `json:"value"`
		} `json:"points"`
	} `json:"timeSeries"`
}

func parseResponseCodeClass(raw string) int {
	s := strings.TrimSpace(strings.ToLower(raw))
	if parsed, err := strconv.Atoi(s); err == nil && parsed >= 100 && parsed <= 599 {
		return parsed
	}
	switch s {
	case "2xx":
		return http.StatusOK
	case "3xx":
		return http.StatusFound
	case "4xx":
		return http.StatusBadRequest
	case "5xx":
		return http.StatusServiceUnavailable
	default:
		return http.StatusOK
	}
}

// ParseCloudMonitoringTimeSeries parses Cloud Monitoring v3 ListTimeSeriesResponse JSON.
func ParseCloudMonitoringTimeSeries(body []byte, now time.Time) ([]interceptor.TelemetryRecord, error) {
	var resp cmTimeSeriesResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, fmt.Errorf("invalid Cloud Monitoring timeSeries JSON: %w", err)
	}

	activeInstances := 1
	avgLatencyMs := 0.0

	// Pass 1: extract instance count and latency mean.
	for _, ts := range resp.TimeSeries {
		if len(ts.Points) == 0 {
			continue
		}
		pt := ts.Points[0].Value
		switch ts.Metric.Type {
		case "run.googleapis.com/container/instance_count":
			if pt.Int64Value > 0 {
				activeInstances = int(pt.Int64Value)
			} else if pt.DoubleValue >= 1 {
				activeInstances = int(pt.DoubleValue)
			}
		case "run.googleapis.com/request_latencies":
			if pt.DistributionValue != nil && pt.DistributionValue.Mean > 0 {
				avgLatencyMs = pt.DistributionValue.Mean
			} else if pt.DoubleValue > 0 {
				avgLatencyMs = pt.DoubleValue
			}
		}
	}

	// Pass 2: expand request_count points into TelemetryRecords.
	var records []interceptor.TelemetryRecord
	for _, ts := range resp.TimeSeries {
		if ts.Metric.Type != "run.googleapis.com/request_count" {
			continue
		}
		statusCode := http.StatusOK
		if code, ok := ts.Metric.Labels["response_code"]; ok && code != "" {
			statusCode = parseResponseCodeClass(code)
		} else if cls, ok := ts.Metric.Labels["response_code_class"]; ok && cls != "" {
			statusCode = parseResponseCodeClass(cls)
		}

		endpoint := strings.TrimSpace(ts.Metric.Labels["endpoint"])
		if endpoint == "" {
			if svc := strings.TrimSpace(ts.Resource.Labels["service_name"]); svc != "" {
				endpoint = "/" + svc
			} else {
				endpoint = "/"
			}
		}
		channel := strings.TrimSpace(ts.Metric.Labels["channel"])
		if channel == "" {
			channel = defaultIngestChannel
		}

		for _, pt := range ts.Points {
			cnt := capCount(int(pt.Value.Int64Value))
			if cnt == 0 && pt.Value.DoubleValue > 0 {
				cnt = capCount(int(pt.Value.DoubleValue))
			}
			if cnt == 0 {
				continue
			}
			tsTime := parseEntryTimestamp(pt.Interval.EndTime, now)
			for i := 0; i < cnt; i++ {
				records = append(records, interceptor.TelemetryRecord{
					EventID:         GenerateUUIDv4(),
					Timestamp:       tsTime,
					Endpoint:        endpoint,
					HTTPMethod:      "GET",
					StatusCode:      statusCode,
					LatencyMs:       avgLatencyMs,
					ActiveInstances: activeInstances,
					Channel:         channel,
				})
			}
		}
	}

	return records, nil
}

// CloudMonitoringPushHandler handles POST /ingest/cloud-monitoring.
func CloudMonitoringPushHandler(sink TelemetrySink) http.HandlerFunc {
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
		records, err := ParseCloudMonitoringTimeSeries(body, time.Now().UTC())
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		accepted := sink.Ingest("cloud_monitoring", records)
		writeJSON(w, http.StatusAccepted, map[string]interface{}{
			"status":   "INGESTED",
			"source":   "cloud_monitoring",
			"accepted": accepted,
		})
	}
}

// CloudMonitoringPoller pulls Cloud Run metrics via Cloud Monitoring API v3 using keyless ADC.
type CloudMonitoringPoller struct {
	BaseURL     string
	ProjectID   string
	ServiceName string
	Interval    time.Duration
	Provider    interceptor.TokenProvider
	Sink        TelemetrySink
	Client      *http.Client

	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// NewCloudMonitoringPoller creates a pull-based Cloud Monitoring API v3 poller.
func NewCloudMonitoringPoller(
	projectID string,
	serviceName string,
	interval time.Duration,
	provider interceptor.TokenProvider,
	sink TelemetrySink,
	baseURL string,
	client *http.Client,
) *CloudMonitoringPoller {
	if baseURL == "" {
		baseURL = defaultCloudMonitoringBaseURL
	}
	if interval <= 0 {
		interval = 15 * time.Second
	}
	if client == nil {
		client = &http.Client{Timeout: 5 * time.Second}
	}
	return &CloudMonitoringPoller{
		BaseURL:     strings.TrimRight(baseURL, "/"),
		ProjectID:   strings.TrimSpace(projectID),
		ServiceName: strings.TrimSpace(serviceName),
		Interval:    interval,
		Provider:    provider,
		Sink:        sink,
		Client:      client,
	}
}

func (p *CloudMonitoringPoller) queryMetric(ctx context.Context, token, metricType string, start, end time.Time) ([]byte, error) {
	filter := fmt.Sprintf(`metric.type="%s"`, metricType)
	if p.ServiceName != "" {
		filter += fmt.Sprintf(` AND resource.labels.service_name="%s"`, p.ServiceName)
	}
	q := url.Values{}
	q.Set("filter", filter)
	q.Set("interval.startTime", start.UTC().Format(time.RFC3339))
	q.Set("interval.endTime", end.UTC().Format(time.RFC3339))

	endpoint := fmt.Sprintf("%s/v3/projects/%s/timeSeries?%s", p.BaseURL, p.ProjectID, q.Encode())
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)

	resp, err := p.Client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("cloud monitoring %s HTTP %d: %s", metricType, resp.StatusCode, string(body))
	}
	return io.ReadAll(io.LimitReader(resp.Body, 10<<20))
}

// PollOnce queries request_count, request_latencies, and instance_count and ingests them.
func (p *CloudMonitoringPoller) PollOnce(ctx context.Context) (int, error) {
	if p.Provider == nil {
		return 0, fmt.Errorf("cloud monitoring token provider not configured")
	}
	token, err := p.Provider.Token(ctx)
	if err != nil {
		return 0, err
	}

	end := time.Now().UTC()
	start := end.Add(-p.Interval)
	if p.Interval < 60*time.Second {
		start = end.Add(-60 * time.Second)
	}

	metrics := []string{
		"run.googleapis.com/request_count",
		"run.googleapis.com/request_latencies",
		"run.googleapis.com/container/instance_count",
	}

	var combined []json.RawMessage
	for _, m := range metrics {
		raw, err := p.queryMetric(ctx, token, m, start, end)
		if err != nil {
			return 0, err
		}
		var partial struct {
			TimeSeries []json.RawMessage `json:"timeSeries"`
		}
		if err := json.Unmarshal(raw, &partial); err == nil {
			combined = append(combined, partial.TimeSeries...)
		}
	}

	merged, err := json.Marshal(map[string]interface{}{"timeSeries": combined})
	if err != nil {
		return 0, err
	}
	records, err := ParseCloudMonitoringTimeSeries(merged, end)
	if err != nil {
		return 0, err
	}
	return p.Sink.Ingest("cloud_monitoring", records), nil
}

// Start begins polling Cloud Monitoring periodically in the background.
func (p *CloudMonitoringPoller) Start(parentCtx context.Context) {
	ctx, cancel := context.WithCancel(parentCtx)
	p.cancel = cancel
	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		ticker := time.NewTicker(p.Interval)
		defer ticker.Stop()
		for {
			if _, err := p.PollOnce(ctx); err != nil && ctx.Err() == nil {
				log.Printf("[CloudMonitoringPoller] poll error (%s/%s): %v", p.ProjectID, p.ServiceName, err)
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
}

// Stop stops the background poller and waits for exit.
func (p *CloudMonitoringPoller) Stop() {
	if p.cancel != nil {
		p.cancel()
	}
	p.wg.Wait()
}
