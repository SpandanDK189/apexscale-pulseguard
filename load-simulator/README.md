# PulseGuard Flash-Sale Load Simulator

A high-concurrency asynchronous load simulator and **Phase 1 real traffic trace replay & lead-time analyzer** built to test flash-sale traffic surges against `target-store-service` and API gateways.

## 1. Synthetic Spike Generator (`simulate.py`)
* **Three-Phase Surge Profile:** Baseline (`5 RPS`) → Flash-Sale Burst (`150 RPS`) → Cooldown (`10 RPS`).
* **Realistic Traffic Distribution:** 85% `POST /api/checkout` across `amazon`, `flipkart`, `myntra`, `ondc`, `d2c`; 15% `GET /api/products`.
* **Live Per-Second Console Metrics:** RPS, `200 OK`, `503`, `409 Guardrail Locks`, `400 Out of Stock`, and P95 latency.

```bash
pip install -r requirements.txt
python simulate.py --url http://127.0.0.1:8000 --baseline-rps 5 --spike-rps 200 --baseline-sec 10 --spike-sec 30 --cooldown-sec 10
```

## 2. Real Traffic Trace Replay & Lead-Time Validation (`trace_replay.py`, `SN-04`)
Empirically measures whether upstream browsing/catalog/cart acceleration arrives early enough to beat cold starts (`ROADMAP.md` Section 1):
* **Cloud Run threshold:** `> 30s` warning lead time
* **GKE / VM threshold:** `> 60s` warning lead time
* **Verdicts:** `VALIDATED_CLOUD_RUN_AND_GKE`, `VALIDATED_CLOUD_RUN_ONLY`, `PIVOT_RECOMMENDED` (with Option A / B guidance), or `INSUFFICIENT_SIGNAL`.

### Supported Trace Formats (CSV or JSONL / NDJSON)
Accepted timestamp fields: `offset_sec`, `t` (relative seconds), or `timestamp` (ISO-8601, epoch seconds, or epoch ms).
Optional fields: `endpoint` (or `path`), `method` (inferred if omitted), `channel` (default `d2c`), `sku` (default `PROD-FLASH-001`), `quantity` (1–5).

```csv
timestamp,endpoint,method,channel,sku,quantity
2026-12-25T10:00:00Z,/api/products,GET,amazon,PROD-FLASH-001,1
2026-12-25T10:00:45Z,/api/checkout,POST,d2c,PROD-FLASH-001,1
```

### Offline Lead-Time Analysis (Zero Third-Party Dependencies)
```bash
python trace_replay.py \
  --trace sample_traces/sample_early_browse_surge.csv sample_traces/sample_instant_checkout_drop.jsonl \
  --output-json trace_report.json
```

### Live HTTP Replay Against `target-store-service`
```bash
python trace_replay.py \
  --trace sample_traces/sample_early_browse_surge.csv \
  --replay --url http://127.0.0.1:8000 --speed 2.0
```
*(Sample files under `sample_traces/` are **synthetic fixtures** for validating the runner until real customer traces arrive from `TM-02`.)*

### Run Unit Tests
```bash
python -m unittest discover -p "test_*.py" -v
```
