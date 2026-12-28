# PulseGuard Agent Core (Go)

> **Migration Notice (`SP-11`):** As of commit `dd7acce` on `staging`, `agent-core/` has been **fully migrated from Python to zero-dependency Go 1.22** for consistency with `target-store-service/`, `telemetry-interceptor/`, `load-simulator/`, and `demo-dashboard/`. All `.py` runtime files in this directory were replaced and removed.

## Package Layout

- **`cmd/agent/`** — Autonomous agent daemon (`main.go`, `main_test.go`). Replaces `agent_loop.py`. Supports `-mode sim|live`, `-live-scale` (guarded opt-in for Cloud Run Admin API v2 PATCH), `-telemetry-url`, `-store-url`, `-gcp-project`, `-gcp-region`, and `-cloud-run-service`.
- **`engine/`** — `models.go`, `reasoning.go`, `reasoning_test.go`. Ports `TelemetryWindow`, `AnalysisReport`, surge velocity detection, cooldown hysteresis, and UUIDv4 inventory lock triggers.
- **`scaler/`** — `gcp_auth.go` (keyless Workload Identity / ADC), `scaler.go` (guarded Cloud Run Admin API v2 PATCH + `[1, 15]` clamp + `>= 0.85` confidence gate + `GenerateUUIDv4()`), `watchdog.go` (hard `2000ms` fail-safe circuit breaker), and tests.

## Notes for Mayur (`MY-03` – `MY-08`)

- Build new **Vertex AI Gemini structured-output client** (`MY-04`), **fast `<100ms` forecaster** (`MY-05`), and **Shadow Mode counterfactual engine** (`MY-06`) as Go packages under `agent-core/` reusing `scaler.TokenProvider` (`scaler/gcp_auth.go`) and `engine.TelemetryWindow` (`engine/models.go`).
- Preserve all non-negotiable guardrails (`1 <= min_instances <= 15`, `max_instances <= 30`, `confidence_score >= 0.85`, `2000ms` circuit breaker, UUIDv4 idempotent inventory locks).

## Quick Commands

```bash
go vet ./...
go test -v ./...
go run ./cmd/agent -mode sim -seconds 15
go run ./cmd/agent -mode live -telemetry-url http://127.0.0.1:8080/telemetry/window -store-url http://127.0.0.1:8000
```
