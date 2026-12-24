# PulseGuard — Production & Go-To-Market Roadmap

> **Product:** PulseGuard (Autonomous Multi-Cloud Resilience & Marketplace API Inventory Guardrail Agent)  
> **Team:** ApexScale (Spandan, Santosh, Mayur)

---

## 0. Current Baseline: What's Real Today vs. Gaps to Close

Before approaching enterprise engineers, cloud partner teams, or investors, we must be transparent about what is implemented today versus what is still simulated or missing:

| Area | Current State | What a Technical Reviewer Will See | Gap to Close |
| :--- | :--- | :--- | :--- |
| **Gemini in Decision Loop** | `agent-core/reasoning_engine.py` uses fixed if/else rules and a queuing formula (no live Gemini API call). | "Where's the model?" | Wire real Vertex AI / Gemini structured output for multi-signal correlation & policy reasoning alongside a fast statistical/ML forecaster. |
| **Cloud Run Scaling** | `agent-core` runs with `--dry-run`; no live Cloud Run service has been patched end-to-end yet. | Not proven end-to-end. | Enable real Cloud Run Admin API v2 `projects.locations.services.patch` via Workload Identity behind a guarded feature flag. |
| **Dashboard Metrics** | 503 counts, dollar losses, and ROI numbers in `demo-dashboard/src/App.jsx` are simulated client-side. | Demo numbers, not measured production results. | Feed live telemetry/incident logs and clearly separate simulation mode from live shadow/production telemetry. |
| **Inventory Locks** | Requests hit a mock endpoint rather than Amazon SP-API, Flipkart Seller APIs, or ONDC. | Mock integration. | Partner/integrate with multi-channel OMS/inventory platforms first, then direct marketplace APIs. |
| **Real Existing Assets** | Go 15-second sliding-window interceptor (`telemetry-interceptor/`), live BigQuery streaming, deterministic guardrails & 2000ms watchdog, deployed Cloud Run interceptor service. | Solid engineering starting point. | Preserve hard guardrails (`1 <= min_instances <= 15`, `max_instances <= 30`, `confidence >= 0.85`, 2000ms fallback) across all production upgrades. |

> [!CAUTION]
> Do **not** cite unmeasured claims (such as *"15% head-based sampling retains 99.9% accuracy"*) in investor pitches or technical reviews until benchmarked on real traffic traces.

---

## 1. Phase 1: Validate the Core Hypothesis (Weeks 1–4)

Everything depends on one empirical question: **does upstream traffic (browsing, catalog, cart) give a warning signal early enough to beat container/node cold starts?**

- **Cloud Run cold starts:** ~5–30 seconds → requires a warning lead time `> 30s`.
- **GKE nodes & VMs:** ~1–5 minutes → requires a much longer lead time (higher enterprise value, harder prediction problem).
- **Competitive Reality Check:**
  - **Existing hyperscaler tools:** AWS EC2 Predictive Scaling, GCP MIG Predictive Autoscaling, and Azure VMSS Predictive Autoscale already forecast **daily and weekly cycles**.
  - **Fast reactive scalers:** KEDA and Karpenter scale quickly, but still react *after* load arrives.
  - **PulseGuard's Wedge:** **Sudden, unscheduled spikes** (influencer drops, TV spots, cricket/live moments, flash ticket releases) + **Cloud Run's lack of predictive scaling** + **coupled multi-channel inventory protection**.
  - **Weak Pitch Warning:** *Scheduled* sales are a weak wedge because engineering teams already pre-scale manually ahead of planned events.

### Validation Actions
1. **Customer Discovery:** Interview **20–30 SRE or engineering leads** across D2C brands, quick-commerce, ticketing, edtech (exam/result days), and fintech (IPO/market open spikes).
2. **Trace Benchmarking:** Collect **real production traffic traces from 3–5 teams** and measure the actual time lag between upstream browsing acceleration and checkout saturation.
3. **Hard Stop / Pivot Rule:** If median warning lead time across real traces is shorter than cold-start provisioning time, pivot immediately:
   - *Option A:* Pre-warming triggered by marketing calendars, webhook events, or social/campaign signals.
   - *Option B:* Focus strictly on high-concurrency inventory contention & multi-channel stock locking.

---

## 2. Phase 2: Make the Technology Production-Real (Weeks 3–12)

| Workstream | What to Build | Owner |
| :--- | :--- | :--- |
| **AI & Forecasting Architecture** | Keep the sub-second critical scaling path on a lightweight statistical/ML forecaster (Prophet/ARIMA or small GBM on slope features running well under `100ms`). Use **Gemini via Vertex AI (Structured Output)** for multi-signal correlation, incident explanations, dynamic policy tuning, marketing calendar parsing, and post-incident runbook drafting. | **Mayur** |
| **Non-Invasive Telemetry Ingestion** | Ingest from what teams already run—**OpenTelemetry (OTel), Cloud Monitoring, Load Balancer logs, and Prometheus**—instead of forcing an inline request-path proxy in front of customer production traffic. | **Spandan** |
| **Real Actuation (GCP First)** | Implement live **Cloud Run Admin API v2** patching using least-privilege **Workload Identity** (zero static `gcp-key.json` key files). Follow with GKE (**HPA / KEDA**). Add AWS (ECS/EKS, Lambda Provisioned Concurrency) and Azure (Container Apps/AKS) only after paying GCP demand. | **Spandan** |
| **Shadow Mode ⭐ (Primary Sales Tool)** | Run passively alongside the customer's native autoscaler and generate verifiable reports: *"Here is what PulseGuard would have pre-scaled, and the exact 503s / latency spikes it would have prevented."* Zero production risk during trials. | **All** |
| **Inventory Integrations** | Integrate with established Indian/global OMS & multi-channel inventory platforms (**Unicommerce, EasyEcom, Vinculum**) via partnerships rather than rebuilding every marketplace API from scratch. Add direct **Amazon SP-API, Flipkart Seller APIs, and ONDC** connectors later. | **Santosh** |
| **Production Security Basics** | GCP Secret Manager, immutable scaling audit logs, scoped IAM roles, and an instant manual kill switch. Prepare foundations for SOC 2 compliance. | **Spandan** |

---

## 3. Phase 3: Design Partner Pilots (Months 3–6)

1. **Onboard 2–3 Design Partners** (free or heavily discounted) running production workloads on Google Cloud Run or GKE.
2. **Staged Rollout:**
   - **Weeks 1–4:** **Shadow Mode** only (observe, forecast, log counterfactuals).
   - **Weeks 5+:** **Guarded Active Mode** enforcing `GEMINI.md` hard deterministic limits (`confidence_score >= 0.85`, `1 <= min_instances <= 15`, `max_instances <= 30`, `2000ms` circuit-breaker fallback).
3. **Measure Real Production Outcomes:**
   - Reduction in HTTP 5xx / 503 errors during unscheduled bursts
   - P95 checkout latency delta during spike onset
   - Net compute cost delta (pre-warm overhead vs. prevented SLA loss)
   - Oversold SKUs prevented across connected channels
4. **Exit Criterion:** **One published case study with verified before/after production numbers.** That single document unlocks hyperscaler co-selling, accelerators, and institutional seed conversations.

---

## 4. Ecosystem & Go-To-Market Strategy

Treat each ecosystem partner according to their actual role—do not pitch infrastructure buyers and integration channels the same way:

| Organization | Role in PulseGuard GTM | Entry Path & Strategy |
| :--- | :--- | :--- |
| **Google / GCP** | Cloud credits, co-selling channel, technical validation | **Google for Startups Cloud Program**, **Google for Startups Accelerator India (AI-first track)**, GCP Marketplace listing, Partner Advantage. Lead with a real Cloud Run case study. |
| **AWS / Azure** | Multi-cloud credits & co-sell once adapters exist | **AWS Activate**, AWS Marketplace, ISV Accelerate; **Microsoft for Startups Founders Hub**, Azure Marketplace. |
| **Amazon / Flipkart** | **Integration points & seller ecosystems** (not infra buyers—they run internal infrastructure) | Amazon Service Provider Network (SPN), Flipkart Seller API / partner ecosystem, **Flipkart Leap / Flipkart Ventures**. |
| **ONDC** | Open commerce network partner | ONDC Network Participant / Technology Service Provider (TSP) onboarding. |
| **Direct Paying Customers** | Mid-to-large D2C brands, multi-channel sellers, ticketing platforms, quick-commerce, edtech, fintech | Direct founder-led outbound + warm introductions from design partners. |

> [!NOTE]
> Verify current program eligibility criteria, equity terms, and credit allocations before submitting formal applications, as accelerator and cloud-credit terms change frequently.

---

## 5. Company Setup, Funding & Business Model

1. **Legal & Equity Hygiene:** Incorporate as a Private Limited entity, obtain **DPIIT Startup India** recognition, and execute a formal Founders' Agreement with standard vesting schedules.
2. **Non-Dilutive Runway:** Secure cloud credits across GCP/AWS/Azure, apply to incubators (IIT/IIM incubators, NASSCOM 10,000 Startups, state startup missions), and evaluate relevant MeitY grants.
3. **Fundraising Sequencing (Pre-Seed / Angels):**
   - *Before the case study:* you are pitching an idea and a simulator.
   - *After the case study:* you are pitching measured SLA & revenue protection. Raise after Pilot 1 publishes.
4. **Pricing & Packaging Model:**
   - **Free Tier:** Shadow Mode telemetry audit & counterfactual savings report.
   - **Growth Tier:** Per-protected-service monthly SaaS subscription (guarded proactive scaling + alerts).
   - **Enterprise Tier:** Multi-cloud + OMS/marketplace inventory guardrails, custom SLAs, and optional gain-share on verified prevented losses.

---

## 6. 90-Day Execution Milestones

| Weeks | Milestone | Definition of Done |
| :--- | :--- | :--- |
| **1–2** | Clean up repository; add real Gemini integration via Vertex AI; enable live Cloud Run patching behind a feature flag | A live Cloud Run service scales dynamically from a real telemetry signal. |
| **1–4** | Conduct 25 SRE/engineering interviews; collect 3–5 real production traffic traces | Cold-start lead-time hypothesis empirically validated or pivoted. |
| **3–6** | Build OTel / Cloud Monitoring ingestion + Shadow Mode report generator | Runs end-to-end against a real staging environment without an inline proxy. |
| **5–8** | Sign 2 design partners; submit Google for Startups & AWS Activate applications | Signed Letters of Intent (LOIs) from 2 pilot teams. |
| **8–12** | Complete pilot evaluation, publish first case study, complete incorporation | Verified before/after metrics published. |

---

## 7. Top Risks & Mitigations

1. **Insufficient Lead Time on Unscheduled Spikes:** Validated upfront in Weeks 1–4 using real traces and backed by the hard stop/pivot rule.
2. **Hyperscalers Shipping Native Predictive Cloud Run Scaling:** Defended by cross-cloud portability, human-readable Gemini incident/policy explanations, and tight coupling with multi-channel e-commerce inventory state.
3. **Production Trust Barrier:** Mitigated via risk-free **Shadow Mode** onboarding and non-negotiable deterministic bounds (`1–15` clamp, `0.85` confidence gate, `2000ms` circuit breaker, instant kill switch).
4. **Engineering-Heavy Team Bandwidth:** All three founders are engineers—recruit an e-commerce/SaaS GTM advisor early for warm D2C and OMS intros.
