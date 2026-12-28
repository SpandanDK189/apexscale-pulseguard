# PulseGuard Demo Dashboard (Team ApexScale)

React + Vite dashboard with **strict separation** between measured live/shadow telemetry and client-side synthetic simulation data.

## Dashboard Modes
Switch modes at any time from the top bar (also addressable via `?mode=live`, `?mode=shadow`, or `?mode=simulation`):

1. **Live Telemetry (`MEASURED · LIVE`) — default**
   - Polls `GET /telemetry/window` from `telemetry-interceptor` (`GEMINI.md` §4.1) and `GET /api/inventory/status` from Go `target-store-service`.
   - Zero synthetic fallbacks: if backend services are offline, diagnostic errors and startup commands are displayed instead of fake numbers.
   - Displays live sparklines (last 30 real polls), endpoint breakdown, stacked stock bar, locked marketplace channels, and a measured poll log.
2. **Shadow Mode (`SHADOW · PASSIVE READ-ONLY`)**
   - Includes two sub-tabs:
     - **Live Shadow Observation:** Read-only passive view with deterministic `GEMINI.md` guardrail rule checks (`webhook_lag > 500ms`, `5xx > 3%`, `ΔRPS > 30 & stock < 50`) and optional `GET <agentUrl>/shadow/latest` polling (`MY-03` / `MY-06` forward-compatible).
     - **Executive Report & Export (`SN-05`):** Aggregates captured live shadow observations (up to 500 polls) with zero synthetic metrics, supports fetching `GET <agentUrl>/shadow/report`, importing saved `.json` audit reports or decision arrays, editing pilot metadata (`customer_name`, `service_name`, `environment`, `region`, `notes`), exporting auditable **JSON**, and generating a print-ready **PDF Executive Summary**.
3. **Simulation Mode (`SIMULATED · SYNTHETIC DEMO`)**
   - Client-side synthetic traffic waves, illustrative Before/After cards, assumption-based financial extrapolations, guided tour, and 2000ms watchdog toggle.
   - Every section carries an explicit `SIMULATED` badge.
   - Mirroring synthetic traffic to the local interceptor is **off by default** (explicit opt-in checkbox) so simulation never silently writes fake events to live BigQuery.

## Environment Variables
| Variable | Dev Default | Production Default | Purpose |
| :--- | :--- | :--- | :--- |
| `VITE_INTERCEPTOR_URL` | `/proxy/interceptor` | `http://127.0.0.1:8080` | Base URL for `telemetry-interceptor` |
| `VITE_STORE_URL` | `/proxy/store` | `http://127.0.0.1:8000` | Base URL for `target-store-service` |
| `VITE_AGENT_URL` | `""` (optional) | `""` (optional) | Base URL for `agent-core` Shadow Mode (`GET /shadow/latest`, `GET /shadow/report`) |

Custom URLs can also be edited at runtime inside the **Endpoints** drawer (persisted in `localStorage`).

## Setup, Run, Test & Build
```bash
npm install
npm run dev      # http://localhost:3000 (uses Vite proxies for local services)
node --test src/__tests__/telemetrySchemas.test.js src/__tests__/shadowReport.test.js
npm run build
```

> **CORS Note:** In local dev (`npm run dev`), Vite proxies `/proxy/interceptor` → `http://127.0.0.1:8080` and `/proxy/store` → `http://127.0.0.1:8000` so `/telemetry/window` works without editing `telemetry-interceptor`. For deployed production builds, point `VITE_INTERCEPTOR_URL` and `VITE_STORE_URL` at CORS-enabled origins or reverse proxies.
