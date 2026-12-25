import React, { useState, useEffect } from 'react';
import { Zap } from 'lucide-react';
import { DASHBOARD_MODES, isValidDashboardMode } from './contracts/telemetrySchemas.js';
import ModeBanner, { getModeMeta } from './components/ModeBanner.jsx';
import LiveShadowView from './components/LiveShadowView.jsx';
import SimulationView from './components/SimulationView.jsx';

const MODE_STORAGE_KEY = 'pulseguard_dashboard_mode';

function resolveInitialMode() {
  try {
    const params = new URLSearchParams(window.location.search);
    const fromQuery = params.get('mode');
    if (isValidDashboardMode(fromQuery)) {
      return fromQuery;
    }
    const fromStorage = localStorage.getItem(MODE_STORAGE_KEY);
    if (isValidDashboardMode(fromStorage)) {
      return fromStorage;
    }
  } catch {
    // Ignore URL/storage access failures
  }
  return DASHBOARD_MODES.LIVE;
}

export default function App() {
  const [mode, setMode] = useState(resolveInitialMode);

  useEffect(() => {
    try {
      localStorage.setItem(MODE_STORAGE_KEY, mode);
      const url = new URL(window.location.href);
      url.searchParams.set('mode', mode);
      window.history.replaceState({}, '', url.toString());
    } catch {
      // Ignore history/storage failures
    }
  }, [mode]);

  const activeMeta = getModeMeta(mode);

  return (
    <div className="max-w-7xl mx-auto p-6 space-y-6">
      {/* Top Header */}
      <header className="flex flex-col md:flex-row md:items-center justify-between gap-4 border-b border-slate-800 pb-5">
        <div className="flex items-center gap-3">
          <span className="p-2 rounded-lg bg-indigo-500/10 border border-indigo-500/30 text-indigo-400">
            <Zap className="w-6 h-6" />
          </span>
          <div>
            <h1 className="text-2xl font-bold tracking-tight text-white flex flex-wrap items-center gap-2">
              PulseGuard
              <span className="text-xs font-semibold px-2 py-0.5 rounded bg-indigo-900/60 text-indigo-300 border border-indigo-700/50">
                ApexScale
              </span>
              <span className="text-xs font-mono font-medium px-2 py-0.5 rounded bg-slate-800 text-slate-300 border border-slate-700">
                SKU: PROD-FLASH-001
              </span>
            </h1>
            <p className="text-sm text-slate-400">
              Autonomous Multi-Cloud Resilience &amp; Marketplace Inventory Guardrail Agent
            </p>
          </div>
        </div>

        <div className="flex items-center gap-2">
          <span className={`px-3 py-1.5 rounded-full text-xs font-mono font-semibold border ${activeMeta.badgeClass}`}>
            {activeMeta.badge}
          </span>
        </div>
      </header>

      {/* Mode Switcher & Data Provenance Banner */}
      <ModeBanner mode={mode} onChangeMode={setMode} />

      {/* Strictly Separated Mode Views */}
      {mode === DASHBOARD_MODES.SIMULATION ? (
        <SimulationView />
      ) : (
        <LiveShadowView mode={mode} />
      )}
    </div>
  );
}
