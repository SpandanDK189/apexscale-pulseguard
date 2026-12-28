# Target Store Service (Go)

Lightweight flash-sale e-commerce checkout & catalog microservice written in **Go (`net/http`, zero external dependencies)** to demonstrate the failure modes of **reactive autoscaling** and the recovery benefits of **PulseGuard's proactive scaling and inventory guardrails**.

## Key Features & Deliberate Bottlenecks
* **Simulated Processing Delay:** Defaults to `200ms` (configurable via `CHECKOUT_DELAY_MS`) to mimic transactional database locks & payment gateway latency.
* **Per-Instance Concurrency Threshold:** Defaults to `10` concurrent requests (configurable via `MAX_CONCURRENCY`). Returns `503 Service Unavailable` immediately when saturated or after an `80ms` queue timeout.
* **Deterministic Scaling Endpoint:** `POST /api/scale` adjusts allocated instances (clamped strictly to `1..15`) and sets `max_concurrency = instances * 10`.
* **Idempotent Multi-Channel Stock Locking:** `POST /api/inventory/lock` and `POST /mock-marketplace/lock-stock` enforce UUIDv4 `idempotency_key` deduplication (replays return `ALREADY_LOCKED` without double-locking).
* **Telemetry Headers & Async Forwarding:** Injects `X-PulseGuard-Instance`, `X-PulseGuard-Concurrency`, `X-PulseGuard-Queue-Depth`, and `X-PulseGuard-Latency-Ms` on every response and asynchronously posts non-`/health` events to `telemetry-interceptor` (`500ms` timeout, never blocks checkout).
* **Instant Demo Reset:** `POST /api/reset` cleanly clears counters, locks, scaling state, and inventory for repeatable runs.

## Environment Variables
| Variable | Default | Description |
| :--- | :--- | :--- |
| `PORT` | `8080` | HTTP listen port (`0.0.0.0:$PORT`) |
| `CHECKOUT_DELAY_MS` | `200` | Simulated checkout processing latency in ms |
| `MAX_CONCURRENCY` | `10` | Initial per-instance concurrency cap |
| `INITIAL_STOCK` | `500` | Initial stock for `PROD-FLASH-001` |
| `HOSTNAME` | `inst-<hex>` | Instance identifier reported in responses/headers |
| `TELEMETRY_INGEST_URL` | — | Full URL to `POST /telemetry/record` (takes priority) |
| `TELEMETRY_INTERCEPTOR_URL` | — | Base URL of `telemetry-interceptor` (`/telemetry/record` appended) |
| `OMS_PROVIDER` | `mock` | Pluggable OMS/marketplace connector (`mock`, `unicommerce`, `amazon`, `flipkart`, `ondc`, `marketplace-multi`) |
| `UNICOMMERCE_BASE_URL` | — | Unicommerce Uniware sandbox/prod base URL |
| `UNICOMMERCE_API_TOKEN` | — | Unicommerce Bearer API token |
| `UNICOMMERCE_FACILITY_CODE` | `DEFAULT` | Unicommerce facility header |
| `UNICOMMERCE_MODE` | `sandbox` | `sandbox` or `production` |
| `OMS_TIMEOUT_MS` | `1500` | OMS HTTP timeout in ms (clamped `<= 2000ms`) |
| `OMS_STRICT_INIT` | `false` | Fail startup if configured OMS init fails (otherwise falls back to `mock`) |
| `AMAZON_SP_ACCESS_TOKEN` / `AMAZON_SELLER_ID` | — | Amazon SP-API credentials (`AMAZON_MARKETPLACE_ID` defaults to India `A21TJRUUN4KGV`) |
| `FLIPKART_ACCESS_TOKEN` / `FLIPKART_LOCATION_ID` | — | Flipkart Seller API v3 credentials (`FLIPKART_BASE_URL` defaults to sandbox) |
| `ONDC_SUBSCRIBER_ID` / `ONDC_BPP_ID` / `ONDC_AUTH_HEADER` | — | ONDC Beckn v1.2 credentials (`ONDC_DOMAIN` defaults to `ONDC:RET10`) |

If neither telemetry variable is set, defaults to `http://127.0.0.1:8080/telemetry/record`.

## Endpoints
* `GET /health` — Health check & active concurrency report
* `GET /api/products` — Catalog items & live inventory levels
* `POST /api/checkout` — Checkout request (`sku`/`product_id`, `quantity` 1–5, `channel`, `customer_id`)
* `POST /api/inventory/lock` (alias: `POST /mock-marketplace/lock-stock`) — Idempotent safety stock lock
* `POST /api/inventory/unlock` (alias: `POST /mock-marketplace/unlock-stock`) — Release locked stock (empty body unlocks all)
* `GET /api/inventory/status` — Live inventory breakdown, locked channels & 503 error stats
* `GET /api/oms/status` — Active OMS connector provider, mode, health & registered providers (`connectors/oms/`)
* `POST /api/reset` — Reset counters, locks & stock
* `POST /api/config` — Dynamically update `delay_ms` (0–5000) and `max_concurrency` (1–100)
* `POST /api/scale` — Adjust allocated instances (clamped `1..15`) and concurrency

## Local Run, Test & Build
```bash
# Run locally
PORT=8080 go run .

# Vet & run tests
go vet ./...
go test -v ./...

# Build binary
go build -o store .
```
