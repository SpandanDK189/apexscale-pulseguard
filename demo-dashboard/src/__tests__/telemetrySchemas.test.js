import test from 'node:test';
import assert from 'node:assert/strict';

import {
  DASHBOARD_MODES,
  isValidDashboardMode,
  normalizeTelemetryWindow,
  normalizeStoreStatus,
  normalizeShadowDecision,
  evaluateGuardrailSignals
} from '../contracts/telemetrySchemas.js';
import {
  getDefaultEndpoints,
  pollLiveSnapshot
} from '../services/telemetryClient.js';

test('isValidDashboardMode validates known modes only', () => {
  assert.equal(isValidDashboardMode(DASHBOARD_MODES.LIVE), true);
  assert.equal(isValidDashboardMode(DASHBOARD_MODES.SHADOW), true);
  assert.equal(isValidDashboardMode(DASHBOARD_MODES.SIMULATION), true);
  assert.equal(isValidDashboardMode('unknown'), false);
  assert.equal(isValidDashboardMode(null), false);
});

test('normalizeTelemetryWindow handles valid GEMINI.md 4.1 payload and rejects invalid inputs', () => {
  assert.equal(normalizeTelemetryWindow(null), null);
  assert.equal(normalizeTelemetryWindow('bad'), null);
  assert.equal(normalizeTelemetryWindow([]), null);
  assert.equal(normalizeTelemetryWindow({ foo: 'bar' }), null);

  const valid = normalizeTelemetryWindow({
    timestamp: '2026-12-25T10:00:00Z',
    window_seconds: 15,
    current_rps: 124.5,
    delta_rps: 48.2,
    p50_latency_ms: 145,
    p95_latency_ms: 480,
    latency_slope: 18.5,
    error_rate_5xx: 0.04,
    active_instances: 2,
    current_concurrency_per_instance: 8.5,
    monitored_endpoints: [
      { endpoint: '/api/checkout', rps: 85, p95_ms: 520 },
      { bad: true }
    ],
    marketplace_webhook_lag_ms: 780
  });

  assert.equal(valid.window_seconds, 15);
  assert.equal(valid.current_rps, 124.5);
  assert.equal(valid.delta_rps, 48.2);
  assert.equal(valid.error_rate_5xx, 0.04);
  assert.equal(valid.monitored_endpoints.length, 1);
  assert.equal(valid.monitored_endpoints[0].endpoint, '/api/checkout');
  assert.equal(valid.marketplace_webhook_lag_ms, 780);

  const minimal = normalizeTelemetryWindow({ current_rps: 10 });
  assert.equal(minimal.window_seconds, 15);
  assert.deepEqual(minimal.monitored_endpoints, []);
  assert.equal(minimal.marketplace_webhook_lag_ms, 0);
});

test('normalizeStoreStatus handles Go /api/inventory/status payload and rejects invalid inputs', () => {
  assert.equal(normalizeStoreStatus(null), null);
  assert.equal(normalizeStoreStatus({}), null);

  const status = normalizeStoreStatus({
    sku: 'PROD-FLASH-001',
    product_id: 'PROD-FLASH-001',
    name: 'ApexPhone 15 Pro',
    total_stock: 500,
    available_stock: 460,
    locked_stock: 20,
    sold_stock: 20,
    oversell_attempts: 3,
    total_checkouts_attempted: 25,
    successful_checkouts: 20,
    failed_checkouts_503: 2,
    active_concurrency: 4,
    max_concurrency_limit: 10,
    channels_locked: ['amazon', 'flipkart'],
    processing_delay_ms: 200,
    instance_id: 'inst-abc123',
    timestamp: '2026-12-25T10:00:00Z'
  });

  assert.equal(status.sku, 'PROD-FLASH-001');
  assert.equal(status.failed_checkouts_503, 2);
  assert.deepEqual(status.channels_locked, ['amazon', 'flipkart']);

  const emptyChannels = normalizeStoreStatus({ sku: 'PROD-FLASH-001', available_stock: 10 });
  assert.deepEqual(emptyChannels.channels_locked, []);
});

test('normalizeShadowDecision supports v1 AgentDecision, v1 AnalysisReport, and v2 Shadow counterfactuals', () => {
  assert.equal(normalizeShadowDecision(null), null);
  assert.equal(normalizeShadowDecision({ unrelated: 1 }), null);

  // v1 AgentDecision (below confidence gate, out-of-range instance)
  const v1Low = normalizeShadowDecision({
    surge_detected: true,
    confidence_score: 0.72,
    predicted_peak_rps: 160,
    recommended_min_instances: 22,
    lock_external_inventory: false,
    reasoning: 'Noisy spike',
    action_required: false,
    failsafe_active: false
  });
  assert.equal(v1Low.schema_version, 'v1');
  assert.equal(v1Low.meets_confidence_gate, false);
  assert.equal(v1Low.within_instance_bounds, false);
  assert.equal(v1Low.clamped_min_instances, 15);
  assert.equal(v1Low.guardrails_passed, false);

  // v1 AnalysisReport
  const v1Report = normalizeShadowDecision({
    scaling_action: 'SCALE_UP',
    target_instances: 6,
    current_instances: 2,
    confidence_score: 0.91,
    inventory_lock_triggered: true,
    locked_channels: ['amazon'],
    decision_latency_ms: 420,
    watchdog_status: 'OK',
    guardrails_passed: true,
    reasoning: 'Sustained ramp detected'
  });
  assert.equal(v1Report.surge_detected, true);
  assert.equal(v1Report.recommended_min_instances, 6);
  assert.equal(v1Report.meets_confidence_gate, true);
  assert.equal(v1Report.within_instance_bounds, true);
  assert.equal(v1Report.within_watchdog_budget, true);
  assert.equal(v1Report.lock_external_inventory, true);
  assert.deepEqual(v1Report.lock_channels, ['amazon']);

  // Forward-compatible MY-03 v2 Shadow counterfactual payload
  const v2 = normalizeShadowDecision({
    schema_version: 'v2',
    timestamp: '2026-12-25T10:00:05Z',
    decision: {
      surge_detected: true,
      confidence_score: 0.93,
      recommended_min_instances: 8,
      lock_external_inventory: true,
      lock_channels: ['amazon', 'flipkart'],
      reasoning: 'Shadow prediction ahead of burst',
      action_required: true
    },
    counterfactual: {
      prevented_503s: 42,
      estimated_latency_delta_ms: -610,
      compute_cost_delta_usd: 0.0045
    },
    decision_latency_ms: 2150,
    failsafe_active: true
  });
  assert.equal(v2.schema_version, 'v2');
  assert.equal(v2.prevented_503s, 42);
  assert.equal(v2.estimated_latency_delta_ms, -610);
  assert.equal(v2.compute_cost_delta_usd, 0.0045);
  assert.equal(v2.within_watchdog_budget, false);
  assert.equal(v2.failsafe_active, true);
});

test('evaluateGuardrailSignals enforces telemetry-inventory-guard rules accurately', () => {
  const calm = evaluateGuardrailSignals(
    { marketplace_webhook_lag_ms: 120, error_rate_5xx: 0.01, delta_rps: 5, p95_latency_ms: 180 },
    { available_stock: 200 }
  );
  assert.equal(calm.lockRecommended, false);
  assert.equal(calm.surgeSignalActive, false);

  const lag = evaluateGuardrailSignals(
    { marketplace_webhook_lag_ms: 650, error_rate_5xx: 0, delta_rps: 0, p95_latency_ms: 150 },
    { available_stock: 300 }
  );
  assert.equal(lag.webhookLagBreached, true);
  assert.equal(lag.lockRecommended, true);

  const err5xx = evaluateGuardrailSignals(
    { marketplace_webhook_lag_ms: 100, error_rate_5xx: 0.05, delta_rps: 0, p95_latency_ms: 150 },
    { available_stock: 300 }
  );
  assert.equal(err5xx.errorRateBreached, true);
  assert.equal(err5xx.lockRecommended, true);
  assert.equal(err5xx.surgeSignalActive, true);

  const lowStock = evaluateGuardrailSignals(
    { marketplace_webhook_lag_ms: 100, error_rate_5xx: 0, delta_rps: 35, p95_latency_ms: 200 },
    { available_stock: 40 }
  );
  assert.equal(lowStock.lowStockVelocityBreached, true);
  assert.equal(lowStock.lockRecommended, true);
});

test('getDefaultEndpoints switches cleanly between dev proxy and production URLs', () => {
  const dev = getDefaultEndpoints(true);
  assert.equal(dev.interceptorUrl, '/proxy/interceptor');
  assert.equal(dev.storeUrl, '/proxy/store');
  assert.equal(dev.agentUrl, '');

  const prod = getDefaultEndpoints(false);
  assert.equal(prod.interceptorUrl, 'http://127.0.0.1:8080');
  assert.equal(prod.storeUrl, 'http://127.0.0.1:8000');
  assert.equal(prod.agentUrl, '');
});

test('pollLiveSnapshot returns connected data, handles offline sources with zero fallback, and flags invalid payloads', async () => {
  // Case 1: All connected
  const mockAllOk = async (url) => {
    if (url.endsWith('/telemetry/window')) {
      return {
        ok: true,
        status: 200,
        json: async () => ({ current_rps: 25, delta_rps: 5, p95_latency_ms: 190, error_rate_5xx: 0 })
      };
    }
    if (url.endsWith('/api/inventory/status')) {
      return {
        ok: true,
        status: 200,
        json: async () => ({ sku: 'PROD-FLASH-001', available_stock: 490, total_stock: 500 })
      };
    }
    return {
      ok: true,
      status: 200,
      json: async () => ({
        schema_version: 'v2',
        surge_detected: false,
        confidence_score: 0.9,
        recommended_min_instances: 2,
        lock_external_inventory: false,
        reasoning: 'Stable'
      })
    };
  };

  const okSnap = await pollLiveSnapshot(
    { interceptorUrl: 'http://int', storeUrl: 'http://store', agentUrl: 'http://agent' },
    mockAllOk
  );
  assert.equal(okSnap.interceptor.status, 'connected');
  assert.equal(okSnap.store.status, 'connected');
  assert.equal(okSnap.shadow.status, 'connected');
  assert.equal(okSnap.shadow.data.schema_version, 'v2');

  // Case 2: Interceptor offline, store connected, agent unconfigured
  const mockPartial = async (url) => {
    if (url.endsWith('/telemetry/window')) {
      throw new TypeError('Failed to fetch');
    }
    return {
      ok: true,
      status: 200,
      json: async () => ({ sku: 'PROD-FLASH-001', available_stock: 500, total_stock: 500 })
    };
  };
  const partialSnap = await pollLiveSnapshot(
    { interceptorUrl: 'http://int', storeUrl: 'http://store', agentUrl: '' },
    mockPartial
  );
  assert.equal(partialSnap.interceptor.status, 'offline');
  assert.equal(partialSnap.interceptor.data, null);
  assert.match(partialSnap.interceptor.error, /CORS|Unreachable/);
  assert.equal(partialSnap.store.status, 'connected');
  assert.equal(partialSnap.shadow.status, 'unconfigured');
  assert.equal(partialSnap.shadow.data, null);

  // Case 3: HTTP 500 & invalid schema payload
  const mockBad = async (url) => {
    if (url.endsWith('/telemetry/window')) {
      return { ok: false, status: 500, json: async () => ({}) };
    }
    return { ok: true, status: 200, json: async () => ({ unexpected: true }) };
  };
  const badSnap = await pollLiveSnapshot(
    { interceptorUrl: 'http://int', storeUrl: 'http://store', agentUrl: '' },
    mockBad
  );
  assert.equal(badSnap.interceptor.status, 'offline');
  assert.match(badSnap.interceptor.error, /HTTP 500/);
  assert.equal(badSnap.store.status, 'invalid_payload');
  assert.equal(badSnap.store.data, null);
});
