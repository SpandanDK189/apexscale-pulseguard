/**
 * Pure ESM telemetry contracts & deterministic guardrail helpers.
 * Zero React/DOM imports so Node's built-in test runner can import directly.
 */

export const GUARDRAIL_LIMITS = Object.freeze({
  MIN_INSTANCES: 1,
  MAX_INSTANCES: 15,
  MAX_CEILING: 30,
  CONFIDENCE_THRESHOLD: 0.85,
  WATCHDOG_TIMEOUT_MS: 2000,
  WEBHOOK_LAG_LOCK_MS: 500,
  DELTA_RPS_LOCK_THRESHOLD: 30,
  ERROR_RATE_5XX_LOCK_THRESHOLD: 0.03
});

export const DASHBOARD_MODES = Object.freeze({
  LIVE: 'live',
  SHADOW: 'shadow',
  SIMULATION: 'simulation'
});

const VALID_MODES = new Set(Object.values(DASHBOARD_MODES));

export function isValidDashboardMode(value) {
  return typeof value === 'string' && VALID_MODES.has(value);
}

function isPlainObject(value) {
  return value !== null && typeof value === 'object' && !Array.isArray(value);
}

function toFiniteNumber(value, fallback = 0) {
  const num = Number(value);
  return Number.isFinite(num) ? num : fallback;
}

function toNullableNumber(value) {
  if (value === null || value === undefined || value === '') return null;
  const num = Number(value);
  return Number.isFinite(num) ? num : null;
}

function toStringArray(value) {
  if (!Array.isArray(value)) return [];
  return value.filter((item) => typeof item === 'string' && item.trim() !== '');
}

/**
 * Normalizes a GEMINI.md Section 4.1 / telemetry-interceptor GET /telemetry/window payload.
 * Returns null if raw is not a plain object or lacks numeric telemetry fields.
 */
export function normalizeTelemetryWindow(raw) {
  if (!isPlainObject(raw)) return null;

  const hasCoreMetric =
    raw.current_rps !== undefined ||
    raw.p95_latency_ms !== undefined ||
    raw.error_rate_5xx !== undefined;
  if (!hasCoreMetric) return null;

  const monitoredEndpoints = Array.isArray(raw.monitored_endpoints)
    ? raw.monitored_endpoints
        .filter((ep) => isPlainObject(ep) && typeof ep.endpoint === 'string')
        .map((ep) => ({
          endpoint: ep.endpoint,
          rps: toFiniteNumber(ep.rps, 0),
          p95_ms: toFiniteNumber(ep.p95_ms, 0)
        }))
    : [];

  return {
    timestamp: typeof raw.timestamp === 'string' && raw.timestamp ? raw.timestamp : new Date().toISOString(),
    window_seconds: Math.max(1, Math.round(toFiniteNumber(raw.window_seconds, 15))),
    current_rps: toFiniteNumber(raw.current_rps, 0),
    delta_rps: toFiniteNumber(raw.delta_rps, 0),
    p50_latency_ms: toFiniteNumber(raw.p50_latency_ms, 0),
    p95_latency_ms: toFiniteNumber(raw.p95_latency_ms, 0),
    latency_slope: toFiniteNumber(raw.latency_slope, 0),
    error_rate_5xx: toFiniteNumber(raw.error_rate_5xx, 0),
    active_instances: Math.max(0, Math.round(toFiniteNumber(raw.active_instances, 0))),
    current_concurrency_per_instance: toFiniteNumber(raw.current_concurrency_per_instance, 0),
    monitored_endpoints: monitoredEndpoints,
    marketplace_webhook_lag_ms: toFiniteNumber(raw.marketplace_webhook_lag_ms, 0)
  };
}

/**
 * Normalizes a Go target-store-service GET /api/inventory/status payload.
 * Returns null if raw is not a plain object or lacks inventory identifiers.
 */
export function normalizeStoreStatus(raw) {
  if (!isPlainObject(raw)) return null;

  const hasStoreFields =
    raw.sku !== undefined ||
    raw.product_id !== undefined ||
    raw.available_stock !== undefined;
  if (!hasStoreFields) return null;

  return {
    sku: typeof raw.sku === 'string' && raw.sku ? raw.sku : String(raw.product_id || 'UNKNOWN'),
    product_id: typeof raw.product_id === 'string' && raw.product_id ? raw.product_id : String(raw.sku || 'UNKNOWN'),
    name: typeof raw.name === 'string' && raw.name ? raw.name : 'Target Store SKU',
    total_stock: Math.max(0, Math.round(toFiniteNumber(raw.total_stock, 0))),
    available_stock: Math.max(0, Math.round(toFiniteNumber(raw.available_stock, 0))),
    locked_stock: Math.max(0, Math.round(toFiniteNumber(raw.locked_stock, 0))),
    sold_stock: Math.max(0, Math.round(toFiniteNumber(raw.sold_stock, 0))),
    oversell_attempts: Math.max(0, Math.round(toFiniteNumber(raw.oversell_attempts, 0))),
    total_checkouts_attempted: Math.max(0, Math.round(toFiniteNumber(raw.total_checkouts_attempted, 0))),
    successful_checkouts: Math.max(0, Math.round(toFiniteNumber(raw.successful_checkouts, 0))),
    failed_checkouts_503: Math.max(0, Math.round(toFiniteNumber(raw.failed_checkouts_503, 0))),
    active_concurrency: Math.max(0, Math.round(toFiniteNumber(raw.active_concurrency, 0))),
    max_concurrency_limit: Math.max(0, Math.round(toFiniteNumber(raw.max_concurrency_limit, 0))),
    channels_locked: toStringArray(raw.channels_locked),
    processing_delay_ms: Math.max(0, Math.round(toFiniteNumber(raw.processing_delay_ms, 0))),
    instance_id: typeof raw.instance_id === 'string' && raw.instance_id ? raw.instance_id : 'unknown',
    timestamp: typeof raw.timestamp === 'string' && raw.timestamp ? raw.timestamp : new Date().toISOString()
  };
}

/**
 * Forward-compatible parser supporting:
 *   - v1 AgentDecision (GEMINI.md Section 4.2 / agent-core/models.py)
 *   - v1 AnalysisReport (agent-core/models.py)
 *   - v2 Shadow Mode counterfactual payloads (MY-03 / MY-06)
 */
export function normalizeShadowDecision(raw) {
  if (!isPlainObject(raw)) return null;

  const decisionObj = isPlainObject(raw.decision) ? raw.decision : raw;
  const counterfactualObj = isPlainObject(raw.counterfactual) ? raw.counterfactual : raw;

  const hasDecisionFields =
    decisionObj.recommended_min_instances !== undefined ||
    decisionObj.predicted_min_instances !== undefined ||
    decisionObj.target_instances !== undefined ||
    decisionObj.confidence_score !== undefined ||
    decisionObj.surge_detected !== undefined ||
    decisionObj.scaling_action !== undefined ||
    counterfactualObj.prevented_503s !== undefined;
  if (!hasDecisionFields) return null;

  const rawRecommended = toFiniteNumber(
    decisionObj.recommended_min_instances ??
      decisionObj.predicted_min_instances ??
      decisionObj.target_instances ??
      counterfactualObj.predicted_min_instances,
    GUARDRAIL_LIMITS.MIN_INSTANCES
  );
  const recommendedMinInstances = Math.round(rawRecommended);
  const clampedMinInstances = Math.max(
    GUARDRAIL_LIMITS.MIN_INSTANCES,
    Math.min(GUARDRAIL_LIMITS.MAX_INSTANCES, recommendedMinInstances)
  );

  const confidenceScore = toFiniteNumber(decisionObj.confidence_score ?? raw.confidence_score, 0);
  const decisionLatencyMs = toNullableNumber(raw.decision_latency_ms ?? decisionObj.decision_latency_ms);
  const withinInstanceBounds =
    recommendedMinInstances >= GUARDRAIL_LIMITS.MIN_INSTANCES &&
    recommendedMinInstances <= GUARDRAIL_LIMITS.MAX_INSTANCES;
  const meetsConfidenceGate = confidenceScore >= GUARDRAIL_LIMITS.CONFIDENCE_THRESHOLD;
  const withinWatchdogBudget =
    decisionLatencyMs === null ? null : decisionLatencyMs <= GUARDRAIL_LIMITS.WATCHDOG_TIMEOUT_MS;

  const lockChannels = toStringArray(
    decisionObj.lock_channels ?? raw.lock_channels ?? raw.locked_channels
  );

  return {
    schema_version: typeof raw.schema_version === 'string' && raw.schema_version ? raw.schema_version : 'v1',
    timestamp: typeof raw.timestamp === 'string' && raw.timestamp ? raw.timestamp : new Date().toISOString(),
    surge_detected: Boolean(decisionObj.surge_detected ?? (raw.scaling_action === 'SCALE_UP')),
    confidence_score: confidenceScore,
    predicted_peak_rps: toNullableNumber(decisionObj.predicted_peak_rps ?? raw.predicted_peak_rps),
    recommended_min_instances: recommendedMinInstances,
    clamped_min_instances: clampedMinInstances,
    current_instances: toNullableNumber(raw.current_instances ?? decisionObj.current_instances),
    scaling_action: typeof raw.scaling_action === 'string' ? raw.scaling_action : null,
    lock_external_inventory: Boolean(
      decisionObj.lock_external_inventory ?? raw.inventory_lock_triggered
    ),
    lock_channels: lockChannels,
    idempotency_key: typeof raw.idempotency_key === 'string' ? raw.idempotency_key : null,
    reasoning: typeof decisionObj.reasoning === 'string' ? decisionObj.reasoning : (typeof raw.reasoning === 'string' ? raw.reasoning : ''),
    action_required: Boolean(decisionObj.action_required ?? (raw.scaling_action && raw.scaling_action !== 'HOLD')),
    failsafe_active: Boolean(decisionObj.failsafe_active ?? raw.failsafe_active),
    watchdog_status: typeof raw.watchdog_status === 'string' ? raw.watchdog_status : null,
    decision_latency_ms: decisionLatencyMs,
    guardrails_passed:
      typeof raw.guardrails_passed === 'boolean'
        ? raw.guardrails_passed
        : withinInstanceBounds && meetsConfidenceGate,
    meets_confidence_gate: meetsConfidenceGate,
    within_instance_bounds: withinInstanceBounds,
    within_watchdog_budget: withinWatchdogBudget,
    prevented_503s: toNullableNumber(counterfactualObj.prevented_503s),
    estimated_latency_delta_ms: toNullableNumber(counterfactualObj.estimated_latency_delta_ms),
    compute_cost_delta_usd: toNullableNumber(counterfactualObj.compute_cost_delta_usd)
  };
}

/**
 * Pure read-only guardrail check against measured telemetry and store state.
 * Never fabricates 503 counts or dollar ROI figures.
 */
export function evaluateGuardrailSignals(windowData, storeStatus) {
  const hasWindow = Boolean(windowData);
  const hasStore = Boolean(storeStatus);

  const webhookLagBreached = hasWindow
    ? windowData.marketplace_webhook_lag_ms > GUARDRAIL_LIMITS.WEBHOOK_LAG_LOCK_MS
    : false;
  const errorRateBreached = hasWindow
    ? windowData.error_rate_5xx > GUARDRAIL_LIMITS.ERROR_RATE_5XX_LOCK_THRESHOLD
    : false;
  const lowStockVelocityBreached =
    hasWindow && hasStore
      ? windowData.delta_rps > GUARDRAIL_LIMITS.DELTA_RPS_LOCK_THRESHOLD && storeStatus.available_stock < 50
      : false;

  const lockRecommended = webhookLagBreached || errorRateBreached || lowStockVelocityBreached;
  const surgeSignalActive = hasWindow
    ? windowData.delta_rps > 25 ||
      windowData.p95_latency_ms > 400 ||
      windowData.error_rate_5xx > GUARDRAIL_LIMITS.ERROR_RATE_5XX_LOCK_THRESHOLD
    : false;

  return {
    hasWindow,
    hasStore,
    webhookLagBreached,
    errorRateBreached,
    lowStockVelocityBreached,
    lockRecommended,
    surgeSignalActive
  };
}
