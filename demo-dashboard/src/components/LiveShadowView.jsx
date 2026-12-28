import React, { useState, useEffect, useCallback } from 'react';
import {
  Activity,
  Server,
  RefreshCw,
  Pause,
  Play,
  Settings,
  Trash2,
  ShieldCheck,
  AlertTriangle,
  WifiOff,
  CheckCircle2,
  Clock,
  Layers,
  Eye,
  Database,
  Lock,
  FileText
} from 'lucide-react';
import {
  DASHBOARD_MODES,
  GUARDRAIL_LIMITS,
  evaluateGuardrailSignals
} from '../contracts/telemetrySchemas.js';
import {
  getDefaultEndpoints,
  pollLiveSnapshot
} from '../services/telemetryClient.js';
import ShadowReportPanel from './ShadowReportPanel.jsx';

const ENDPOINTS_STORAGE_KEY = 'pulseguard_live_endpoints_v1';
const MAX_HISTORY = 30;
const MAX_SHADOW_SESSION = 500;

function loadSavedEndpoints() {
  const defaults = getDefaultEndpoints();
  try {
    const raw = localStorage.getItem(ENDPOINTS_STORAGE_KEY);
    if (!raw) return defaults;
    const parsed = JSON.parse(raw);
    return {
      interceptorUrl: typeof parsed.interceptorUrl === 'string' ? parsed.interceptorUrl : defaults.interceptorUrl,
      storeUrl: typeof parsed.storeUrl === 'string' ? parsed.storeUrl : defaults.storeUrl,
      agentUrl: typeof parsed.agentUrl === 'string' ? parsed.agentUrl : defaults.agentUrl
    };
  } catch {
    return defaults;
  }
}

function StatusPill({ label, source }) {
  const status = source?.status || 'offline';
  let classes = 'bg-rose-950/60 text-rose-300 border-rose-700/50';
  let text = 'OFFLINE';

  if (status === 'connected') {
    classes = 'bg-emerald-950/60 text-emerald-300 border-emerald-700/50';
    text = `CONNECTED · ${source.latencyMs ?? 0}ms`;
  } else if (status === 'unconfigured') {
    classes = 'bg-slate-900 text-slate-400 border-slate-700';
    text = 'NOT CONFIGURED';
  } else if (status === 'invalid_payload') {
    classes = 'bg-amber-950/60 text-amber-300 border-amber-700/50';
    text = 'SCHEMA MISMATCH';
  }

  return (
    <div className={`px-2.5 py-1 rounded-full border text-[11px] font-mono flex items-center gap-1.5 ${classes}`}>
      <span
        className={`w-1.5 h-1.5 rounded-full ${
          status === 'connected' ? 'bg-emerald-400' : status === 'unconfigured' ? 'bg-slate-500' : 'bg-rose-400'
        }`}
      />
      <span className="font-semibold text-slate-200">{label}:</span>
      <span>{text}</span>
    </div>
  );
}

function SparklineChart({ samples, accessor, color, label, unit }) {
  const width = 260;
  const height = 54;
  const padding = 4;

  if (!samples.length) {
    return (
      <div className="bg-slate-950/60 border border-slate-800 rounded-lg p-3 text-[11px] text-slate-500">
        {label}: Waiting for measured polls...
      </div>
    );
  }

  const values = samples.map(accessor);
  const maxVal = Math.max(1, ...values);
  const minVal = Math.min(0, ...values);
  const range = Math.max(1, maxVal - minVal);
  const stepX = samples.length > 1 ? (width - padding * 2) / (samples.length - 1) : 0;

  const points = values
    .map((val, idx) => {
      const x = padding + idx * stepX;
      const y = height - padding - ((val - minVal) / range) * (height - padding * 2);
      return `${x.toFixed(1)},${y.toFixed(1)}`;
    })
    .join(' ');

  const latest = values[values.length - 1];

  return (
    <div className="bg-slate-950/60 border border-slate-800 rounded-lg p-3 space-y-1.5">
      <div className="flex items-center justify-between text-[11px]">
        <span className="text-slate-400">{label} (last {samples.length} polls)</span>
        <span className="font-mono font-semibold text-slate-200">
          {Number(latest).toFixed(1)} {unit}
        </span>
      </div>
      <svg viewBox={`0 0 ${width} ${height}`} className="w-full h-12 overflow-visible" aria-label={label}>
        <polyline
          fill="none"
          stroke={color}
          strokeWidth="2"
          strokeLinejoin="round"
          strokeLinecap="round"
          points={points}
        />
      </svg>
    </div>
  );
}

function RuleRow({ label, detail, triggered, available }) {
  return (
    <div className="flex items-center justify-between gap-3 p-2.5 rounded-lg bg-slate-950/70 border border-slate-800 text-xs">
      <div>
        <div className="font-medium text-slate-200">{label}</div>
        <div className="text-[11px] text-slate-400">{detail}</div>
      </div>
      {!available ? (
        <span className="px-2 py-0.5 rounded font-mono text-[10px] bg-slate-900 border border-slate-700 text-slate-400 shrink-0">
          NO DATA
        </span>
      ) : triggered ? (
        <span className="px-2 py-0.5 rounded font-mono text-[10px] bg-amber-950/80 border border-amber-600/60 text-amber-300 shrink-0">
          TRIGGERED
        </span>
      ) : (
        <span className="px-2 py-0.5 rounded font-mono text-[10px] bg-emerald-950/80 border border-emerald-700/60 text-emerald-300 shrink-0">
          OK
        </span>
      )}
    </div>
  );
}

function formatUtcShort(iso) {
  if (!iso) return '—';
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return iso;
  return d.toISOString().slice(11, 19) + 'Z';
}

export default function LiveShadowView({ mode }) {
  const isShadow = mode === DASHBOARD_MODES.SHADOW;

  const [endpoints, setEndpoints] = useState(loadSavedEndpoints);
  const [draftEndpoints, setDraftEndpoints] = useState(endpoints);
  const [showSettings, setShowSettings] = useState(false);

  const [pollIntervalMs, setPollIntervalMs] = useState(2000);
  const [isPolling, setIsPolling] = useState(true);
  const [isRefreshing, setIsRefreshing] = useState(false);
  const [snapshot, setSnapshot] = useState(null);
  const [history, setHistory] = useState([]);
  const [shadowSession, setShadowSession] = useState([]);
  const [shadowTab, setShadowTab] = useState('observe'); // 'observe' | 'report'

  const runPoll = useCallback(async () => {
    setIsRefreshing(true);
    try {
      const next = await pollLiveSnapshot(endpoints);
      setSnapshot(next);
      if (next.interceptor.status === 'connected' && next.interceptor.data) {
        setHistory((prev) => [
          {
            polledAt: next.polledAt,
            ...next.interceptor.data
          },
          ...prev
        ].slice(0, MAX_HISTORY));
      }
      const anyConnected =
        next.interceptor.status === 'connected' ||
        next.store.status === 'connected' ||
        next.shadow.status === 'connected';
      if (anyConnected) {
        setShadowSession((prev) => [
          ...prev,
          {
            polledAt: next.polledAt,
            window: next.interceptor.status === 'connected' ? next.interceptor.data : null,
            store: next.store.status === 'connected' ? next.store.data : null,
            shadow: next.shadow.status === 'connected' ? next.shadow.data : null
          }
        ].slice(-MAX_SHADOW_SESSION));
      }
    } finally {
      setIsRefreshing(false);
    }
  }, [endpoints]);

  useEffect(() => {
    runPoll();
  }, [runPoll]);

  useEffect(() => {
    if (!isPolling) return undefined;
    const id = setInterval(runPoll, pollIntervalMs);
    return () => clearInterval(id);
  }, [isPolling, pollIntervalMs, runPoll]);

  const handleSaveEndpoints = (e) => {
    e.preventDefault();
    const cleaned = {
      interceptorUrl: draftEndpoints.interceptorUrl.trim().replace(/\/+$/, ''),
      storeUrl: draftEndpoints.storeUrl.trim().replace(/\/+$/, ''),
      agentUrl: draftEndpoints.agentUrl.trim().replace(/\/+$/, '')
    };
    setEndpoints(cleaned);
    try {
      localStorage.setItem(ENDPOINTS_STORAGE_KEY, JSON.stringify(cleaned));
    } catch {
      // Ignore storage quota errors
    }
    setShowSettings(false);
  };

  const handleResetEndpoints = () => {
    const defaults = getDefaultEndpoints();
    setDraftEndpoints(defaults);
    setEndpoints(defaults);
    try {
      localStorage.removeItem(ENDPOINTS_STORAGE_KEY);
    } catch {
      // Ignore storage errors
    }
  };

  const interceptor = snapshot?.interceptor;
  const store = snapshot?.store;
  const shadow = snapshot?.shadow;

  const windowData = interceptor?.data || null;
  const storeData = store?.data || null;
  const shadowData = shadow?.data || null;

  const bothCoreOffline =
    snapshot &&
    interceptor?.status !== 'connected' &&
    store?.status !== 'connected';

  const signals = evaluateGuardrailSignals(windowData, storeData);
  const sparkSamples = [...history].reverse();

  const totalStock = storeData ? Math.max(1, storeData.total_stock) : 1;
  const availPct = storeData ? Math.min(100, (storeData.available_stock / totalStock) * 100) : 0;
  const lockedPct = storeData ? Math.min(100 - availPct, (storeData.locked_stock / totalStock) * 100) : 0;
  const soldPct = storeData ? Math.min(100 - availPct - lockedPct, (storeData.sold_stock / totalStock) * 100) : 0;

  return (
    <div className="space-y-6">
      {/* Endpoint & Polling Control Strip */}
      <div className="bg-slate-900/80 border border-slate-800 rounded-xl p-4 space-y-4">
        <div className="flex flex-wrap items-center justify-between gap-3">
          <div className="flex flex-wrap items-center gap-2">
            <StatusPill label="Interceptor" source={interceptor} />
            <StatusPill label="Target Store" source={store} />
            <StatusPill label="Agent / Shadow" source={shadow} />
          </div>

          <div className="flex flex-wrap items-center gap-2">
            <div className="flex items-center gap-1.5 text-xs text-slate-400">
              <Clock className="w-3.5 h-3.5" />
              <select
                value={pollIntervalMs}
                onChange={(e) => setPollIntervalMs(Number(e.target.value))}
                className="bg-slate-950 border border-slate-700 text-slate-200 rounded px-2 py-1 text-xs font-mono focus:outline-none focus:border-cyan-500"
              >
                <option value={1000}>1s</option>
                <option value={2000}>2s</option>
                <option value={5000}>5s</option>
              </select>
            </div>

            <button
              type="button"
              onClick={() => setIsPolling((p) => !p)}
              className="flex items-center gap-1.5 px-3 py-1.5 rounded-lg border border-slate-700 bg-slate-950 hover:bg-slate-800 text-xs text-slate-200 transition"
            >
              {isPolling ? <Pause className="w-3.5 h-3.5" /> : <Play className="w-3.5 h-3.5" />}
              {isPolling ? 'Pause' : 'Resume'}
            </button>

            <button
              type="button"
              onClick={runPoll}
              className="flex items-center gap-1.5 px-3 py-1.5 rounded-lg border border-slate-700 bg-slate-950 hover:bg-slate-800 text-xs text-slate-200 transition"
            >
              <RefreshCw className={`w-3.5 h-3.5 ${isRefreshing ? 'animate-spin' : ''}`} />
              Refresh
            </button>

            <button
              type="button"
              onClick={() => setHistory([])}
              className="flex items-center gap-1.5 px-2.5 py-1.5 rounded-lg border border-slate-700 bg-slate-950 hover:bg-slate-800 text-xs text-slate-300 transition"
              title="Clear polled history"
            >
              <Trash2 className="w-3.5 h-3.5" />
            </button>

            <button
              type="button"
              onClick={() => {
                setDraftEndpoints(endpoints);
                setShowSettings((s) => !s);
              }}
              className={`flex items-center gap-1.5 px-3 py-1.5 rounded-lg border text-xs transition ${
                showSettings
                  ? 'border-cyan-500 bg-cyan-950/50 text-cyan-200'
                  : 'border-slate-700 bg-slate-950 hover:bg-slate-800 text-slate-200'
              }`}
            >
              <Settings className="w-3.5 h-3.5" />
              Endpoints
            </button>
          </div>
        </div>

        {/* Collapsible Endpoint Configuration Drawer */}
        {showSettings && (
          <form onSubmit={handleSaveEndpoints} className="pt-3 border-t border-slate-800 space-y-3">
            <div className="grid grid-cols-1 md:grid-cols-3 gap-3 text-xs">
              <label className="space-y-1">
                <span className="text-slate-400 font-medium">Telemetry Interceptor Base URL</span>
                <input
                  type="text"
                  value={draftEndpoints.interceptorUrl}
                  onChange={(e) => setDraftEndpoints((prev) => ({ ...prev, interceptorUrl: e.target.value }))}
                  placeholder="/proxy/interceptor or http://127.0.0.1:8080"
                  className="w-full bg-slate-950 border border-slate-700 rounded-lg px-3 py-1.5 font-mono text-slate-100 focus:outline-none focus:border-cyan-500"
                />
              </label>

              <label className="space-y-1">
                <span className="text-slate-400 font-medium">Target Store Service Base URL</span>
                <input
                  type="text"
                  value={draftEndpoints.storeUrl}
                  onChange={(e) => setDraftEndpoints((prev) => ({ ...prev, storeUrl: e.target.value }))}
                  placeholder="/proxy/store or http://127.0.0.1:8000"
                  className="w-full bg-slate-950 border border-slate-700 rounded-lg px-3 py-1.5 font-mono text-slate-100 focus:outline-none focus:border-cyan-500"
                />
              </label>

              <label className="space-y-1">
                <span className="text-slate-400 font-medium">Agent / Shadow Base URL (optional, MY-03/06)</span>
                <input
                  type="text"
                  value={draftEndpoints.agentUrl}
                  onChange={(e) => setDraftEndpoints((prev) => ({ ...prev, agentUrl: e.target.value }))}
                  placeholder="http://127.0.0.1:8090"
                  className="w-full bg-slate-950 border border-slate-700 rounded-lg px-3 py-1.5 font-mono text-slate-100 focus:outline-none focus:border-cyan-500"
                />
              </label>
            </div>

            <div className="flex items-center justify-between gap-2 text-xs">
              <span className="text-slate-500">
                Timeout per source: {GUARDRAIL_LIMITS.WATCHDOG_TIMEOUT_MS}ms (matches watchdog SLA). Saved in browser localStorage.
              </span>
              <div className="flex items-center gap-2">
                <button
                  type="button"
                  onClick={handleResetEndpoints}
                  className="px-3 py-1.5 rounded-lg border border-slate-700 text-slate-300 hover:bg-slate-800 transition"
                >
                  Reset Defaults
                </button>
                <button
                  type="submit"
                  className="px-3.5 py-1.5 rounded-lg bg-cyan-600 hover:bg-cyan-500 text-white font-semibold transition"
                >
                  Save & Reconnect
                </button>
              </div>
            </div>
          </form>
        )}

        {snapshot?.polledAt && (
          <div className="text-[11px] font-mono text-slate-500">
            Last poll: {snapshot.polledAt} · Zero synthetic fallback enabled
          </div>
        )}
      </div>

      {/* Shadow Mode Sub-Navigation */}
      {isShadow && (
        <div className="no-print flex flex-wrap items-center gap-2 bg-slate-900/70 border border-slate-800 rounded-xl p-1.5 w-fit">
          <button
            type="button"
            onClick={() => setShadowTab('observe')}
            className={`flex items-center gap-2 px-3 py-1.5 rounded-lg text-xs font-semibold border transition ${
              shadowTab === 'observe'
                ? 'bg-cyan-600/20 text-cyan-200 border-cyan-500/60'
                : 'border-transparent text-slate-400 hover:text-slate-200 hover:bg-slate-800/70'
            }`}
          >
            <Eye className="w-3.5 h-3.5" />
            Live Shadow Observation
          </button>
          <button
            type="button"
            onClick={() => setShadowTab('report')}
            className={`flex items-center gap-2 px-3 py-1.5 rounded-lg text-xs font-semibold border transition ${
              shadowTab === 'report'
                ? 'bg-emerald-600/20 text-emerald-200 border-emerald-500/60'
                : 'border-transparent text-slate-400 hover:text-slate-200 hover:bg-slate-800/70'
            }`}
          >
            <FileText className="w-3.5 h-3.5" />
            Executive Report &amp; Export (SN-05)
            <span className="px-1.5 py-0.5 rounded-full bg-slate-950 border border-slate-700 font-mono text-[10px] text-slate-300">
              {shadowSession.length}
            </span>
          </button>
        </div>
      )}

      {isShadow && shadowTab === 'report' ? (
        <ShadowReportPanel
          sessionEntries={shadowSession}
          agentUrl={endpoints.agentUrl}
          onClearSession={() => setShadowSession([])}
        />
      ) : (
      <>
      {/* Diagnostic Panel When Both Core Live Sources Are Offline */}
      {bothCoreOffline && (
        <div className="bg-slate-900/60 border border-rose-800/50 rounded-2xl p-6 space-y-4">
          <div className="flex items-start gap-3">
            <span className="p-2 rounded-xl bg-rose-500/15 border border-rose-500/30 text-rose-400">
              <WifiOff className="w-5 h-5" />
            </span>
            <div className="space-y-1">
              <h2 className="text-base font-bold text-rose-200">
                No Live Telemetry Sources Connected — Displaying No Synthetic Data
              </h2>
              <p className="text-xs text-slate-400">
                To keep measured telemetry strictly separated from simulation, Live and Shadow modes never populate mock metrics when backend services are offline.
              </p>
            </div>
          </div>

          <div className="grid grid-cols-1 md:grid-cols-2 gap-3 text-xs">
            <div className="p-3 rounded-lg bg-slate-950/70 border border-slate-800 space-y-1">
              <div className="font-semibold text-slate-200">Interceptor Error</div>
              <div className="font-mono text-[11px] text-rose-300 break-all">
                {interceptor?.error || 'Unreachable'}
              </div>
            </div>
            <div className="p-3 rounded-lg bg-slate-950/70 border border-slate-800 space-y-1">
              <div className="font-semibold text-slate-200">Target Store Error</div>
              <div className="font-mono text-[11px] text-rose-300 break-all">
                {store?.error || 'Unreachable'}
              </div>
            </div>
          </div>

          <div className="p-4 rounded-xl bg-slate-950/80 border border-slate-800 text-xs space-y-2">
            <div className="font-semibold text-slate-200">Start local services (separate terminals):</div>
            <pre className="font-mono text-[11px] text-emerald-300 overflow-x-auto leading-relaxed">
{`# Terminal 1: Go Telemetry Interceptor (port 8080)
cd telemetry-interceptor && go run .

# Terminal 2: Go Target Store Service (port 8000)
cd target-store-service && PORT=8000 go run .`}
            </pre>
            <p className="text-[11px] text-slate-400">
              <strong>CORS note:</strong> In local dev (<code className="text-slate-300">npm run dev</code>), requests use Vite&apos;s built-in proxies (<code className="text-slate-300">/proxy/interceptor</code> &amp; <code className="text-slate-300">/proxy/store</code>) because <code className="text-slate-300">telemetry-interceptor</code>&apos;s <code className="text-slate-300">/telemetry/window</code> route does not send CORS headers. For deployed production builds, point <code className="text-slate-300">VITE_INTERCEPTOR_URL</code> / <code className="text-slate-300">VITE_STORE_URL</code> at CORS-enabled origins or reverse proxies.
            </p>
          </div>
        </div>
      )}

      {/* Shadow Mode Primary Card (placed prominently in Shadow Mode) */}
      {isShadow && (
        <ShadowAgentCard shadow={shadow} shadowData={shadowData} signals={signals} />
      )}

      {/* Measured Telemetry & Target Store Side-by-Side */}
      <div className="grid grid-cols-1 lg:grid-cols-2 gap-6">
        {/* Card A: Measured Sliding-Window Telemetry */}
        <div className="bg-slate-900/50 border border-emerald-900/40 rounded-2xl p-6 space-y-5 relative overflow-hidden">
          <div className="absolute top-0 right-0 px-3 py-1 bg-emerald-500/10 border-b border-l border-emerald-500/30 text-emerald-300 text-[10px] font-mono font-semibold rounded-bl-lg">
            MEASURED · /telemetry/window
          </div>

          <div className="pr-44">
            <h2 className="text-lg font-bold text-white flex items-center gap-2">
              <Activity className="w-5 h-5 text-emerald-400" />
              Sliding-Window Telemetry
            </h2>
            <p className="text-xs text-slate-400 mt-1">
              Live aggregate metrics from <code className="text-slate-300">telemetry-interceptor</code> (GEMINI.md §4.1)
            </p>
          </div>

          {!windowData ? (
            <div className="p-4 rounded-xl bg-slate-950/60 border border-slate-800 text-xs text-slate-400">
              {interceptor?.error || 'Waiting for telemetry-interceptor connection...'}
            </div>
          ) : (
            <>
              <div className="grid grid-cols-2 sm:grid-cols-3 gap-3">
                <MetricTile
                  label="Current RPS"
                  value={windowData.current_rps.toFixed(1)}
                  sub={`ΔRPS: ${windowData.delta_rps >= 0 ? '+' : ''}${windowData.delta_rps.toFixed(1)}`}
                  highlight={windowData.delta_rps > 30 ? 'amber' : 'emerald'}
                />
                <MetricTile
                  label="P95 Latency"
                  value={`${windowData.p95_latency_ms.toFixed(0)} ms`}
                  sub={`P50: ${windowData.p50_latency_ms.toFixed(0)} ms · slope ${windowData.latency_slope.toFixed(1)}`}
                  highlight={windowData.p95_latency_ms > 400 ? 'amber' : 'default'}
                />
                <MetricTile
                  label="5xx Error Rate"
                  value={`${(windowData.error_rate_5xx * 100).toFixed(2)}%`}
                  sub={`Threshold: ${(GUARDRAIL_LIMITS.ERROR_RATE_5XX_LOCK_THRESHOLD * 100).toFixed(0)}%`}
                  highlight={windowData.error_rate_5xx > GUARDRAIL_LIMITS.ERROR_RATE_5XX_LOCK_THRESHOLD ? 'rose' : 'default'}
                />
                <MetricTile
                  label="Active Instances"
                  value={String(windowData.active_instances)}
                  sub={`Conc/inst: ${windowData.current_concurrency_per_instance.toFixed(1)}`}
                />
                <MetricTile
                  label="Webhook Lag"
                  value={`${windowData.marketplace_webhook_lag_ms.toFixed(0)} ms`}
                  sub={`Lock > ${GUARDRAIL_LIMITS.WEBHOOK_LAG_LOCK_MS}ms`}
                  highlight={windowData.marketplace_webhook_lag_ms > GUARDRAIL_LIMITS.WEBHOOK_LAG_LOCK_MS ? 'amber' : 'default'}
                />
                <MetricTile
                  label="Window Size"
                  value={`${windowData.window_seconds}s`}
                  sub={`Updated ${formatUtcShort(windowData.timestamp)}`}
                />
              </div>

              <div className="grid grid-cols-1 sm:grid-cols-2 gap-3">
                <SparklineChart
                  samples={sparkSamples}
                  accessor={(s) => s.current_rps}
                  color="#34d399"
                  label="Measured RPS"
                  unit="RPS"
                />
                <SparklineChart
                  samples={sparkSamples}
                  accessor={(s) => s.p95_latency_ms}
                  color="#38bdf8"
                  label="Measured P95"
                  unit="ms"
                />
              </div>

              <div className="space-y-2">
                <div className="text-xs font-semibold text-slate-300">Monitored Endpoints</div>
                {windowData.monitored_endpoints.length === 0 ? (
                  <div className="text-xs text-slate-500 bg-slate-950/50 border border-slate-800 rounded-lg p-3">
                    No endpoint samples inside the active {windowData.window_seconds}s window.
                  </div>
                ) : (
                  <div className="overflow-x-auto rounded-lg border border-slate-800">
                    <table className="w-full text-xs text-left">
                      <thead className="bg-slate-950 text-slate-400">
                        <tr>
                          <th className="px-3 py-2 font-medium">Endpoint</th>
                          <th className="px-3 py-2 font-medium text-right">RPS</th>
                          <th className="px-3 py-2 font-medium text-right">P95 (ms)</th>
                        </tr>
                      </thead>
                      <tbody className="divide-y divide-slate-800/80 bg-slate-950/40 font-mono">
                        {windowData.monitored_endpoints.map((ep) => (
                          <tr key={ep.endpoint}>
                            <td className="px-3 py-2 text-slate-200">{ep.endpoint}</td>
                            <td className="px-3 py-2 text-right text-emerald-300">{ep.rps.toFixed(1)}</td>
                            <td className="px-3 py-2 text-right text-cyan-300">{ep.p95_ms.toFixed(1)}</td>
                          </tr>
                        ))}
                      </tbody>
                    </table>
                  </div>
                )}
              </div>
            </>
          )}
        </div>

        {/* Card B: Measured Target Store & Inventory Guardrail State */}
        <div className="bg-slate-900/50 border border-indigo-900/40 rounded-2xl p-6 space-y-5 relative overflow-hidden">
          <div className="absolute top-0 right-0 px-3 py-1 bg-indigo-500/10 border-b border-l border-indigo-500/30 text-indigo-300 text-[10px] font-mono font-semibold rounded-bl-lg">
            MEASURED · /api/inventory/status
          </div>

          <div className="pr-44">
            <h2 className="text-lg font-bold text-white flex items-center gap-2">
              <Server className="w-5 h-5 text-indigo-400" />
              Target Store &amp; Inventory
            </h2>
            <p className="text-xs text-slate-400 mt-1">
              Live state from Go <code className="text-slate-300">target-store-service</code>
            </p>
          </div>

          {!storeData ? (
            <div className="p-4 rounded-xl bg-slate-950/60 border border-slate-800 text-xs text-slate-400">
              {store?.error || 'Waiting for target-store-service connection...'}
            </div>
          ) : (
            <>
              <div className="flex flex-wrap items-center justify-between gap-2 p-3 rounded-xl bg-slate-950/70 border border-slate-800 text-xs">
                <div>
                  <span className="font-semibold text-white">{storeData.name}</span>
                  <span className="ml-2 font-mono text-indigo-300">{storeData.sku}</span>
                </div>
                <span className="font-mono text-[11px] text-slate-400">
                  instance: <strong className="text-slate-200">{storeData.instance_id}</strong>
                </span>
              </div>

              {/* Stacked Stock Bar */}
              <div className="space-y-2">
                <div className="flex flex-wrap items-center justify-between gap-2 text-[11px] font-mono">
                  <span className="text-emerald-300">Available: {storeData.available_stock}</span>
                  <span className="text-amber-300">Locked Buffer: {storeData.locked_stock}</span>
                  <span className="text-cyan-300">Sold: {storeData.sold_stock}</span>
                  <span className="text-slate-400">Total: {storeData.total_stock}</span>
                </div>
                <div className="w-full h-3 rounded-full bg-slate-800 overflow-hidden flex">
                  <div className="bg-emerald-500 transition-all" style={{ width: `${availPct}%` }} />
                  <div className="bg-amber-500 transition-all" style={{ width: `${lockedPct}%` }} />
                  <div className="bg-cyan-500 transition-all" style={{ width: `${soldPct}%` }} />
                </div>
              </div>

              <div className="grid grid-cols-2 sm:grid-cols-3 gap-3">
                <MetricTile label="Checkouts Attempted" value={String(storeData.total_checkouts_attempted)} />
                <MetricTile label="Successful Orders" value={String(storeData.successful_checkouts)} highlight="emerald" />
                <MetricTile
                  label="Measured 503s"
                  value={String(storeData.failed_checkouts_503)}
                  highlight={storeData.failed_checkouts_503 > 0 ? 'rose' : 'default'}
                />
                <MetricTile
                  label="Oversell Prevented"
                  value={String(storeData.oversell_attempts)}
                  highlight={storeData.oversell_attempts > 0 ? 'amber' : 'default'}
                />
                <MetricTile
                  label="Concurrency"
                  value={`${storeData.active_concurrency} / ${storeData.max_concurrency_limit}`}
                />
                <MetricTile label="Processing Delay" value={`${storeData.processing_delay_ms} ms`} />
              </div>

              <div className="p-3 rounded-xl bg-slate-950/60 border border-slate-800 space-y-2">
                <div className="flex items-center gap-1.5 text-xs font-semibold text-slate-300">
                  <Lock className="w-3.5 h-3.5 text-amber-400" />
                  Locked Marketplace Channels
                </div>
                {storeData.channels_locked.length === 0 ? (
                  <div className="text-xs text-slate-500">None locked</div>
                ) : (
                  <div className="flex flex-wrap gap-1.5">
                    {storeData.channels_locked.map((ch) => (
                      <span
                        key={ch}
                        className="px-2 py-0.5 rounded-full text-[11px] font-mono bg-amber-950/70 text-amber-300 border border-amber-700/50"
                      >
                        {ch}
                      </span>
                    ))}
                  </div>
                )}
              </div>
            </>
          )}
        </div>
      </div>

      {/* Compact Shadow / Guardrail Card in Live Mode */}
      {!isShadow && (
        <ShadowAgentCard shadow={shadow} shadowData={shadowData} signals={signals} compact />
      )}

      {/* Measured Telemetry Poll Log */}
      <div className="bg-slate-900/60 border border-slate-800 rounded-2xl p-5 space-y-3">
        <div className="flex items-center justify-between">
          <h3 className="text-sm font-bold text-white flex items-center gap-2">
            <Database className="w-4 h-4 text-emerald-400" />
            Measured Telemetry Poll Log
          </h3>
          <span className="text-[11px] font-mono text-slate-400">
            Showing {Math.min(15, history.length)} of {history.length} captured polls
          </span>
        </div>

        {history.length === 0 ? (
          <div className="p-4 rounded-xl bg-slate-950/50 border border-slate-800 text-xs text-slate-500">
            No measured snapshots recorded yet. Connect <code className="text-slate-300">telemetry-interceptor</code> to populate this log.
          </div>
        ) : (
          <div className="overflow-x-auto rounded-lg border border-slate-800 max-h-72 overflow-y-auto">
            <table className="w-full text-xs text-left">
              <thead className="bg-slate-950 text-slate-400 sticky top-0">
                <tr>
                  <th className="px-3 py-2 font-medium">UTC Time</th>
                  <th className="px-3 py-2 font-medium text-right">RPS</th>
                  <th className="px-3 py-2 font-medium text-right">ΔRPS</th>
                  <th className="px-3 py-2 font-medium text-right">P95 (ms)</th>
                  <th className="px-3 py-2 font-medium text-right">5xx %</th>
                  <th className="px-3 py-2 font-medium text-right">Instances</th>
                  <th className="px-3 py-2 font-medium text-right">Webhook Lag</th>
                  <th className="px-3 py-2 font-medium">Source</th>
                </tr>
              </thead>
              <tbody className="divide-y divide-slate-800/70 font-mono bg-slate-950/30">
                {history.slice(0, 15).map((row, idx) => (
                  <tr key={`${row.polledAt}-${idx}`}>
                    <td className="px-3 py-1.5 text-slate-300">{formatUtcShort(row.timestamp)}</td>
                    <td className="px-3 py-1.5 text-right text-emerald-300">{row.current_rps.toFixed(1)}</td>
                    <td className="px-3 py-1.5 text-right text-slate-300">
                      {row.delta_rps >= 0 ? '+' : ''}{row.delta_rps.toFixed(1)}
                    </td>
                    <td className="px-3 py-1.5 text-right text-cyan-300">{row.p95_latency_ms.toFixed(0)}</td>
                    <td className="px-3 py-1.5 text-right text-slate-200">{(row.error_rate_5xx * 100).toFixed(2)}%</td>
                    <td className="px-3 py-1.5 text-right text-slate-200">{row.active_instances}</td>
                    <td className="px-3 py-1.5 text-right text-amber-300">{row.marketplace_webhook_lag_ms.toFixed(0)} ms</td>
                    <td className="px-3 py-1.5">
                      <span className="px-1.5 py-0.5 rounded bg-emerald-950/70 border border-emerald-700/50 text-emerald-300 text-[10px]">
                        MEASURED
                      </span>
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        )}
      </div>
      </>
      )}
    </div>
  );
}

function MetricTile({ label, value, sub, highlight = 'default' }) {
  const valueClass =
    highlight === 'emerald'
      ? 'text-emerald-300'
      : highlight === 'amber'
        ? 'text-amber-300'
        : highlight === 'rose'
          ? 'text-rose-400'
          : 'text-white';

  return (
    <div className="bg-slate-950/60 border border-slate-800 p-3 rounded-xl">
      <div className="text-[11px] text-slate-400">{label}</div>
      <div className={`text-xl font-bold font-mono mt-1 ${valueClass}`}>{value}</div>
      {sub && <div className="text-[10px] font-mono text-slate-500 mt-0.5">{sub}</div>}
    </div>
  );
}

function ShadowAgentCard({ shadow, shadowData, signals, compact = false }) {
  const connected = shadow?.status === 'connected' && Boolean(shadowData);

  return (
    <div className="bg-slate-900/50 border border-cyan-900/45 rounded-2xl p-6 space-y-4 relative overflow-hidden">
      <div className="absolute top-0 right-0 px-3 py-1 bg-cyan-500/10 border-b border-l border-cyan-500/30 text-cyan-300 text-[10px] font-mono font-semibold rounded-bl-lg">
        {connected ? 'MEASURED / AGENT' : 'RULE CHECK ONLY (NOT ACTUATING)'}
      </div>

      <div className="pr-52">
        <h2 className="text-lg font-bold text-white flex items-center gap-2">
          <Eye className="w-5 h-5 text-cyan-400" />
          {compact ? 'Deterministic Guardrails & Shadow Decision' : 'Shadow Mode Counterfactuals & Guardrails'}
        </h2>
        <p className="text-xs text-slate-400 mt-1">
          Non-negotiable bounds: <code className="text-slate-300">min_instances 1..15</code> ·{' '}
          <code className="text-slate-300">max_instances &lt;= 30</code> ·{' '}
          <code className="text-slate-300">confidence &gt;= 0.85</code> ·{' '}
          <code className="text-slate-300">watchdog &lt;= 2000ms</code>
        </p>
      </div>

      {connected ? (
        <div className="space-y-4">
          <div className="grid grid-cols-2 sm:grid-cols-4 gap-3">
            <MetricTile
              label="Surge Detected"
              value={shadowData.surge_detected ? 'YES' : 'NO'}
              sub={`Schema: ${shadowData.schema_version}`}
              highlight={shadowData.surge_detected ? 'amber' : 'emerald'}
            />
            <MetricTile
              label="Confidence Score"
              value={shadowData.confidence_score.toFixed(2)}
              sub={shadowData.meets_confidence_gate ? 'Gate PASSED (>=0.85)' : 'Gate HELD (<0.85)'}
              highlight={shadowData.meets_confidence_gate ? 'emerald' : 'amber'}
            />
            <MetricTile
              label="Recommended Min"
              value={String(shadowData.recommended_min_instances)}
              sub={
                shadowData.within_instance_bounds
                  ? 'Within [1..15] clamp'
                  : `Clamped to ${shadowData.clamped_min_instances}`
              }
              highlight={shadowData.within_instance_bounds ? 'emerald' : 'rose'}
            />
            <MetricTile
              label="Decision Latency"
              value={shadowData.decision_latency_ms !== null ? `${shadowData.decision_latency_ms.toFixed(0)} ms` : '—'}
              sub={shadowData.watchdog_status || 'Watchdog SLA: 2000ms'}
              highlight={shadowData.within_watchdog_budget === false ? 'rose' : 'default'}
            />
          </div>

          {(shadowData.prevented_503s !== null ||
            shadowData.estimated_latency_delta_ms !== null ||
            shadowData.compute_cost_delta_usd !== null) && (
            <div className="grid grid-cols-1 sm:grid-cols-3 gap-3">
              <MetricTile
                label="Counterfactual 503s Prevented"
                value={shadowData.prevented_503s !== null ? String(shadowData.prevented_503s) : '—'}
                highlight="emerald"
              />
              <MetricTile
                label="Estimated Latency Delta"
                value={
                  shadowData.estimated_latency_delta_ms !== null
                    ? `${shadowData.estimated_latency_delta_ms.toFixed(0)} ms`
                    : '—'
                }
              />
              <MetricTile
                label="Compute Cost Delta"
                value={
                  shadowData.compute_cost_delta_usd !== null
                    ? `$${shadowData.compute_cost_delta_usd.toFixed(4)}`
                    : '—'
                }
              />
            </div>
          )}

          <div className="p-3 rounded-xl bg-slate-950/70 border border-slate-800 text-xs space-y-1.5">
            <div className="flex flex-wrap items-center justify-between gap-2">
              <span className="font-semibold text-cyan-300 flex items-center gap-1.5">
                {shadowData.failsafe_active ? (
                  <AlertTriangle className="w-3.5 h-3.5 text-amber-400" />
                ) : (
                  <CheckCircle2 className="w-3.5 h-3.5 text-emerald-400" />
                )}
                {shadowData.failsafe_active ? 'FAILSAFE_ENGAGED: Native Autoscaler Active' : 'Agent Reasoning'}
              </span>
              {shadowData.lock_external_inventory && (
                <span className="px-2 py-0.5 rounded bg-amber-950/70 border border-amber-700/50 text-amber-300 font-mono text-[10px]">
                  LOCK: [{shadowData.lock_channels.join(', ') || 'default'}]
                </span>
              )}
            </div>
            <p className="text-slate-300 leading-relaxed">{shadowData.reasoning || 'No reasoning text provided.'}</p>
          </div>
        </div>
      ) : (
        <div className="p-4 rounded-xl bg-slate-950/70 border border-slate-800 text-xs space-y-1.5">
          <div className="font-semibold text-cyan-200 flex items-center gap-2">
            <Layers className="w-4 h-4 text-cyan-400" />
            Agent / Shadow Endpoint Not Connected
          </div>
          <p className="text-slate-400 leading-relaxed">
            {shadow?.status === 'unconfigured'
              ? 'No Agent / Shadow URL configured. Once MY-03 (v2 contracts) and MY-06 (agent-core/shadow_mode.py) expose GET /shadow/latest, enter the URL under Endpoints to display verified counterfactuals.'
              : shadow?.error || 'Agent / Shadow endpoint returned an unexpected response.'}
          </p>
        </div>
      )}

      {/* Read-Only Guardrail Signal Checks (strictly from real measured window) */}
      <div className="space-y-2">
        <div className="flex items-center justify-between text-xs">
          <span className="font-semibold text-slate-300 flex items-center gap-1.5">
            <ShieldCheck className="w-3.5 h-3.5 text-cyan-400" />
            Read-Only Guardrail Rule Checks (telemetry-inventory-guard)
          </span>
          <span className="text-[10px] font-mono text-slate-400">
            {signals.lockRecommended ? 'LOCK RULE WOULD TRIGGER' : signals.hasWindow ? 'WITHIN BOUNDS' : 'AWAITING DATA'}
          </span>
        </div>
        <div className="grid grid-cols-1 md:grid-cols-3 gap-2.5">
          <RuleRow
            label="Webhook Lag > 500ms"
            detail="Triggers safety stock lock"
            triggered={signals.webhookLagBreached}
            available={signals.hasWindow}
          />
          <RuleRow
            label="Checkout 5xx > 3%"
            detail="High contention error signal"
            triggered={signals.errorRateBreached}
            available={signals.hasWindow}
          />
          <RuleRow
            label="ΔRPS > 30 & Stock < 50"
            detail="Rapid depletion protection"
            triggered={signals.lowStockVelocityBreached}
            available={signals.hasWindow && signals.hasStore}
          />
        </div>
      </div>
    </div>
  );
}
