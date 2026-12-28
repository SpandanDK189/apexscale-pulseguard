# PulseGuard Flash-Sale Load Simulator (Go)

A zero-dependency Go high-concurrency load simulator and **Phase 1 real traffic trace replay & lead-time analyzer** built to test flash-sale traffic surges against `target-store-service` and API gateways.

## 1. Synthetic Spike Generator (`cmd/simulate`)
* **Three-Phase Surge Profile:** Baseline (`5 RPS`) → Flash-Sale Burst (`150 RPS`) → Cooldown (`10 RPS`).
* **Realistic Traffic Distribution:** 85% `POST /api/checkout` across `amazon`, `flipkart`, `myntra`, `ondc`, `d2c`; 15% `GET /api/products`.
* **Live Per-Second Console Metrics:** RPS, `200 OK`, `503`, `409 Guardrail Locks`, `400 Out of Stock`, and P95 latency.

```bash
go run ./cmd/simulate -url http://127.0.0.1:8000 -baseline-rps 5 -spike-rps 200 -baseline-sec 10 -spike-sec 30 -cooldown-sec 10
```

## 2. Real Traffic Trace Replay & Lead-Time Validation (`cmd/trace-replay`, `SN-04`)
Empirically measures whether upstream browsing/catalog/cart acceleration arrives early enough to beat cold starts (`ROADMAP.md` Section 1):
* **Cloud Run threshold:** `> 30s` warning lead time
* **GKE / VM threshold:** `> 60s` warning lead time
* **Verdicts:** `VALIDATED_CLOUD_RUN_AND_GKE`, `VALIDATED_CLOUD_RUN_ONLY`, `PIVOT_RECOMMENDED` (with Option A / B guidance), or `INSUFFICIENT_SIGNAL`.

### Supported Trace Formats (CSV or JSONL / NDJSON)
Accepted timestamp fields: `offset_sec`, `t` (relative seconds), or `timestamp` (ISO-8601, epoch seconds, or epoch ms).
Optional fields: `endpoint` (or `path`), `method` (inferred if omitted), `channel` (default `d2c`), `sku` (default `PROD-FLASH-001`), `quantity` (1–5).

### Offline Lead-Time Analysis (Zero Third-Party Dependencies)
```bash
go run ./cmd/trace-replay \
  -trace sample_traces/sample_early_browse_surge.csv,sample_traces/sample_instant_checkout_drop.jsonl \
  -output-json trace_report.json
```

### Live HTTP Replay Against `target-store-service`
```bash
go run ./cmd/trace-replay \
  -trace sample_traces/sample_early_browse_surge.csv \
  -replay -url http://127.0.0.1:8000 -speed 2.0
```
*(Sample files under `sample_traces/` are **synthetic fixtures** for validating the runner until real customer traces arrive from `TM-02`.)*

### Run Unit Tests
```bash
go vet ./...
go test -v ./...
```
