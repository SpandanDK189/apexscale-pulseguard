# PulseGuard Agent Core (Go)

Zero-dependency **Go 1.22** autonomous resilience & marketplace inventory guardrail engine powering PulseGuard.

## Package Layout

- **`cmd/agent/`** — Autonomous agent daemon (`main.go`, `main_test.go`). Supports `-mode sim|live|shadow`, `-live-scale` (guarded opt-in for Cloud Run / GKE mutations), `-target cloudrun|gke`, `-enable-gemini`, `-vertex-model`, `-vertex-region`, `-pilot-customer`, `-pilot-env`, and `-admin-addr`.
- **`engine/`**
  - `models.go` — `TelemetryWindow` & `AnalysisReport` structs (aligned with `GEMINI.md` and `contracts/`).
  - `forecaster.go` — **Fast `<100ms` statistical traffic slope forecaster (`MY-05`)** using Holt's Double Exponential Smoothing, AR(2) RPS acceleration, upstream catalog/browse lead signals, and a bounded GBM-style logistic score.
  - `vertex_ai.go` — **Google Gemini via Vertex AI Structured Output client (`MY-04`)** using keyless Workload Identity / ADC tokens (`scaler.TokenProvider`), strict `responseSchema`, `<= 1800ms` timeout cap, and deterministic `SanitizeDecision` guardrails.
  - `reasoning.go` — `ReasoningEngine` coordinating forecast + optional Gemini LLM correlation, cooldown hysteresis, and UUIDv4 idempotent inventory lock triggers.
  - `shadow_mode.go` — **Passive read-only Shadow Mode counterfactual engine (`MY-06`)** emitting `ShadowDecisionV2` (`GET /shadow/latest`) and `ShadowReportV2` (`GET /shadow/report`) aligned with `demo-dashboard/src/contracts/`.
  - `runbooks.go` — **Marketing-calendar pre-warm evaluator & automated post-incident runbook generator (`MY-08`)** with Vertex AI Gemini structured output and deterministic offline fallback.
  - `*_test.go` — **Unit, `<2000ms` latency-budget, contract, and adversarial LLM hallucination regression tests (`MY-07`)**.
- **`scaler/`** — `actuator.go`, `gcp_auth.go` (keyless Workload Identity / ADC), `scaler.go` (Cloud Run Admin API v2 PATCH), `gke_scaler.go` (HPA v2 / KEDA `ScaledObject`), `security.go` (3-layer kill switch), `audit.go` (SHA-256 hash-chained audit log), `secrets.go` (Secret Manager v1 client), and `watchdog.go` (hard `2000ms` fail-safe circuit breaker).

## HTTP Endpoints (`-admin-addr :9090`)

| Method & Path | Purpose |
| :--- | :--- |
| `GET /healthz` | Liveness probe |
| `GET /shadow/latest` | Latest `ShadowDecisionV2` counterfactual (matches `contracts/shadow-decision.v2.schema.json`) |
| `GET /shadow/report` | Aggregate `ShadowReportV2` pilot report (`data_provenance: AGENT_REPORT_API`, `passive_read_only: true`) |
| `POST /admin/calendar/evaluate` | Evaluates `CampaignEvent[]` and returns bounded `PreWarmRecommendation` |
| `POST /admin/runbook` | Generates structured + Markdown `IncidentRunbook` from current or supplied `ShadowReportV2` |
| `GET /admin/kill-switch` | Kill-switch status |
| `POST /admin/kill-switch/engage` | Immediately halts all scaling mutations |
| `POST /admin/kill-switch/disengage` | Re-enables scaling mutations |
| `GET /admin/audit` | Verifies SHA-256 audit hash chain and returns immutable log entries |

## Quick Commands

```bash
go vet ./...
go test -v ./...
go run ./cmd/agent -mode sim -seconds 15
go run ./cmd/agent -mode shadow -telemetry-url http://127.0.0.1:8080/telemetry/window -admin-addr :9090
go run ./cmd/agent -mode live -enable-gemini -gcp-project pulseguard-apexscale -telemetry-url http://127.0.0.1:8080/telemetry/window -store-url http://127.0.0.1:8000 -admin-addr :9090
```

## Non-Negotiable Guardrails

- `1 <= min_instances <= 15`, `max_instances <= 30`
- `confidence_score >= 0.85` required for actuation
- Hard `2000ms` circuit breaker (`FAILSAFE_ENGAGED: Native Autoscaler Active`)
- RFC 4122 UUIDv4 idempotent inventory locks
- Zero live mutations in `-mode shadow`
