/**
 * Live & Shadow telemetry HTTP client with a strict 2000ms abort timeout
 * (aligned with PulseGuard's watchdog SLA) and zero synthetic fallbacks.
 */

import {
  GUARDRAIL_LIMITS,
  normalizeTelemetryWindow,
  normalizeStoreStatus,
  normalizeShadowDecision
} from '../contracts/telemetrySchemas.js';
import {
  REPORT_PROVENANCE,
  normalizeShadowReport
} from '../contracts/shadowReport.js';

function readViteEnv() {
  try {
    return typeof import.meta !== 'undefined' && import.meta.env ? import.meta.env : {};
  } catch {
    return {};
  }
}

export function trimBaseUrl(url) {
  return typeof url === 'string' ? url.trim().replace(/\/+$/, '') : '';
}

export function getDefaultEndpoints(isDevOverride) {
  const env = readViteEnv();
  const isDev = typeof isDevOverride === 'boolean' ? isDevOverride : Boolean(env.DEV);

  return {
    interceptorUrl: trimBaseUrl(
      env.VITE_INTERCEPTOR_URL || (isDev ? '/proxy/interceptor' : 'http://127.0.0.1:8080')
    ),
    storeUrl: trimBaseUrl(
      env.VITE_STORE_URL || (isDev ? '/proxy/store' : 'http://127.0.0.1:8000')
    ),
    agentUrl: trimBaseUrl(env.VITE_AGENT_URL || '')
  };
}

export async function fetchWithTimeout(
  url,
  timeoutMs = GUARDRAIL_LIMITS.WATCHDOG_TIMEOUT_MS,
  fetchImpl = globalThis.fetch
) {
  const controller = new AbortController();
  const timer = setTimeout(() => controller.abort(), timeoutMs);
  const start = Date.now();

  try {
    const response = await fetchImpl(url, {
      method: 'GET',
      headers: { Accept: 'application/json' },
      signal: controller.signal
    });
    const latencyMs = Math.max(0, Date.now() - start);

    if (!response.ok) {
      return {
        ok: false,
        status: response.status,
        data: null,
        latencyMs,
        timedOut: false,
        error: `HTTP ${response.status} from ${url}`
      };
    }

    let data;
    try {
      data = await response.json();
    } catch {
      return {
        ok: false,
        status: response.status,
        data: null,
        latencyMs,
        timedOut: false,
        error: `Invalid JSON response from ${url}`
      };
    }

    return {
      ok: true,
      status: response.status,
      data,
      latencyMs,
      timedOut: false,
      error: null
    };
  } catch (err) {
    const latencyMs = Math.max(0, Date.now() - start);
    if (err && err.name === 'AbortError') {
      return {
        ok: false,
        status: 0,
        data: null,
        latencyMs,
        timedOut: true,
        error: `Timed out after ${timeoutMs}ms waiting for ${url}`
      };
    }
    const isNetworkOrCors = err instanceof TypeError;
    return {
      ok: false,
      status: 0,
      data: null,
      latencyMs,
      timedOut: false,
      error: isNetworkOrCors
        ? `Unreachable or blocked by CORS: ${url}`
        : String((err && err.message) || err)
    };
  } finally {
    clearTimeout(timer);
  }
}

async function pollSource(baseUrl, path, normalizer, fetchImpl) {
  const cleanBase = trimBaseUrl(baseUrl);
  if (!cleanBase) {
    return {
      status: 'unconfigured',
      latencyMs: null,
      error: null,
      data: null
    };
  }

  const res = await fetchWithTimeout(`${cleanBase}${path}`, GUARDRAIL_LIMITS.WATCHDOG_TIMEOUT_MS, fetchImpl);
  if (!res.ok) {
    return {
      status: 'offline',
      latencyMs: res.latencyMs,
      error: res.error,
      data: null
    };
  }

  const normalized = normalizer(res.data);
  if (!normalized) {
    return {
      status: 'invalid_payload',
      latencyMs: res.latencyMs,
      error: `Payload from ${cleanBase}${path} does not match expected schema`,
      data: null
    };
  }

  return {
    status: 'connected',
    latencyMs: res.latencyMs,
    error: null,
    data: normalized
  };
}

/**
 * Polls interceptor, target store, and optional agent/shadow endpoint in parallel.
 * Never fabricates fallback metrics when a source is offline or unconfigured.
 */
export async function pollLiveSnapshot(
  { interceptorUrl = '', storeUrl = '', agentUrl = '' } = {},
  fetchImpl = globalThis.fetch
) {
  const [interceptor, store, shadow] = await Promise.all([
    pollSource(interceptorUrl, '/telemetry/window', normalizeTelemetryWindow, fetchImpl),
    pollSource(storeUrl, '/api/inventory/status', normalizeStoreStatus, fetchImpl),
    pollSource(agentUrl, '/shadow/latest', normalizeShadowDecision, fetchImpl)
  ]);

  return {
    polledAt: new Date().toISOString(),
    interceptor,
    store,
    shadow
  };
}

/**
 * Fetches an aggregate Shadow Mode Report from GET <agentUrl>/shadow/report (MY-06).
 * Returns structured status with zero synthetic fallback.
 */
export async function fetchShadowReport(agentUrl, fetchImpl = globalThis.fetch) {
  const cleanBase = trimBaseUrl(agentUrl);
  if (!cleanBase) {
    return {
      status: 'unconfigured',
      latencyMs: null,
      error: null,
      data: null
    };
  }

  const res = await fetchWithTimeout(
    `${cleanBase}/shadow/report`,
    GUARDRAIL_LIMITS.WATCHDOG_TIMEOUT_MS,
    fetchImpl
  );
  if (!res.ok) {
    return {
      status: 'offline',
      latencyMs: res.latencyMs,
      error: res.error,
      data: null
    };
  }

  const normalized = normalizeShadowReport(res.data, REPORT_PROVENANCE.AGENT_REPORT_API);
  if (!normalized) {
    return {
      status: 'invalid_payload',
      latencyMs: res.latencyMs,
      error: `Payload from ${cleanBase}/shadow/report does not match shadow report schema`,
      data: null
    };
  }

  return {
    status: 'connected',
    latencyMs: res.latencyMs,
    error: null,
    data: normalized
  };
}
