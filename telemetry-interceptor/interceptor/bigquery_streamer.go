package interceptor

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

const defaultBigQueryBaseURL = "https://bigquery.googleapis.com"

// BigQueryStreamer asynchronously buffers records and streams them directly into GCP BigQuery
// using keyless-first Workload Identity / Application Default Credentials.
type BigQueryStreamer struct {
	queue         chan TelemetryRecord
	batchSize     int
	flushTimeout  time.Duration
	projectID     string
	datasetID     string
	tableID       string
	bqBaseURL     string
	tokenProvider TokenProvider
	httpClient    *http.Client
	wg            sync.WaitGroup
	ctx           context.Context
	cancel        context.CancelFunc
}

// NewBigQueryStreamer creates and starts the streaming exporter using GCP ADC / Workload Identity.
func NewBigQueryStreamer(bufferCapacity int, batchSize int, flushTimeout time.Duration) *BigQueryStreamer {
	initCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	provider := NewADCTokenProvider(initCtx, ADCConfig{
		Scope: defaultBigQueryScope,
	})
	return NewBigQueryStreamerWithProvider(bufferCapacity, batchSize, flushTimeout, provider, defaultBigQueryBaseURL)
}

// NewBigQueryStreamerWithProvider creates a BigQueryStreamer with an explicit TokenProvider and base URL.
func NewBigQueryStreamerWithProvider(
	bufferCapacity int,
	batchSize int,
	flushTimeout time.Duration,
	provider TokenProvider,
	bqBaseURL string,
) *BigQueryStreamer {
	ctx, cancel := context.WithCancel(context.Background())

	if bqBaseURL == "" {
		bqBaseURL = defaultBigQueryBaseURL
	}

	projectID := strings.TrimSpace(os.Getenv("GCP_PROJECT_ID"))
	if projectID == "" {
		projectID = strings.TrimSpace(os.Getenv("GOOGLE_CLOUD_PROJECT"))
	}
	if projectID == "" && provider != nil {
		projectID = strings.TrimSpace(provider.ProjectID())
	}
	if projectID == "" {
		projectID = "pulseguard-apexscale"
	}

	datasetID := strings.TrimSpace(os.Getenv("BIGQUERY_DATASET"))
	if datasetID == "" {
		datasetID = "pulseguard_telemetry"
	}

	tableID := strings.TrimSpace(os.Getenv("BIGQUERY_TABLE"))
	if tableID == "" {
		tableID = "telemetry_events"
	}

	bqs := &BigQueryStreamer{
		queue:         make(chan TelemetryRecord, bufferCapacity),
		batchSize:     batchSize,
		flushTimeout:  flushTimeout,
		projectID:     projectID,
		datasetID:     datasetID,
		tableID:       tableID,
		bqBaseURL:     strings.TrimRight(bqBaseURL, "/"),
		tokenProvider: provider,
		httpClient:    &http.Client{Timeout: 5 * time.Second},
		ctx:           ctx,
		cancel:        cancel,
	}

	if provider != nil && provider.AuthMode() != "none" {
		log.Printf("[BigQueryStreamer] Live BigQuery streaming enabled for %s.%s.%s (auth: %s)",
			bqs.projectID, bqs.datasetID, bqs.tableID, provider.AuthMode())
	} else {
		log.Printf("[BigQueryStreamer] Running in mock streaming mode (no GCP Workload Identity / ADC credentials found)")
	}

	bqs.wg.Add(1)
	go bqs.worker()
	return bqs
}

// Enqueue submits a record for streaming. If the queue is saturated, it drops to preserve latency.
func (bqs *BigQueryStreamer) Enqueue(rec TelemetryRecord) bool {
	select {
	case bqs.queue <- rec:
		return true
	default:
		log.Printf("[BigQueryStreamer] Warning: buffer saturated, dropping telemetry event %s", rec.EventID)
		return false
	}
}

func (bqs *BigQueryStreamer) worker() {
	defer bqs.wg.Done()
	ticker := time.NewTicker(bqs.flushTimeout)
	defer ticker.Stop()

	batch := make([]TelemetryRecord, 0, bqs.batchSize)

	flush := func() {
		if len(batch) == 0 {
			return
		}
		bqs.flushBatch(batch)
		batch = make([]TelemetryRecord, 0, bqs.batchSize)
	}

	for {
		select {
		case <-bqs.ctx.Done():
			for len(bqs.queue) > 0 {
				batch = append(batch, <-bqs.queue)
				if len(batch) >= bqs.batchSize {
					flush()
				}
			}
			flush()
			return

		case rec := <-bqs.queue:
			batch = append(batch, rec)
			if len(batch) >= bqs.batchSize {
				flush()
			}

		case <-ticker.C:
			flush()
		}
	}
}

// flushBatch streams the buffered telemetry records to Google Cloud BigQuery.
func (bqs *BigQueryStreamer) flushBatch(batch []TelemetryRecord) {
	if bqs.tokenProvider == nil || bqs.tokenProvider.AuthMode() == "none" {
		fmt.Printf("[BigQueryStreamer] [Mock] Streamed batch of %d records (no GCP ADC credentials)\n", len(batch))
		return
	}

	// Use a bounded independent context so graceful Stop() drains buffered rows cleanly.
	flushCtx, flushCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer flushCancel()

	token, err := bqs.tokenProvider.Token(flushCtx)
	if err != nil {
		log.Printf("[BigQueryStreamer] Error authenticating to BigQuery (%s): %v", bqs.tokenProvider.AuthMode(), err)
		return
	}

	type RowPayload struct {
		InsertID string                 `json:"insertId"`
		JSON     map[string]interface{} `json:"json"`
	}

	type InsertAllRequest struct {
		Kind string       `json:"kind"`
		Rows []RowPayload `json:"rows"`
	}

	rows := make([]RowPayload, 0, len(batch))
	for _, rec := range batch {
		tsStr := rec.Timestamp.Format(time.RFC3339Nano)
		channel := rec.Channel
		if channel == "" {
			channel = "d2c"
		}

		rows = append(rows, RowPayload{
			InsertID: rec.EventID,
			JSON: map[string]interface{}{
				"event_id":         rec.EventID,
				"timestamp":        tsStr,
				"endpoint":         rec.Endpoint,
				"http_method":      rec.HTTPMethod,
				"status_code":      rec.StatusCode,
				"latency_ms":       rec.LatencyMs,
				"queue_depth":      rec.QueueDepth,
				"active_instances": rec.ActiveInstances,
				"channel":          channel,
			},
		})
	}

	reqPayload := InsertAllRequest{
		Kind: "bigquery#tableDataInsertAllRequest",
		Rows: rows,
	}

	payloadBytes, err := json.Marshal(reqPayload)
	if err != nil {
		log.Printf("[BigQueryStreamer] Error serializing rows: %v", err)
		return
	}

	apiURL := fmt.Sprintf(
		"%s/bigquery/v2/projects/%s/datasets/%s/tables/%s/insertAll",
		bqs.bqBaseURL, bqs.projectID, bqs.datasetID, bqs.tableID,
	)

	req, err := http.NewRequestWithContext(flushCtx, http.MethodPost, apiURL, bytes.NewReader(payloadBytes))
	if err != nil {
		log.Printf("[BigQueryStreamer] Error creating HTTP request: %v", err)
		return
	}

	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")

	resp, err := bqs.httpClient.Do(req)
	if err != nil {
		log.Printf("[BigQueryStreamer] BigQuery insertAll network error: %v", err)
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		respBody, _ := io.ReadAll(resp.Body)
		log.Printf("[BigQueryStreamer] BigQuery API error (status %d): %s", resp.StatusCode, string(respBody))
		return
	}

	var insertAllResp struct {
		InsertErrors []struct {
			Index  int `json:"index"`
			Errors []struct {
				Reason  string `json:"reason"`
				Message string `json:"message"`
			} `json:"errors"`
		} `json:"insertErrors"`
	}

	if err := json.NewDecoder(resp.Body).Decode(&insertAllResp); err == nil && len(insertAllResp.InsertErrors) > 0 {
		log.Printf("[BigQueryStreamer] Inserted with %d row errors: %+v", len(insertAllResp.InsertErrors), insertAllResp.InsertErrors[0])
		return
	}

	log.Printf("[BigQueryStreamer] Streamed %d telemetry events to BigQuery %s.%s.%s",
		len(batch), bqs.projectID, bqs.datasetID, bqs.tableID)
}

// Stop drains and terminates the background worker gracefully.
func (bqs *BigQueryStreamer) Stop() {
	bqs.cancel()
	bqs.wg.Wait()
}
