# PulseGuard Least-Privilege IAM & SOC 2 Readiness Baseline (`SP-08`)

> **Policy:** Zero static service account key files (`gcp-key.json`). All production services authenticate via **GCP Workload Identity / attached service accounts** and locally via `gcloud auth application-default login`.

---

## 1. Dedicated Service Accounts

| Service Account | Service | Minimal Roles | Why |
| :--- | :--- | :--- | :--- |
| `pulseguard-interceptor-sa` | `telemetry-interceptor` | `roles/bigquery.dataEditor` (dataset-scoped), `roles/monitoring.viewer`, `roles/logging.logWriter` | Streams telemetry to BigQuery and optionally polls Cloud Monitoring metrics; cannot mutate compute or secrets. |
| `pulseguard-agent-sa` | `agent-core` | Custom role `pulseguardCloudRunScaler` (`run.services.get`, `run.services.update`), `roles/secretmanager.secretAccessor` (secret-scoped), `roles/logging.logWriter`, `roles/aiplatform.user` (for `MY-04` Vertex AI) | Only patches `minInstanceCount` on authorized Cloud Run services and reads assigned secrets; cannot delete services, change IAM, or access unrelated buckets. |

---

## 2. Custom Minimal Cloud Run Scaler Role (`pulseguardCloudRunScaler`)

Instead of granting broad `roles/run.admin` or `roles/editor`, bind a custom role containing only:
- `run.services.get`
- `run.services.update`

Apply via [setup_least_privilege_iam.sh](./setup_least_privilege_iam.sh).

---

## 3. Instant Manual Kill Switch

Operators can halt autonomous scaling in **under 1 second** through any of three independent mechanisms (evaluated in order before every scaling or lock action):

1. **Admin HTTP API (in-memory atomic):**
   - `POST /admin/kill-switch/engage` with optional `{"reason":"incident ticket #123"}`
   - `POST /admin/kill-switch/disengage`
   - `GET /admin/kill-switch`
2. **Environment variable:** `PULSEGUARD_KILL_SWITCH=true` (accepts `1`, `true`, `yes`, `on`)
3. **Sentinel file:** create file at `PULSEGUARD_KILL_SWITCH_FILE` (first line logged as reason)

When engaged, `CloudRunScaler.ApplyDecision` returns `KILL_SWITCH_ENGAGED: Native Autoscaler Active`, leaves `min_instances` untouched, skips external inventory locks, and records an immutable audit event.

---

## 4. SOC 2 Readiness Mapping

| Control Area | PulseGuard Implementation |
| :--- | :--- |
| **Access Control (CC6.1)** | Keyless Workload Identity / ADC (`SP-05`), dedicated SAs, custom minimal scaler role, CI secret-file block (`SP-09`). |
| **Secrets Management (CC6.7)** | `scaler.SecretManagerClient` with CRC32C Castagnoli payload integrity verification (`agent-core/scaler/secrets.go`). |
| **Change Management & Audit Trail (CC7.2 / CC8.1)** | SHA-256 hash-chained `ImmutableAuditLogger` (`agent-core/scaler/audit.go`) recording every scaling decision (`APPLIED`, `IGNORED_LOW_CONFIDENCE`, `NO_ACTION_REQUIRED`, `KILL_SWITCH_ENGAGED`, `FAILSAFE_ENGAGED`) with structured Cloud Logging JSON output and `GET /admin/audit` tamper verification (`chain_valid`). |
| **Incident Containment (CC7.4)** | Instant 3-layer manual kill switch + non-negotiable `2000ms` circuit breaker + `[1, 15]` clamp + `>= 0.85` confidence gate. |
