import React, { useState, useRef } from 'react';
import {
  FileText,
  Download,
  Printer,
  Upload,
  RefreshCw,
  ShieldCheck,
  AlertTriangle,
  CheckCircle2,
  Sliders,
  Trash2,
  RotateCcw,
  Filter
} from 'lucide-react';
import {
  REPORT_PROVENANCE,
  buildShadowReportFromSession,
  normalizeShadowReport,
  serializeShadowReportJSON,
  buildPrintableExecutiveHTML
} from '../contracts/shadowReport.js';
import { fetchShadowReport } from '../services/telemetryClient.js';

const PILOT_META_STORAGE_KEY = 'pulseguard_shadow_pilot_meta_v1';

function loadPilotMeta() {
  const defaults = {
    customer_name: '',
    service_name: 'target-store-service',
    environment: 'staging',
    region: 'asia-south1',
    notes: ''
  };
  try {
    const raw = localStorage.getItem(PILOT_META_STORAGE_KEY);
    if (!raw) return defaults;
    const parsed = JSON.parse(raw);
    return {
      customer_name: typeof parsed.customer_name === 'string' ? parsed.customer_name : '',
      service_name: typeof parsed.service_name === 'string' ? parsed.service_name : defaults.service_name,
      environment: typeof parsed.environment === 'string' ? parsed.environment : defaults.environment,
      region: typeof parsed.region === 'string' ? parsed.region : defaults.region,
      notes: typeof parsed.notes === 'string' ? parsed.notes : ''
    };
  } catch {
    return defaults;
  }
}

function fmtShortTime(iso) {
  if (!iso) return '—';
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return iso;
  return d.toISOString().slice(11, 19) + 'Z';
}

function provenanceBadgeStyle(provenance) {
  if (provenance === REPORT_PROVENANCE.AGENT_REPORT_API) {
    return 'bg-emerald-950/80 text-emerald-300 border-emerald-700/60';
  }
  if (provenance === REPORT_PROVENANCE.IMPORTED_JSON) {
    return 'bg-indigo-950/80 text-indigo-300 border-indigo-700/60';
  }
  return 'bg-cyan-950/80 text-cyan-300 border-cyan-700/60';
}

function ComplianceChip({ label, detail, status }) {
  const isPass = status === true;
  const isFail = status === false;
  const classes = isPass
    ? 'bg-emerald-950/50 border-emerald-700/50 text-emerald-200'
    : isFail
      ? 'bg-amber-950/50 border-amber-600/60 text-amber-200'
      : 'bg-slate-950/60 border-slate-800 text-slate-400';

  return (
    <div className={`p-3 rounded-xl border text-xs space-y-1 ${classes}`}>
      <div className="flex items-center justify-between gap-2">
        <span className="font-semibold">{label}</span>
        {isPass ? (
          <CheckCircle2 className="w-4 h-4 text-emerald-400 shrink-0" />
        ) : isFail ? (
          <AlertTriangle className="w-4 h-4 text-amber-400 shrink-0" />
        ) : (
          <span className="text-[10px] font-mono px-1.5 py-0.5 rounded bg-slate-900 border border-slate-700">
            NO DATA
          </span>
        )}
      </div>
      <div className="text-[11px] opacity-80">{detail}</div>
    </div>
  );
}

export default function ShadowReportPanel({ sessionEntries = [], agentUrl = '', onClearSession }) {
  const [pilotMeta, setPilotMeta] = useState(loadPilotMeta);
  const [showMeta, setShowMeta] = useState(false);
  const [externalReport, setExternalReport] = useState(null); // { sourceLabel, report }
  const [filterMode, setFilterMode] = useState('all'); // 'all' | 'triggers'
  const [isFetching, setIsFetching] = useState(false);
  const [statusMessage, setStatusMessage] = useState(null); // { kind: 'ok'|'error', text }
  const fileInputRef = useRef(null);

  const activeReport = externalReport
    ? externalReport.report
    : buildShadowReportFromSession(sessionEntries, pilotMeta, REPORT_PROVENANCE.LIVE_CAPTURED);

  const sum = activeReport.summary;
  const win = activeReport.observation_window;
  const gc = activeReport.guardrail_compliance;

  const displayedEvents =
    filterMode === 'triggers'
      ? activeReport.events.filter((ev) => ev.action_required || ev.lock_recommended || ev.failsafe_active)
      : activeReport.events;

  const updateMetaField = (key, value) => {
    setPilotMeta((prev) => {
      const next = { ...prev, [key]: value };
      try {
        localStorage.setItem(PILOT_META_STORAGE_KEY, JSON.stringify(next));
      } catch {
        // Ignore storage errors
      }
      return next;
    });
  };

  const handleFetchAgentReport = async () => {
    if (!agentUrl) {
      setStatusMessage({
        kind: 'error',
        text: 'Configure an Agent / Shadow Base URL under Endpoints before fetching /shadow/report.'
      });
      return;
    }
    setIsFetching(true);
    setStatusMessage(null);
    try {
      const res = await fetchShadowReport(agentUrl);
      if (res.status === 'connected' && res.data) {
        setExternalReport({
          sourceLabel: `${agentUrl}/shadow/report`,
          report: res.data
        });
        setStatusMessage({
          kind: 'ok',
          text: `Loaded Shadow Report (${res.data.events.length} events) from ${agentUrl}/shadow/report in ${res.latencyMs}ms.`
        });
      } else {
        setStatusMessage({
          kind: 'error',
          text: res.error || `Unable to load report from ${agentUrl}/shadow/report (${res.status}).`
        });
      }
    } finally {
      setIsFetching(false);
    }
  };

  const handleImportFile = async (event) => {
    const file = event.target.files?.[0];
    event.target.value = '';
    if (!file) return;

    try {
      const text = await file.text();
      const parsed = JSON.parse(text);
      const normalized = normalizeShadowReport(parsed, REPORT_PROVENANCE.IMPORTED_JSON);
      if (!normalized) {
        setStatusMessage({
          kind: 'error',
          text: `File "${file.name}" does not match the Shadow Report or decision-array JSON schema.`
        });
        return;
      }
      setExternalReport({
        sourceLabel: file.name,
        report: normalized
      });
      setStatusMessage({
        kind: 'ok',
        text: `Imported "${file.name}" (${normalized.events.length} events).`
      });
    } catch (err) {
      setStatusMessage({
        kind: 'error',
        text: `Failed to parse "${file.name}": ${err?.message || 'Invalid JSON'}`
      });
    }
  };

  const handleExportJSON = () => {
    const payload = serializeShadowReportJSON(activeReport);
    const blob = new Blob([payload], { type: 'application/json;charset=utf-8' });
    const url = URL.createObjectURL(blob);
    const a = document.createElement('a');
    a.href = url;
    a.download = `${activeReport.report_id}.json`;
    document.body.appendChild(a);
    a.click();
    document.body.removeChild(a);
    URL.revokeObjectURL(url);
  };

  const handleExportPDF = () => {
    const html = buildPrintableExecutiveHTML(activeReport);
    const iframe = document.createElement('iframe');
    iframe.setAttribute('aria-hidden', 'true');
    iframe.style.position = 'fixed';
    iframe.style.right = '0';
    iframe.style.bottom = '0';
    iframe.style.width = '0';
    iframe.style.height = '0';
    iframe.style.border = '0';
    document.body.appendChild(iframe);

    const doc = iframe.contentDocument || iframe.contentWindow?.document;
    if (!doc || !iframe.contentWindow) {
      document.body.removeChild(iframe);
      const winRef = window.open('', '_blank', 'width=960,height=720');
      if (winRef) {
        winRef.document.open();
        winRef.document.write(html);
        winRef.document.close();
        winRef.focus();
        winRef.print();
      }
      return;
    }

    doc.open();
    doc.write(html);
    doc.close();
    setTimeout(() => {
      try {
        iframe.contentWindow.focus();
        iframe.contentWindow.print();
      } finally {
        setTimeout(() => {
          if (iframe.parentNode) {
            iframe.parentNode.removeChild(iframe);
          }
        }, 1500);
      }
    }, 150);
  };

  return (
    <div className="space-y-5">
      {/* Action & Provenance Bar */}
      <div className="no-print bg-slate-900/80 border border-cyan-900/40 rounded-xl p-4 space-y-3">
        <div className="flex flex-wrap items-center justify-between gap-3">
          <div className="flex flex-wrap items-center gap-2">
            <span className={`px-2.5 py-1 rounded-full text-[11px] font-mono font-semibold border ${provenanceBadgeStyle(activeReport.data_provenance)}`}>
              PROVENANCE: {activeReport.data_provenance}
            </span>
            <span className="text-xs font-mono text-slate-400">
              {activeReport.report_id} · {win.total_polls} polls · {win.duration_sec}s
            </span>
            {externalReport && (
              <button
                type="button"
                onClick={() => {
                  setExternalReport(null);
                  setStatusMessage(null);
                }}
                className="flex items-center gap-1 px-2 py-0.5 rounded-full text-[11px] border border-slate-700 text-slate-300 hover:bg-slate-800 transition"
              >
                <RotateCcw className="w-3 h-3" />
                Return to Live Session
              </button>
            )}
          </div>

          <div className="flex flex-wrap items-center gap-2">
            <button
              type="button"
              onClick={() => setShowMeta((s) => !s)}
              className={`flex items-center gap-1.5 px-3 py-1.5 rounded-lg border text-xs transition ${
                showMeta
                  ? 'border-cyan-500 bg-cyan-950/50 text-cyan-200'
                  : 'border-slate-700 bg-slate-950 hover:bg-slate-800 text-slate-200'
              }`}
            >
              <Sliders className="w-3.5 h-3.5" />
              Pilot Details
            </button>

            <button
              type="button"
              onClick={handleFetchAgentReport}
              disabled={isFetching}
              className="flex items-center gap-1.5 px-3 py-1.5 rounded-lg border border-slate-700 bg-slate-950 hover:bg-slate-800 text-xs text-slate-200 disabled:opacity-50 transition"
              title="Fetch aggregate report from agent-core GET /shadow/report (MY-06)"
            >
              <RefreshCw className={`w-3.5 h-3.5 ${isFetching ? 'animate-spin' : ''}`} />
              Fetch /shadow/report
            </button>

            <input
              ref={fileInputRef}
              type="file"
              accept=".json,application/json"
              onChange={handleImportFile}
              className="hidden"
            />
            <button
              type="button"
              onClick={() => fileInputRef.current?.click()}
              className="flex items-center gap-1.5 px-3 py-1.5 rounded-lg border border-slate-700 bg-slate-950 hover:bg-slate-800 text-xs text-slate-200 transition"
            >
              <Upload className="w-3.5 h-3.5" />
              Import JSON
            </button>

            <button
              type="button"
              onClick={handleExportJSON}
              className="flex items-center gap-1.5 px-3 py-1.5 rounded-lg bg-cyan-700 hover:bg-cyan-600 text-xs font-semibold text-white transition"
            >
              <Download className="w-3.5 h-3.5" />
              Export JSON
            </button>

            <button
              type="button"
              onClick={handleExportPDF}
              className="flex items-center gap-1.5 px-3 py-1.5 rounded-lg bg-emerald-600 hover:bg-emerald-500 text-xs font-semibold text-white transition"
            >
              <Printer className="w-3.5 h-3.5" />
              Export PDF / Print
            </button>

            {!externalReport && onClearSession && sessionEntries.length > 0 && (
              <button
                type="button"
                onClick={onClearSession}
                className="p-1.5 rounded-lg border border-slate-700 bg-slate-950 hover:bg-slate-800 text-slate-300 transition"
                title="Clear captured shadow session"
              >
                <Trash2 className="w-3.5 h-3.5" />
              </button>
            )}
          </div>
        </div>

        {/* Pilot Metadata Form */}
        {showMeta && (
          <div className="pt-3 border-t border-slate-800 grid grid-cols-1 sm:grid-cols-2 lg:grid-cols-4 gap-3 text-xs">
            <label className="space-y-1">
              <span className="text-slate-400">Customer / Partner Name</span>
              <input
                type="text"
                value={pilotMeta.customer_name}
                onChange={(e) => updateMetaField('customer_name', e.target.value)}
                placeholder="e.g. Acme D2C Retail"
                className="w-full bg-slate-950 border border-slate-700 rounded-lg px-2.5 py-1.5 text-slate-100 focus:outline-none focus:border-cyan-500"
              />
            </label>
            <label className="space-y-1">
              <span className="text-slate-400">Protected Service</span>
              <input
                type="text"
                value={pilotMeta.service_name}
                onChange={(e) => updateMetaField('service_name', e.target.value)}
                className="w-full bg-slate-950 border border-slate-700 rounded-lg px-2.5 py-1.5 font-mono text-slate-100 focus:outline-none focus:border-cyan-500"
              />
            </label>
            <label className="space-y-1">
              <span className="text-slate-400">Environment</span>
              <input
                type="text"
                value={pilotMeta.environment}
                onChange={(e) => updateMetaField('environment', e.target.value)}
                className="w-full bg-slate-950 border border-slate-700 rounded-lg px-2.5 py-1.5 font-mono text-slate-100 focus:outline-none focus:border-cyan-500"
              />
            </label>
            <label className="space-y-1">
              <span className="text-slate-400">Region</span>
              <input
                type="text"
                value={pilotMeta.region}
                onChange={(e) => updateMetaField('region', e.target.value)}
                className="w-full bg-slate-950 border border-slate-700 rounded-lg px-2.5 py-1.5 font-mono text-slate-100 focus:outline-none focus:border-cyan-500"
              />
            </label>
            <label className="space-y-1 sm:col-span-2 lg:col-span-4">
              <span className="text-slate-400">Executive Notes (included in JSON &amp; PDF exports)</span>
              <input
                type="text"
                value={pilotMeta.notes}
                onChange={(e) => updateMetaField('notes', e.target.value)}
                placeholder="Observed during evening flash-sale staging replay..."
                className="w-full bg-slate-950 border border-slate-700 rounded-lg px-2.5 py-1.5 text-slate-100 focus:outline-none focus:border-cyan-500"
              />
            </label>
          </div>
        )}

        {statusMessage && (
          <div
            className={`px-3 py-2 rounded-lg border text-xs ${
              statusMessage.kind === 'ok'
                ? 'bg-emerald-950/50 border-emerald-700/50 text-emerald-200'
                : 'bg-rose-950/50 border-rose-700/50 text-rose-200'
            }`}
          >
            {statusMessage.text}
          </div>
        )}
      </div>

      {/* Empty State — Zero Fabricated Metrics */}
      {activeReport.events.length === 0 ? (
        <div className="bg-slate-900/50 border border-slate-800 rounded-2xl p-8 text-center space-y-3">
          <span className="inline-flex p-3 rounded-xl bg-cyan-500/10 border border-cyan-500/30 text-cyan-400">
            <FileText className="w-6 h-6" />
          </span>
          <h3 className="text-base font-bold text-white">No Shadow Observations Captured Yet</h3>
          <p className="text-xs text-slate-400 max-w-xl mx-auto leading-relaxed">
            Shadow Mode Executive Reports never fabricate metrics. Connect <code className="text-slate-300">telemetry-interceptor</code> / <code className="text-slate-300">target-store-service</code> to accumulate live polls automatically, click <strong>Fetch /shadow/report</strong> once <code className="text-slate-300">agent-core</code> (<code className="text-slate-300">MY-06</code>) is running, or <strong>Import JSON</strong> from a saved pilot audit.
          </p>
        </div>
      ) : (
        <>
          {/* Executive KPI Grid */}
          <div className="grid grid-cols-1 sm:grid-cols-2 lg:grid-cols-4 gap-4">
            <div className="bg-slate-900/60 border border-emerald-900/40 rounded-xl p-4 space-y-1">
              <div className="text-[11px] text-slate-400 font-medium">Counterfactual 503s Prevented</div>
              <div className="text-2xl font-bold font-mono text-emerald-300">
                {sum.counterfactual_503s_prevented !== null ? sum.counterfactual_503s_prevented : '—'}
              </div>
              <div className="text-[10px] font-mono text-slate-500">
                {sum.counterfactual_503s_prevented !== null
                  ? `Measured 503s observed: ${sum.observed_503_errors ?? '—'}`
                  : 'Awaiting agent-core MY-06 counterfactuals'}
              </div>
            </div>

            <div className="bg-slate-900/60 border border-cyan-900/40 rounded-xl p-4 space-y-1">
              <div className="text-[11px] text-slate-400 font-medium">Avg Latency Delta</div>
              <div className="text-2xl font-bold font-mono text-cyan-300">
                {sum.avg_latency_delta_ms !== null ? `${sum.avg_latency_delta_ms.toFixed(1)} ms` : '—'}
              </div>
              <div className="text-[10px] font-mono text-slate-500">
                Peak observed P95: {sum.peak_observed_p95_ms !== null ? `${sum.peak_observed_p95_ms.toFixed(0)} ms` : '—'}
              </div>
            </div>

            <div className="bg-slate-900/60 border border-indigo-900/40 rounded-xl p-4 space-y-1">
              <div className="text-[11px] text-slate-400 font-medium">Net Compute Cost Delta</div>
              <div className="text-2xl font-bold font-mono text-indigo-300">
                {sum.net_compute_cost_delta_usd !== null ? `$${sum.net_compute_cost_delta_usd.toFixed(4)}` : '—'}
              </div>
              <div className="text-[10px] font-mono text-slate-500">
                Peak observed RPS: {sum.peak_observed_rps !== null ? `${sum.peak_observed_rps.toFixed(1)} RPS` : '—'}
              </div>
            </div>

            <div className="bg-slate-900/60 border border-amber-900/40 rounded-xl p-4 space-y-1">
              <div className="text-[11px] text-slate-400 font-medium">Pre-Scale / Lock Triggers</div>
              <div className="text-2xl font-bold font-mono text-amber-300">
                {sum.pre_scale_recommendations_count} / {sum.inventory_locks_recommended_count}
              </div>
              <div className="text-[10px] font-mono text-slate-500">
                Oversells prevented (meas.): {sum.oversells_prevented_measured ?? '—'}
              </div>
            </div>
          </div>

          {/* Deterministic Guardrail Compliance Audit */}
          <div className="bg-slate-900/50 border border-slate-800 rounded-2xl p-5 space-y-3">
            <div className="flex items-center justify-between gap-2">
              <h3 className="text-sm font-bold text-white flex items-center gap-2">
                <ShieldCheck className="w-4 h-4 text-emerald-400" />
                Deterministic Guardrail Compliance (GEMINI.md)
              </h3>
              <span className="text-[11px] font-mono text-slate-400">
                {win.agent_decisions_count} agent decision(s) audited
              </span>
            </div>

            <div className="grid grid-cols-1 sm:grid-cols-2 lg:grid-cols-4 gap-3">
              <ComplianceChip
                label={`Instance Clamp [${gc.min_instances_bounds}]`}
                detail={`Hard max ceiling <= ${gc.max_instances_ceiling}`}
                status={gc.all_within_instance_bounds}
              />
              <ComplianceChip
                label={`Confidence Gate >= ${gc.confidence_threshold}`}
                detail="No low-confidence scale actions"
                status={gc.confidence_gate_respected}
              />
              <ComplianceChip
                label={`Watchdog SLA <= ${gc.watchdog_budget_ms}ms`}
                detail={`Max: ${gc.max_decision_latency_ms !== null ? `${gc.max_decision_latency_ms}ms` : '—'} · Breaches: ${gc.watchdog_sla_breaches}`}
                status={win.agent_decisions_count > 0 ? gc.watchdog_sla_breaches === 0 : null}
              />
              <ComplianceChip
                label="Passive Read-Only"
                detail="Zero live Cloud Run mutations"
                status={gc.passive_read_only}
              />
            </div>
          </div>

          {/* Auditable Counterfactual Timeline Table */}
          <div className="bg-slate-900/60 border border-slate-800 rounded-2xl p-5 space-y-3">
            <div className="flex flex-wrap items-center justify-between gap-2">
              <h3 className="text-sm font-bold text-white flex items-center gap-2">
                <FileText className="w-4 h-4 text-cyan-400" />
                Auditable Observation &amp; Counterfactual Log
              </h3>

              <div className="no-print flex items-center gap-1.5 text-xs">
                <Filter className="w-3.5 h-3.5 text-slate-400" />
                <button
                  type="button"
                  onClick={() => setFilterMode('all')}
                  className={`px-2.5 py-1 rounded-md border font-mono text-[11px] transition ${
                    filterMode === 'all'
                      ? 'bg-cyan-600/20 border-cyan-500 text-cyan-200'
                      : 'border-slate-700 text-slate-400 hover:text-white'
                  }`}
                >
                  All ({activeReport.events.length})
                </button>
                <button
                  type="button"
                  onClick={() => setFilterMode('triggers')}
                  className={`px-2.5 py-1 rounded-md border font-mono text-[11px] transition ${
                    filterMode === 'triggers'
                      ? 'bg-amber-600/20 border-amber-500 text-amber-200'
                      : 'border-slate-700 text-slate-400 hover:text-white'
                  }`}
                >
                  Triggers Only
                </button>
              </div>
            </div>

            {displayedEvents.length === 0 ? (
              <div className="p-4 rounded-xl bg-slate-950/50 border border-slate-800 text-xs text-slate-500">
                No trigger events match the current filter.
              </div>
            ) : (
              <div className="overflow-x-auto rounded-lg border border-slate-800 max-h-96 overflow-y-auto">
                <table className="w-full text-xs text-left">
                  <thead className="bg-slate-950 text-slate-400 sticky top-0">
                    <tr>
                      <th className="px-3 py-2 font-medium">UTC Time</th>
                      <th className="px-3 py-2 font-medium text-right">RPS</th>
                      <th className="px-3 py-2 font-medium text-right">P95</th>
                      <th className="px-3 py-2 font-medium text-right">Native → Rec</th>
                      <th className="px-3 py-2 font-medium text-right">Conf</th>
                      <th className="px-3 py-2 font-medium text-right">503 Prev.</th>
                      <th className="px-3 py-2 font-medium text-right">Cost Δ</th>
                      <th className="px-3 py-2 font-medium">Lock</th>
                      <th className="px-3 py-2 font-medium">Reasoning</th>
                    </tr>
                  </thead>
                  <tbody className="divide-y divide-slate-800/70 font-mono bg-slate-950/30">
                    {displayedEvents.map((ev, idx) => (
                      <tr key={`${ev.timestamp}-${idx}`}>
                        <td className="px-3 py-2 text-slate-300 whitespace-nowrap">{fmtShortTime(ev.timestamp)}</td>
                        <td className="px-3 py-2 text-right text-emerald-300 whitespace-nowrap">
                          {ev.observed_rps !== null ? ev.observed_rps.toFixed(1) : '—'}
                        </td>
                        <td className="px-3 py-2 text-right text-cyan-300 whitespace-nowrap">
                          {ev.observed_p95_ms !== null ? `${ev.observed_p95_ms.toFixed(0)} ms` : '—'}
                        </td>
                        <td className="px-3 py-2 text-right text-slate-200 whitespace-nowrap">
                          {ev.native_instances ?? '—'} → {ev.recommended_min_instances ?? '—'}
                        </td>
                        <td className="px-3 py-2 text-right text-slate-200 whitespace-nowrap">
                          {ev.confidence_score !== null ? ev.confidence_score.toFixed(2) : '—'}
                        </td>
                        <td className="px-3 py-2 text-right text-emerald-300 whitespace-nowrap">
                          {ev.prevented_503s !== null ? ev.prevented_503s : '—'}
                        </td>
                        <td className="px-3 py-2 text-right text-indigo-300 whitespace-nowrap">
                          {ev.compute_cost_delta_usd !== null ? `$${ev.compute_cost_delta_usd.toFixed(4)}` : '—'}
                        </td>
                        <td className="px-3 py-2 whitespace-nowrap">
                          {ev.lock_channels.length > 0 ? (
                            <span className="px-1.5 py-0.5 rounded bg-amber-950/70 border border-amber-700/50 text-amber-300 text-[10px]">
                              {ev.lock_channels.join(', ')}
                            </span>
                          ) : ev.lock_recommended ? (
                            <span className="px-1.5 py-0.5 rounded bg-amber-950/70 border border-amber-700/50 text-amber-300 text-[10px]">
                              RULE
                            </span>
                          ) : (
                            <span className="text-slate-500">—</span>
                          )}
                        </td>
                        <td className="px-3 py-2 font-sans text-slate-300 min-w-[180px] max-w-xs break-words">
                          {ev.reasoning || (ev.failsafe_active ? 'FAILSAFE_ENGAGED: Native Autoscaler Active' : '—')}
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
