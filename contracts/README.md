# PulseGuard Versioned Contracts (`contracts/`)

This directory defines the canonical, versioned **JSON Schema (Draft-07)** contracts shared between:

- **`telemetry-interceptor/`** — produces `telemetry-window.v2` (backward-compatible extension of `GEMINI.md` Section 4.1).
- **`agent-core/`** — consumes `telemetry-window.v2`, emits `vertex-ai-decision.v2`, `shadow-decision.v2`, `shadow-report.v2`, and `marketing-calendar-runbook.v2`.
- **`demo-dashboard/`** — validates and renders `shadow-decision.v2` (`src/contracts/telemetrySchemas.js`) and `shadow-report.v2` (`src/contracts/shadowReport.js`).

## Versioning Policy

1. **`v1` Compatibility:** All `GEMINI.md` Section 4.1 & 4.2 fields remain valid and required so legacy clients and dry-run harnesses never break.
2. **`v2` Additive Evolution:** New fields (`schema_version`, `ingestion_source`, `counterfactual`, `data_provenance`, etc.) are added strictly with explicit types and deterministic bounds.
3. **Non-Negotiable Guardrails Enforced in Schema:**
   - `1 <= recommended_min_instances <= 15` (and `max_instances` ceiling `<= 30`)
   - `0.0 <= confidence_score <= 1.0` (actuation gate `>= 0.85` enforced in Go runtime)
   - `reasoning` `maxLength: 500`
   - `lock_channels` enum: `["amazon", "flipkart", "myntra", "ondc", "all"]`
   - `watchdog_budget_ms`: `2000`
   - `passive_read_only`: `true` on all Shadow Mode reports

## Schema Index

| File | Schema Version | Primary Producer | Primary Consumers |
| :--- | :--- | :--- | :--- |
| [telemetry-window.v2.schema.json](./telemetry-window.v2.schema.json) | `v2` (extends 4.1) | `telemetry-interceptor/` | `agent-core/`, `demo-dashboard/` |
| [vertex-ai-decision.v2.schema.json](./vertex-ai-decision.v2.schema.json) | `v2` (extends 4.2) | Vertex AI Gemini (`agent-core/engine/vertex_ai.go`) | `agent-core/scaler/` |
| [shadow-decision.v2.schema.json](./shadow-decision.v2.schema.json) | `v2` | `agent-core/engine/shadow_mode.go` (`GET /shadow/latest`) | `demo-dashboard/` (`normalizeShadowDecision`) |
| [shadow-report.v2.schema.json](./shadow-report.v2.schema.json) | `v2-shadow-report` | `agent-core/engine/shadow_mode.go` (`GET /shadow/report`) | `demo-dashboard/` (`normalizeShadowReport`), Runbooks |
| [marketing-calendar-runbook.v2.schema.json](./marketing-calendar-runbook.v2.schema.json) | `v2-runbook` | `agent-core/engine/runbooks.go` (`/admin/calendar/evaluate`, `/admin/runbook`) | SRE / Operations |
