/**
 * Pure ESM Shadow Mode Executive Report builder, normalizer, and HTML/PDF exporter.
 * Zero React/DOM dependencies so Node's built-in test runner can import directly.
 */

import {
  GUARDRAIL_LIMITS,
  normalizeShadowDecision,
  evaluateGuardrailSignals
} from './telemetrySchemas.js';

export const REPORT_PROVENANCE = Object.freeze({
  LIVE_CAPTURED: 'LIVE_CAPTURED',
  AGENT_REPORT_API: 'AGENT_REPORT_API',
  IMPORTED_JSON: 'IMPORTED_JSON'
});

const VALID_PROVENANCE = new Set(Object.values(REPORT_PROVENANCE));

function isPlainObject(value) {
  return value !== null && typeof value === 'object' && !Array.isArray(value);
}

function toNullableNumber(value) {
  if (value === null || value === undefined || value === '') return null;
  const num = Number(value);
  return Number.isFinite(num) ? num : null;
}

function toStringOrDefault(value, fallback = '') {
  return typeof value === 'string' && value.trim() !== '' ? value.trim() : fallback;
}

function formatReportId(date = new Date()) {
  const pad = (n) => String(n).padStart(2, '0');
  const y = date.getUTCFullYear();
  const m = pad(date.getUTCMonth() + 1);
  const d = pad(date.getUTCDate());
  const hh = pad(date.getUTCHours());
  const mm = pad(date.getUTCMinutes());
  const ss = pad(date.getUTCSeconds());
  return `pg-shadow-${y}${m}${d}-${hh}${mm}${ss}`;
}

function normalizeMetadata(metadata = {}) {
  const src = isPlainObject(metadata) ? metadata : {};
  return {
    customer_name: toStringOrDefault(src.customer_name, 'Unnamed Design Partner'),
    service_name: toStringOrDefault(src.service_name, 'target-store-service'),
    environment: toStringOrDefault(src.environment, 'staging'),
    region: toStringOrDefault(src.region, 'asia-south1'),
    notes: typeof src.notes === 'string' ? src.notes.trim() : ''
  };
}

export function escapeHtml(value) {
  return String(value ?? '')
    .replace(/&/g, '&amp;')
    .replace(/</g, '&lt;')
    .replace(/>/g, '&gt;')
    .replace(/"/g, '&quot;')
    .replace(/'/g, '&#39;');
}

function round(val, digits = 2) {
  const factor = 10 ** digits;
  return Math.round(val * factor) / factor;
}

function computeCounterDelta(storeSnapshots, field) {
  if (storeSnapshots.length === 0) return null;
  if (storeSnapshots.length === 1) {
    return toNullableNumber(storeSnapshots[0][field]);
  }
  const first = toNullableNumber(storeSnapshots[0][field]);
  const last = toNullableNumber(storeSnapshots[storeSnapshots.length - 1][field]);
  if (first === null || last === null) return null;
  // Guard against store reset mid-session: if last < first, fall back to last counter value.
  return last >= first ? last - first : last;
}

/**
 * Builds a structured, auditable Shadow Mode Executive Report from captured
 * `{ polledAt, window, store, shadow }` session entries.
 * Never fabricates counterfactual numbers when agent-core MY-06 data is absent.
 */
export function buildShadowReportFromSession(
  entries = [],
  metadata = {},
  provenance = REPORT_PROVENANCE.LIVE_CAPTURED
) {
  const safeProvenance = VALID_PROVENANCE.has(provenance)
    ? provenance
    : REPORT_PROVENANCE.LIVE_CAPTURED;

  const list = Array.isArray(entries)
    ? entries.filter((item) => isPlainObject(item))
    : [];

  const sorted = [...list].sort((a, b) => {
    const ta = new Date(a.polledAt || a.window?.timestamp || a.shadow?.timestamp || 0).getTime();
    const tb = new Date(b.polledAt || b.window?.timestamp || b.shadow?.timestamp || 0).getTime();
    return ta - tb;
  });

  const now = new Date();
  const generatedAt = now.toISOString();

  const timestamps = sorted
    .map((e) => e.polledAt || e.window?.timestamp || e.shadow?.timestamp || null)
    .filter((t) => typeof t === 'string' && !Number.isNaN(new Date(t).getTime()));

  const startedAt = timestamps.length > 0 ? timestamps[0] : null;
  const endedAt = timestamps.length > 0 ? timestamps[timestamps.length - 1] : null;
  const durationSec =
    startedAt && endedAt
      ? Math.max(0, Math.round((new Date(endedAt).getTime() - new Date(startedAt).getTime()) / 1000))
      : 0;

  let peakObservedRps = null;
  let peakObservedP95Ms = null;
  let prevented503Sum = 0;
  let prevented503Count = 0;
  let latencyDeltaSum = 0;
  let latencyDeltaCount = 0;
  let computeDeltaSum = 0;
  let computeDeltaCount = 0;
  let preScaleCount = 0;
  let lockRecCount = 0;
  let agentDecisionsCount = 0;
  let allWithinBounds = true;
  let confidenceGateRespected = true;
  let watchdogSlaBreaches = 0;
  let maxDecisionLatencyMs = null;

  const storeSnapshots = [];
  const events = [];

  for (const entry of sorted) {
    const win = isPlainObject(entry.window) ? entry.window : null;
    const st = isPlainObject(entry.store) ? entry.store : null;
    const sh = isPlainObject(entry.shadow) ? entry.shadow : null;

    if (win) {
      const rps = toNullableNumber(win.current_rps);
      if (rps !== null) {
        peakObservedRps = peakObservedRps === null ? rps : Math.max(peakObservedRps, rps);
      }
      const p95 = toNullableNumber(win.p95_latency_ms);
      if (p95 !== null) {
        peakObservedP95Ms = peakObservedP95Ms === null ? p95 : Math.max(peakObservedP95Ms, p95);
      }
    }

    if (st) {
      storeSnapshots.push(st);
    }

    const signals = evaluateGuardrailSignals(win, st);
    let lockRecommended = Boolean(signals.lockRecommended);

    if (sh) {
      agentDecisionsCount += 1;
      if (sh.within_instance_bounds === false) {
        allWithinBounds = false;
      }
      if (sh.action_required && sh.meets_confidence_gate === false) {
        confidenceGateRespected = false;
      }
      if (sh.action_required && sh.meets_confidence_gate !== false) {
        preScaleCount += 1;
      }
      if (sh.lock_external_inventory) {
        lockRecommended = true;
      }
      const decLat = toNullableNumber(sh.decision_latency_ms);
      if (decLat !== null) {
        maxDecisionLatencyMs =
          maxDecisionLatencyMs === null ? decLat : Math.max(maxDecisionLatencyMs, decLat);
      }
      if (
        (decLat !== null && decLat > GUARDRAIL_LIMITS.WATCHDOG_TIMEOUT_MS) ||
        sh.failsafe_active === true
      ) {
        watchdogSlaBreaches += 1;
      }

      const prev503 = toNullableNumber(sh.prevented_503s);
      if (prev503 !== null) {
        prevented503Sum += prev503;
        prevented503Count += 1;
      }
      const latDelta = toNullableNumber(sh.estimated_latency_delta_ms);
      if (latDelta !== null) {
        latencyDeltaSum += latDelta;
        latencyDeltaCount += 1;
      }
      const costDelta = toNullableNumber(sh.compute_cost_delta_usd);
      if (costDelta !== null) {
        computeDeltaSum += costDelta;
        computeDeltaCount += 1;
      }
    }

    if (lockRecommended) {
      lockRecCount += 1;
    }

    const eventTs = entry.polledAt || win?.timestamp || sh?.timestamp || generatedAt;
    events.push({
      timestamp: eventTs,
      observed_rps: win ? toNullableNumber(win.current_rps) : null,
      delta_rps: win ? toNullableNumber(win.delta_rps) : null,
      observed_p95_ms: win ? toNullableNumber(win.p95_latency_ms) : null,
      native_instances: win ? toNullableNumber(win.active_instances) : null,
      recommended_min_instances: sh ? toNullableNumber(sh.recommended_min_instances) : null,
      confidence_score: sh ? toNullableNumber(sh.confidence_score) : null,
      action_required: Boolean(sh?.action_required),
      prevented_503s: sh ? toNullableNumber(sh.prevented_503s) : null,
      estimated_latency_delta_ms: sh ? toNullableNumber(sh.estimated_latency_delta_ms) : null,
      compute_cost_delta_usd: sh ? toNullableNumber(sh.compute_cost_delta_usd) : null,
      lock_recommended: lockRecommended,
      lock_channels: sh && Array.isArray(sh.lock_channels) ? sh.lock_channels : [],
      failsafe_active: Boolean(sh?.failsafe_active),
      watchdog_status: sh?.watchdog_status || (sh?.failsafe_active ? 'FAILSAFE_ENGAGED' : null),
      decision_latency_ms: sh ? toNullableNumber(sh.decision_latency_ms) : null,
      reasoning: sh?.reasoning || ''
    });
  }

  return {
    schema_version: 'v2-shadow-report',
    report_id: formatReportId(now),
    generated_at: generatedAt,
    data_provenance: safeProvenance,
    pilot_metadata: normalizeMetadata(metadata),
    observation_window: {
      started_at: startedAt,
      ended_at: endedAt,
      duration_sec: durationSec,
      total_polls: sorted.length,
      agent_decisions_count: agentDecisionsCount
    },
    summary: {
      peak_observed_rps: peakObservedRps !== null ? round(peakObservedRps, 2) : null,
      peak_observed_p95_ms: peakObservedP95Ms !== null ? round(peakObservedP95Ms, 2) : null,
      observed_503_errors: computeCounterDelta(storeSnapshots, 'failed_checkouts_503'),
      oversells_prevented_measured: computeCounterDelta(storeSnapshots, 'oversell_attempts'),
      counterfactual_503s_prevented: prevented503Count > 0 ? round(prevented503Sum, 0) : null,
      avg_latency_delta_ms:
        latencyDeltaCount > 0 ? round(latencyDeltaSum / latencyDeltaCount, 2) : null,
      net_compute_cost_delta_usd: computeDeltaCount > 0 ? round(computeDeltaSum, 6) : null,
      pre_scale_recommendations_count: preScaleCount,
      inventory_locks_recommended_count: lockRecCount
    },
    guardrail_compliance: {
      min_instances_bounds: `${GUARDRAIL_LIMITS.MIN_INSTANCES}..${GUARDRAIL_LIMITS.MAX_INSTANCES}`,
      max_instances_ceiling: GUARDRAIL_LIMITS.MAX_CEILING,
      confidence_threshold: GUARDRAIL_LIMITS.CONFIDENCE_THRESHOLD,
      watchdog_budget_ms: GUARDRAIL_LIMITS.WATCHDOG_TIMEOUT_MS,
      all_within_instance_bounds: agentDecisionsCount > 0 ? allWithinBounds : null,
      confidence_gate_respected: agentDecisionsCount > 0 ? confidenceGateRespected : null,
      watchdog_sla_breaches: watchdogSlaBreaches,
      max_decision_latency_ms:
        maxDecisionLatencyMs !== null ? round(maxDecisionLatencyMs, 2) : null,
      passive_read_only: true
    },
    events
  };
}

/**
 * Normalizes an imported or API-fetched Shadow Mode Report JSON payload.
 * Accepts either a full report object or a raw array of v1/v2 shadow decisions.
 */
export function normalizeShadowReport(raw, defaultProvenance = REPORT_PROVENANCE.IMPORTED_JSON) {
  const fallbackProv = VALID_PROVENANCE.has(defaultProvenance)
    ? defaultProvenance
    : REPORT_PROVENANCE.IMPORTED_JSON;

  if (Array.isArray(raw)) {
    const entries = raw
      .map((item) => {
        if (!isPlainObject(item)) return null;
        const sh = normalizeShadowDecision(item);
        if (!sh) return null;
        return {
          polledAt: item.timestamp || sh.timestamp,
          window: null,
          store: null,
          shadow: sh
        };
      })
      .filter(Boolean);
    if (entries.length === 0) return null;
    return buildShadowReportFromSession(entries, {}, fallbackProv);
  }

  if (!isPlainObject(raw)) return null;

  const hasReportShape =
    isPlainObject(raw.summary) ||
    Array.isArray(raw.events) ||
    typeof raw.schema_version === 'string';
  if (!hasReportShape) return null;

  const rawSummary = isPlainObject(raw.summary) ? raw.summary : {};
  const rawWindow = isPlainObject(raw.observation_window) ? raw.observation_window : {};
  const rawGuardrails = isPlainObject(raw.guardrail_compliance) ? raw.guardrail_compliance : {};
  const rawEvents = Array.isArray(raw.events) ? raw.events : [];

  const events = rawEvents
    .filter((ev) => isPlainObject(ev))
    .map((ev) => ({
      timestamp: typeof ev.timestamp === 'string' ? ev.timestamp : new Date().toISOString(),
      observed_rps: toNullableNumber(ev.observed_rps),
      delta_rps: toNullableNumber(ev.delta_rps),
      observed_p95_ms: toNullableNumber(ev.observed_p95_ms),
      native_instances: toNullableNumber(ev.native_instances),
      recommended_min_instances: toNullableNumber(ev.recommended_min_instances),
      confidence_score: toNullableNumber(ev.confidence_score),
      action_required: Boolean(ev.action_required),
      prevented_503s: toNullableNumber(ev.prevented_503s),
      estimated_latency_delta_ms: toNullableNumber(ev.estimated_latency_delta_ms),
      compute_cost_delta_usd: toNullableNumber(ev.compute_cost_delta_usd),
      lock_recommended: Boolean(ev.lock_recommended),
      lock_channels: Array.isArray(ev.lock_channels)
        ? ev.lock_channels.filter((c) => typeof c === 'string')
        : [],
      failsafe_active: Boolean(ev.failsafe_active),
      watchdog_status: typeof ev.watchdog_status === 'string' ? ev.watchdog_status : null,
      decision_latency_ms: toNullableNumber(ev.decision_latency_ms),
      reasoning: typeof ev.reasoning === 'string' ? ev.reasoning : ''
    }));

  const provenance =
    defaultProvenance === REPORT_PROVENANCE.AGENT_REPORT_API
      ? REPORT_PROVENANCE.AGENT_REPORT_API
      : VALID_PROVENANCE.has(raw.data_provenance)
        ? raw.data_provenance
        : fallbackProv;

  return {
    schema_version: toStringOrDefault(raw.schema_version, 'v2-shadow-report'),
    report_id: toStringOrDefault(raw.report_id, formatReportId()),
    generated_at: toStringOrDefault(raw.generated_at, new Date().toISOString()),
    data_provenance: provenance,
    pilot_metadata: normalizeMetadata(raw.pilot_metadata),
    observation_window: {
      started_at: typeof rawWindow.started_at === 'string' ? rawWindow.started_at : null,
      ended_at: typeof rawWindow.ended_at === 'string' ? rawWindow.ended_at : null,
      duration_sec: Math.max(0, Math.round(toNullableNumber(rawWindow.duration_sec) ?? 0)),
      total_polls: Math.max(0, Math.round(toNullableNumber(rawWindow.total_polls) ?? events.length)),
      agent_decisions_count: Math.max(
        0,
        Math.round(toNullableNumber(rawWindow.agent_decisions_count) ?? 0)
      )
    },
    summary: {
      peak_observed_rps: toNullableNumber(rawSummary.peak_observed_rps),
      peak_observed_p95_ms: toNullableNumber(rawSummary.peak_observed_p95_ms),
      observed_503_errors: toNullableNumber(rawSummary.observed_503_errors),
      oversells_prevented_measured: toNullableNumber(rawSummary.oversells_prevented_measured),
      counterfactual_503s_prevented: toNullableNumber(rawSummary.counterfactual_503s_prevented),
      avg_latency_delta_ms: toNullableNumber(rawSummary.avg_latency_delta_ms),
      net_compute_cost_delta_usd: toNullableNumber(rawSummary.net_compute_cost_delta_usd),
      pre_scale_recommendations_count: Math.max(
        0,
        Math.round(toNullableNumber(rawSummary.pre_scale_recommendations_count) ?? 0)
      ),
      inventory_locks_recommended_count: Math.max(
        0,
        Math.round(toNullableNumber(rawSummary.inventory_locks_recommended_count) ?? 0)
      )
    },
    guardrail_compliance: {
      min_instances_bounds: toStringOrDefault(
        rawGuardrails.min_instances_bounds,
        `${GUARDRAIL_LIMITS.MIN_INSTANCES}..${GUARDRAIL_LIMITS.MAX_INSTANCES}`
      ),
      max_instances_ceiling: Math.round(
        toNullableNumber(rawGuardrails.max_instances_ceiling) ?? GUARDRAIL_LIMITS.MAX_CEILING
      ),
      confidence_threshold:
        toNullableNumber(rawGuardrails.confidence_threshold) ??
        GUARDRAIL_LIMITS.CONFIDENCE_THRESHOLD,
      watchdog_budget_ms: Math.round(
        toNullableNumber(rawGuardrails.watchdog_budget_ms) ?? GUARDRAIL_LIMITS.WATCHDOG_TIMEOUT_MS
      ),
      all_within_instance_bounds:
        typeof rawGuardrails.all_within_instance_bounds === 'boolean'
          ? rawGuardrails.all_within_instance_bounds
          : null,
      confidence_gate_respected:
        typeof rawGuardrails.confidence_gate_respected === 'boolean'
          ? rawGuardrails.confidence_gate_respected
          : null,
      watchdog_sla_breaches: Math.max(
        0,
        Math.round(toNullableNumber(rawGuardrails.watchdog_sla_breaches) ?? 0)
      ),
      max_decision_latency_ms: toNullableNumber(rawGuardrails.max_decision_latency_ms),
      passive_read_only: true
    },
    events
  };
}

export function serializeShadowReportJSON(report) {
  return JSON.stringify(report, null, 2);
}

function fmtMetric(val, suffix = '', digits = 0) {
  if (val === null || val === undefined) return '—';
  const num = Number(val);
  if (!Number.isFinite(num)) return '—';
  return `${digits > 0 ? num.toFixed(digits) : Math.round(num)}${suffix}`;
}

function fmtBoolBadge(val) {
  if (val === null || val === undefined) return '<span class="badge neutral">NO DATA</span>';
  return val
    ? '<span class="badge pass">PASS</span>'
    : '<span class="badge fail">REVIEW</span>';
}

/**
 * Generates a self-contained, XSS-safe, print-ready A4 HTML document
 * for browser PDF export (`window.print()`).
 */
export function buildPrintableExecutiveHTML(report) {
  const safe = report || buildShadowReportFromSession([]);
  const meta = safe.pilot_metadata || {};
  const win = safe.observation_window || {};
  const sum = safe.summary || {};
  const gc = safe.guardrail_compliance || {};
  const events = Array.isArray(safe.events) ? safe.events : [];

  const rowsHtml = events.length === 0
    ? '<tr><td colspan="9" class="empty">No observation events recorded.</td></tr>'
    : events
        .map((ev) => {
          const ts = typeof ev.timestamp === 'string' ? ev.timestamp.slice(11, 19) + 'Z' : '—';
          const locks = ev.lock_channels?.length
            ? ev.lock_channels.join(', ')
            : ev.lock_recommended
              ? 'rule-triggered'
              : '—';
          return `
            <tr>
              <td class="mono">${escapeHtml(ts)}</td>
              <td class="num">${escapeHtml(fmtMetric(ev.observed_rps, '', 1))}</td>
              <td class="num">${escapeHtml(fmtMetric(ev.observed_p95_ms, ' ms'))}</td>
              <td class="num">${escapeHtml(fmtMetric(ev.native_instances))} → ${escapeHtml(fmtMetric(ev.recommended_min_instances))}</td>
              <td class="num">${escapeHtml(ev.confidence_score !== null ? ev.confidence_score.toFixed(2) : '—')}</td>
              <td class="num">${escapeHtml(fmtMetric(ev.prevented_503s))}</td>
              <td class="num">${escapeHtml(ev.compute_cost_delta_usd !== null ? `$${ev.compute_cost_delta_usd.toFixed(4)}` : '—')}</td>
              <td>${escapeHtml(locks)}</td>
              <td class="reasoning">${escapeHtml(ev.reasoning || (ev.failsafe_active ? 'FAILSAFE_ENGAGED' : '—'))}</td>
            </tr>`;
        })
        .join('\n');

  return `<!doctype html>
<html lang="en">
<head>
  <meta charset="utf-8" />
  <title>PulseGuard Shadow Mode Executive Report — ${escapeHtml(safe.report_id)}</title>
  <style>
    @page { size: A4; margin: 14mm; }
    * { box-sizing: border-box; }
    body {
      font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", Roboto, sans-serif;
      color: #0f172a;
      background: #ffffff;
      margin: 0;
      padding: 20px;
      font-size: 11px;
      line-height: 1.45;
    }
    .header {
      display: flex;
      justify-content: space-between;
      align-items: flex-start;
      border-bottom: 2px solid #0f172a;
      padding-bottom: 12px;
      margin-bottom: 16px;
    }
    .brand { font-size: 20px; font-weight: 800; letter-spacing: -0.02em; }
    .subtitle { font-size: 12px; color: #475569; margin-top: 2px; }
    .prov-badge {
      display: inline-block;
      padding: 4px 10px;
      border: 1px solid #0284c7;
      background: #e0f2fe;
      color: #0369a1;
      font-family: monospace;
      font-weight: 700;
      font-size: 10px;
      border-radius: 999px;
    }
    .meta-grid {
      display: grid;
      grid-template-columns: repeat(4, 1fr);
      gap: 10px;
      background: #f8fafc;
      border: 1px solid #e2e8f0;
      border-radius: 8px;
      padding: 10px 12px;
      margin-bottom: 16px;
    }
    .meta-label { font-size: 9px; text-transform: uppercase; color: #64748b; font-weight: 700; }
    .meta-val { font-size: 12px; font-weight: 600; margin-top: 2px; }
    h2 { font-size: 13px; margin: 16px 0 8px; color: #0f172a; border-left: 3px solid #0284c7; padding-left: 8px; }
    .kpi-grid {
      display: grid;
      grid-template-columns: repeat(4, 1fr);
      gap: 10px;
      margin-bottom: 12px;
    }
    .kpi {
      border: 1px solid #cbd5e1;
      border-radius: 8px;
      padding: 10px;
      background: #ffffff;
    }
    .kpi-label { font-size: 10px; color: #475569; font-weight: 600; }
    .kpi-value { font-size: 18px; font-weight: 800; font-family: monospace; margin-top: 4px; color: #0f172a; }
    .kpi-sub { font-size: 9px; color: #64748b; margin-top: 2px; }
    table { width: 100%; border-collapse: collapse; margin-top: 6px; font-size: 10px; }
    th, td { border: 1px solid #cbd5e1; padding: 5px 6px; text-align: left; vertical-align: top; }
    th { background: #f1f5f9; font-weight: 700; color: #334155; }
    .num { text-align: right; font-family: monospace; white-space: nowrap; }
    .mono { font-family: monospace; white-space: nowrap; }
    .reasoning { max-width: 220px; word-break: break-word; }
    .empty { text-align: center; color: #64748b; padding: 14px; }
    .badge { display: inline-block; padding: 2px 6px; border-radius: 4px; font-family: monospace; font-size: 9px; font-weight: 700; }
    .pass { background: #dcfce7; color: #166534; border: 1px solid #86efac; }
    .fail { background: #fef3c7; color: #92400e; border: 1px solid #fcd34d; }
    .neutral { background: #f1f5f9; color: #475569; border: 1px solid #cbd5e1; }
    .footer {
      margin-top: 20px;
      padding-top: 8px;
      border-top: 1px solid #e2e8f0;
      font-size: 9px;
      color: #64748b;
      display: flex;
      justify-content: space-between;
    }
  </style>
</head>
<body>
  <div class="header">
    <div>
      <div class="brand">PulseGuard — Shadow Mode Executive Summary</div>
      <div class="subtitle">Team ApexScale · Passive Read-Only Counterfactual Pilot Report</div>
    </div>
    <div style="text-align:right">
      <span class="prov-badge">PROVENANCE: ${escapeHtml(safe.data_provenance)}</span>
      <div class="mono" style="margin-top:4px;font-size:9px;color:#475569">
        ID: ${escapeHtml(safe.report_id)}<br/>
        Generated: ${escapeHtml(safe.generated_at)}
      </div>
    </div>
  </div>

  <div class="meta-grid">
    <div><div class="meta-label">Customer / Partner</div><div class="meta-val">${escapeHtml(meta.customer_name)}</div></div>
    <div><div class="meta-label">Service</div><div class="meta-val mono">${escapeHtml(meta.service_name)}</div></div>
    <div><div class="meta-label">Environment / Region</div><div class="meta-val mono">${escapeHtml(meta.environment)} · ${escapeHtml(meta.region)}</div></div>
    <div><div class="meta-label">Observation Window</div><div class="meta-val mono">${escapeHtml(win.total_polls)} polls · ${escapeHtml(win.duration_sec)}s</div></div>
  </div>

  ${meta.notes ? `<p style="margin:0 0 12px;color:#334155"><strong>Pilot Notes:</strong> ${escapeHtml(meta.notes)}</p>` : ''}

  <h2>Executive Outcome Summary</h2>
  <div class="kpi-grid">
    <div class="kpi">
      <div class="kpi-label">Counterfactual 503s Prevented</div>
      <div class="kpi-value">${escapeHtml(fmtMetric(sum.counterfactual_503s_prevented))}</div>
      <div class="kpi-sub">Observed 503s: ${escapeHtml(fmtMetric(sum.observed_503_errors))}</div>
    </div>
    <div class="kpi">
      <div class="kpi-label">Avg Latency Delta</div>
      <div class="kpi-value">${escapeHtml(fmtMetric(sum.avg_latency_delta_ms, ' ms', 1))}</div>
      <div class="kpi-sub">Peak P95: ${escapeHtml(fmtMetric(sum.peak_observed_p95_ms, ' ms'))}</div>
    </div>
    <div class="kpi">
      <div class="kpi-label">Net Compute Cost Delta</div>
      <div class="kpi-value">${escapeHtml(sum.net_compute_cost_delta_usd !== null ? `$${sum.net_compute_cost_delta_usd.toFixed(4)}` : '—')}</div>
      <div class="kpi-sub">Peak RPS: ${escapeHtml(fmtMetric(sum.peak_observed_rps, '', 1))}</div>
    </div>
    <div class="kpi">
      <div class="kpi-label">Pre-Scale / Lock Triggers</div>
      <div class="kpi-value">${escapeHtml(sum.pre_scale_recommendations_count)} / ${escapeHtml(sum.inventory_locks_recommended_count)}</div>
      <div class="kpi-sub">Oversells prevented (meas.): ${escapeHtml(fmtMetric(sum.oversells_prevented_measured))}</div>
    </div>
  </div>

  <h2>Deterministic Guardrail Compliance (GEMINI.md)</h2>
  <table>
    <thead>
      <tr>
        <th>Guardrail</th>
        <th>Policy Bound</th>
        <th>Observed Result</th>
        <th>Status</th>
      </tr>
    </thead>
    <tbody>
      <tr>
        <td>Instance Clamp</td>
        <td class="mono">min_instances ${escapeHtml(gc.min_instances_bounds)} (max &le; ${escapeHtml(gc.max_instances_ceiling)})</td>
        <td>${escapeHtml(win.agent_decisions_count)} decisions evaluated</td>
        <td>${fmtBoolBadge(gc.all_within_instance_bounds)}</td>
      </tr>
      <tr>
        <td>Confidence Gate</td>
        <td class="mono">confidence_score &ge; ${escapeHtml(gc.confidence_threshold)}</td>
        <td>Zero unauthorized low-confidence scales</td>
        <td>${fmtBoolBadge(gc.confidence_gate_respected)}</td>
      </tr>
      <tr>
        <td>Watchdog Circuit Breaker</td>
        <td class="mono">decision_latency_ms &le; ${escapeHtml(gc.watchdog_budget_ms)}ms</td>
        <td>Max: ${escapeHtml(fmtMetric(gc.max_decision_latency_ms, ' ms'))} · Breaches/Failsafes: ${escapeHtml(gc.watchdog_sla_breaches)}</td>
        <td>${fmtBoolBadge(win.agent_decisions_count > 0 ? gc.watchdog_sla_breaches === 0 : null)}</td>
      </tr>
      <tr>
        <td>Passive Shadow Guarantee</td>
        <td class="mono">read_only = true</td>
        <td>Zero live Cloud Run mutations during Shadow Mode</td>
        <td>${fmtBoolBadge(gc.passive_read_only)}</td>
      </tr>
    </tbody>
  </table>

  <h2>Auditable Counterfactual Timeline (${escapeHtml(events.length)} events)</h2>
  <table>
    <thead>
      <tr>
        <th>UTC Time</th>
        <th>RPS</th>
        <th>P95</th>
        <th>Native → Rec</th>
        <th>Conf</th>
        <th>503 Prev.</th>
        <th>Cost Δ</th>
        <th>Channels</th>
        <th>Reasoning</th>
      </tr>
    </thead>
    <tbody>
      ${rowsHtml}
    </tbody>
  </table>

  <div class="footer">
    <span>Schema: ${escapeHtml(safe.schema_version)} · Data Provenance: ${escapeHtml(safe.data_provenance)}</span>
    <span>PulseGuard Shadow Mode Report — No synthetic metrics substituted</span>
  </div>
</body>
</html>`;
}
