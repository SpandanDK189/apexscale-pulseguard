# PulseGuard Telemetry Interceptor (Go)

High-throughput Go telemetry engine maintaining an in-memory rolling sliding window (`15s` default) and streaming normalized events asynchronously to Google BigQuery using keyless **Workload Identity / ADC** (`SP-05`).

Now supports **non-proxy ingestion (`SP-07`)** so customers can feed telemetry from tools they already run without placing a proxy on their live request path.

## Endpoints

| Method | Path | Source / Purpose |
| :--- | :--- | :--- |
| `GET` | `/healthz` | Liveness/readiness check |
| `POST` | `/telemetry/record` | Direct single-event JSON ingestion |
| `POST` | `/telemetry/webhook-lag` | Update latest marketplace webhook lag (ms) |
| `GET` | `/telemetry/window` | Rolling sliding-window contract (`GEMINI.md` Section 4.1) |
| `POST` | `/ingest/otlp/v1/traces` | OpenTelemetry OTLP/HTTP JSON traces |
| `POST` | `/ingest/otlp/v1/metrics` | OpenTelemetry OTLP/HTTP JSON metrics (sum/histogram/gauge) |
| `POST` | `/ingest/lb-logs` | GCP Pub/Sub push envelopes, Cloud Logging `LogEntry`, JSON array, or NDJSON LB/Envoy/NGINX logs |
| `POST` | `/ingest/prometheus` | Prometheus text exposition push (tracks counter deltas across snapshots) |
| `POST` | `/ingest/cloud-monitoring` | Cloud Monitoring v3 `ListTimeSeriesResponse` push |
| `GET` | `/ingest/status` | Per-source accepted event counts |

## Environment Variables

| Variable | Default | Description |
| :--- | :--- | :--- |
| `PORT` | `8080` | HTTP listen port |
| `WINDOW_SECONDS` | `15` | Sliding window duration in seconds |
| `GCP_PROJECT_ID` | ADC / `pulseguard-apexscale` | Target GCP project for BigQuery & Cloud Monitoring |
| `BIGQUERY_DATASET` | `pulseguard_telemetry` | Target BigQuery dataset |
| `BIGQUERY_TABLE` | `telemetry_events` | Target BigQuery table |
| `PROMETHEUS_SCRAPE_URL` | _(unset)_ | Optional Prometheus `/metrics` URL for background pull scraping |
| `PROMETHEUS_SCRAPE_INTERVAL_SEC` | `5` | Background Prometheus scrape interval |
| `CLOUD_MONITORING_POLL_ENABLED` | `false` | Set `true` to enable keyless Cloud Monitoring v3 polling |
| `CLOUD_MONITORING_SERVICE` | _(unset)_ | Cloud Run `service_name` filter for Cloud Monitoring poller |
| `CLOUD_MONITORING_INTERVAL_SEC` | `15` | Background Cloud Monitoring poll interval |

## Test & Run

```bash
go vet ./...
go test -v ./...
go run .
```
