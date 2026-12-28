import test from 'node:test';
import assert from 'node:assert/strict';

import {
  REPORT_PROVENANCE,
  escapeHtml,
  buildShadowReportFromSession,
  normalizeShadowReport,
  serializeShadowReportJSON,
  buildPrintableExecutiveHTML
} from '../contracts/shadowReport.js';
import { fetchShadowReport } from '../services/telemetryClient.js';

test('escapeHtml neutralizes HTML and script injection characters', () => {
  const dirty = `<script>alert("x" & 'y')</script>`;
  assert.equal(
    escapeHtml(dirty),
    '&lt;script&gt;alert(&quot;x&quot; &amp; &#39;y&#39;)&lt;/script&gt;'
  );
});

test('buildShadowReportFromSession handles empty session and live-only session with zero fabricated counterfactuals', () => {
  const empty = buildShadowReportFromSession([]);
  assert.equal(empty.schema_version, 'v2-shadow-report');
  assert.equal(empty.data_provenance, REPORT_PROVENANCE.LIVE_CAPTURED);
  assert.equal(empty.observation_window.total_polls, 0);
  assert.equal(empty.summary.counterfactual_503s_prevented, null);
  assert.equal(empty.summary.avg_latency_delta_ms, null);
  assert.equal(empty.summary.net_compute_cost_delta_usd, null);
  assert.equal(empty.guardrail_compliance.all_within_instance_bounds, null);
  assert.equal(empty.guardrail_compliance.confidence_gate_respected, null);

  const liveOnly = buildShadowReportFromSession(
    [
      {
        polledAt: '2026-12-28T06:00:00Z',
        window: {
          timestamp: '2026-12-28T06:00:00Z',
          current_rps: 20,
          delta_rps: 5,
          p95_latency_ms: 190,
          error_rate_5xx: 0.0,
          active_instances: 2,
          marketplace_webhook_lag_ms: 120
        },
        store: {
          available_stock: 400,
          failed_checkouts_503: 1,
          oversell_attempts: 0
        },
        shadow: null
      },
      {
        polledAt: '2026-12-28T06:00:10Z',
        window: {
          timestamp: '2026-12-28T06:00:10Z',
          current_rps: 140,
          delta_rps: 45,
          p95_latency_ms: 620,
          error_rate_5xx: 0.04,
          active_instances: 2,
          marketplace_webhook_lag_ms: 700
        },
        store: {
          available_stock: 40,
          failed_checkouts_503: 11,
          oversell_attempts: 2
        },
        shadow: null
      }
    ],
    { customer_name: 'Pilot A', service_name: 'checkout-api' }
  );

  assert.equal(liveOnly.pilot_metadata.customer_name, 'Pilot A');
  assert.equal(liveOnly.observation_window.duration_sec, 10);
  assert.equal(liveOnly.summary.peak_observed_rps, 140);
  assert.equal(liveOnly.summary.peak_observed_p95_ms, 620);
  assert.equal(liveOnly.summary.observed_503_errors, 10);
  assert.equal(liveOnly.summary.oversells_prevented_measured, 2);
  assert.equal(liveOnly.summary.counterfactual_503s_prevented, null);
  assert.equal(liveOnly.summary.avg_latency_delta_ms, null);
  assert.equal(liveOnly.summary.inventory_locks_recommended_count, 1);
});

test('buildShadowReportFromSession aggregates v2 counterfactuals and tracks guardrail violations', () => {
  const report = buildShadowReportFromSession([
    {
      polledAt: '2026-12-28T06:01:00Z',
      window: {
        timestamp: '2026-12-28T06:01:00Z',
        current_rps: 150,
        delta_rps: 50,
        p95_latency_ms: 700,
        error_rate_5xx: 0.05,
        active_instances: 2,
        marketplace_webhook_lag_ms: 600
      },
      store: { available_stock: 80, failed_checkouts_503: 5, oversell_attempts: 1 },
      shadow: {
        recommended_min_instances: 8,
        confidence_score: 0.92,
        action_required: true,
        within_instance_bounds: true,
        meets_confidence_gate: true,
        lock_external_inventory: true,
        lock_channels: ['amazon', 'flipkart'],
        decision_latency_ms: 480,
        failsafe_active: false,
        prevented_503s: 30,
        estimated_latency_delta_ms: -420,
        compute_cost_delta_usd: 0.0025,
        reasoning: 'Proactive pre-warm recommended'
      }
    },
    {
      polledAt: '2026-12-28T06:01:15Z',
      window: {
        timestamp: '2026-12-28T06:01:15Z',
        current_rps: 190,
        delta_rps: 40,
        p95_latency_ms: 850,
        error_rate_5xx: 0.07,
        active_instances: 2,
        marketplace_webhook_lag_ms: 400
      },
      store: { available_stock: 60, failed_checkouts_503: 15, oversell_attempts: 2 },
      shadow: {
        recommended_min_instances: 18,
        confidence_score: 0.80,
        action_required: true,
        within_instance_bounds: false,
        meets_confidence_gate: false,
        lock_external_inventory: false,
        lock_channels: [],
        decision_latency_ms: 2300,
        failsafe_active: true,
        prevented_503s: 12,
        estimated_latency_delta_ms: -580,
        compute_cost_delta_usd: 0.0035,
        reasoning: 'Watchdog exceeded 2000ms SLA'
      }
    }
  ]);

  assert.equal(report.observation_window.agent_decisions_count, 2);
  assert.equal(report.summary.counterfactual_503s_prevented, 42);
  assert.equal(report.summary.avg_latency_delta_ms, -500);
  assert.equal(report.summary.net_compute_cost_delta_usd, 0.006);
  assert.equal(report.summary.pre_scale_recommendations_count, 1);
  assert.equal(report.summary.inventory_locks_recommended_count, 2);
  assert.equal(report.guardrail_compliance.all_within_instance_bounds, false);
  assert.equal(report.guardrail_compliance.confidence_gate_respected, false);
  assert.equal(report.guardrail_compliance.watchdog_sla_breaches, 1);
  assert.equal(report.guardrail_compliance.max_decision_latency_ms, 2300);
});

test('normalizeShadowReport handles JSON round-trip, raw decision arrays, and invalid inputs', () => {
  assert.equal(normalizeShadowReport(null), null);
  assert.equal(normalizeShadowReport('bad'), null);
  assert.equal(normalizeShadowReport({ unrelated: true }), null);

  const original = buildShadowReportFromSession(
    [
      {
        polledAt: '2026-12-28T06:02:00Z',
        window: { current_rps: 90, delta_rps: 30, p95_latency_ms: 350, error_rate_5xx: 0.01, active_instances: 2, marketplace_webhook_lag_ms: 100 },
        store: null,
        shadow: null
      }
    ],
    { customer_name: 'RoundTrip Inc' }
  );
  const serialized = serializeShadowReportJSON(original);
  const roundTripped = normalizeShadowReport(JSON.parse(serialized), REPORT_PROVENANCE.IMPORTED_JSON);
  assert.equal(roundTripped.pilot_metadata.customer_name, 'RoundTrip Inc');
  assert.equal(roundTripped.data_provenance, REPORT_PROVENANCE.LIVE_CAPTURED);
  assert.equal(roundTripped.events.length, 1);

  const fromArray = normalizeShadowReport([
    {
      schema_version: 'v2',
      timestamp: '2026-12-28T06:03:00Z',
      decision: {
        surge_detected: true,
        confidence_score: 0.91,
        recommended_min_instances: 6,
        lock_external_inventory: true,
        lock_channels: ['amazon'],
        action_required: true,
        reasoning: 'Array import test'
      },
      counterfactual: {
        prevented_503s: 19,
        estimated_latency_delta_ms: -250,
        compute_cost_delta_usd: 0.0012
      }
    }
  ]);
  assert.equal(fromArray.data_provenance, REPORT_PROVENANCE.IMPORTED_JSON);
  assert.equal(fromArray.summary.counterfactual_503s_prevented, 19);
  assert.equal(fromArray.events[0].reasoning, 'Array import test');
});

test('buildPrintableExecutiveHTML escapes XSS and includes executive metadata, KPIs, and compliance checks', () => {
  const report = buildShadowReportFromSession(
    [
      {
        polledAt: '2026-12-28T06:04:00Z',
        window: { current_rps: 110, delta_rps: 40, p95_latency_ms: 480, error_rate_5xx: 0.02, active_instances: 3, marketplace_webhook_lag_ms: 200 },
        store: null,
        shadow: {
          recommended_min_instances: 7,
          confidence_score: 0.95,
          action_required: true,
          within_instance_bounds: true,
          meets_confidence_gate: true,
          prevented_503s: 28,
          estimated_latency_delta_ms: -310,
          compute_cost_delta_usd: 0.002,
          reasoning: '<script>alert("xss")</script> safe text'
        }
      }
    ],
    { customer_name: '<b>Acme & Co</b>', service_name: 'store-prod', environment: 'prod', region: 'asia-south1' }
  );

  const html = buildPrintableExecutiveHTML(report);
  assert.ok(html.includes('PulseGuard — Shadow Mode Executive Summary'));
  assert.ok(html.includes('PROVENANCE: LIVE_CAPTURED'));
  assert.ok(html.includes('&lt;b&gt;Acme &amp; Co&lt;/b&gt;'));
  assert.ok(!html.includes('<script>alert("xss")</script>'));
  assert.ok(html.includes('&lt;script&gt;alert(&quot;xss&quot;)&lt;/script&gt; safe text'));
  assert.ok(html.includes('Deterministic Guardrail Compliance'));
  assert.ok(html.includes('28'));
});

test('fetchShadowReport handles unconfigured, connected, offline, and invalid responses', async () => {
  const uncfg = await fetchShadowReport('');
  assert.equal(uncfg.status, 'unconfigured');
  assert.equal(uncfg.data, null);

  const okRes = await fetchShadowReport('http://agent.local', async () => ({
    ok: true,
    status: 200,
    json: async () => ({
      schema_version: 'v2-shadow-report',
      report_id: 'pg-shadow-test',
      summary: { counterfactual_503s_prevented: 55 },
      events: [{ timestamp: '2026-12-28T06:00:00Z', prevented_503s: 55, reasoning: 'Saved peak' }]
    })
  }));
  assert.equal(okRes.status, 'connected');
  assert.equal(okRes.data.data_provenance, REPORT_PROVENANCE.AGENT_REPORT_API);
  assert.equal(okRes.data.summary.counterfactual_503s_prevented, 55);

  const offlineRes = await fetchShadowReport('http://agent.local', async () => ({
    ok: false,
    status: 404,
    json: async () => ({})
  }));
  assert.equal(offlineRes.status, 'offline');
  assert.match(offlineRes.error, /HTTP 404/);

  const badSchemaRes = await fetchShadowReport('http://agent.local', async () => ({
    ok: true,
    status: 200,
    json: async () => ({ nope: true })
  }));
  assert.equal(badSchemaRes.status, 'invalid_payload');
  assert.equal(badSchemaRes.data, null);
});
