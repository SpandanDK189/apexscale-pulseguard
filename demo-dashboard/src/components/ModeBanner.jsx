import React from 'react';
import { Radio, Eye, FlaskConical, ShieldCheck, AlertTriangle, Info } from 'lucide-react';
import { DASHBOARD_MODES } from '../contracts/telemetrySchemas.js';

const MODE_CONFIG = {
  [DASHBOARD_MODES.LIVE]: {
    label: 'Live Telemetry',
    badge: 'MEASURED · LIVE',
    description:
      'Live Telemetry Mode — Displaying measured metrics from telemetry-interceptor and target-store-service. Zero simulated 503 counts or extrapolated ROI figures are shown.',
    activeTab: 'bg-emerald-600/20 text-emerald-200 border-emerald-500/60 shadow-sm shadow-emerald-900/40',
    badgeClass: 'bg-emerald-950 text-emerald-300 border-emerald-700/60',
    bannerClass: 'bg-emerald-950/35 border-emerald-700/45 text-emerald-200',
    Icon: Radio,
    BannerIcon: ShieldCheck
  },
  [DASHBOARD_MODES.SHADOW]: {
    label: 'Shadow Mode',
    badge: 'SHADOW · PASSIVE READ-ONLY',
    description:
      'Shadow Mode (Passive Observation) — Observes live production/staging telemetry without mutating scaling. Displays verified agent counterfactuals when connected to agent-core (v2 contract ready for MY-03 / MY-06).',
    activeTab: 'bg-cyan-600/20 text-cyan-200 border-cyan-500/60 shadow-sm shadow-cyan-900/40',
    badgeClass: 'bg-cyan-950 text-cyan-300 border-cyan-700/60',
    bannerClass: 'bg-cyan-950/35 border-cyan-700/45 text-cyan-200',
    Icon: Eye,
    BannerIcon: Info
  },
  [DASHBOARD_MODES.SIMULATION]: {
    label: 'Simulation Mode',
    badge: 'SIMULATED · SYNTHETIC DEMO',
    description:
      'SIMULATION MODE — Client-side synthetic traffic waves & illustrative financial projections. Numbers shown below are NOT measured production telemetry.',
    activeTab: 'bg-amber-600/20 text-amber-200 border-amber-500/60 shadow-sm shadow-amber-900/40',
    badgeClass: 'bg-amber-950 text-amber-300 border-amber-700/60',
    bannerClass: 'bg-amber-950/40 border-amber-600/50 text-amber-200',
    Icon: FlaskConical,
    BannerIcon: AlertTriangle
  }
};

export function getModeMeta(mode) {
  return MODE_CONFIG[mode] || MODE_CONFIG[DASHBOARD_MODES.LIVE];
}

export default function ModeBanner({ mode, onChangeMode }) {
  const active = getModeMeta(mode);
  const BannerIcon = active.BannerIcon;

  return (
    <div className="space-y-3">
      <div className="flex flex-wrap items-center justify-between gap-3 bg-slate-900/70 border border-slate-800 rounded-xl p-2">
        <div className="flex flex-wrap items-center gap-2" role="tablist" aria-label="Dashboard Data Mode">
          {[DASHBOARD_MODES.LIVE, DASHBOARD_MODES.SHADOW, DASHBOARD_MODES.SIMULATION].map((modeKey) => {
            const cfg = MODE_CONFIG[modeKey];
            const Icon = cfg.Icon;
            const isActive = mode === modeKey;
            return (
              <button
                key={modeKey}
                type="button"
                role="tab"
                aria-selected={isActive}
                onClick={() => onChangeMode(modeKey)}
                className={`flex items-center gap-2 px-3.5 py-2 rounded-lg text-xs font-semibold border transition ${
                  isActive
                    ? cfg.activeTab
                    : 'bg-transparent border-transparent text-slate-400 hover:text-slate-200 hover:bg-slate-800/70'
                }`}
              >
                <Icon className="w-3.5 h-3.5" />
                <span>{cfg.label}</span>
              </button>
            );
          })}
        </div>

        <span className={`px-2.5 py-1 rounded-full text-[11px] font-mono font-semibold border ${active.badgeClass}`}>
          {active.badge}
        </span>
      </div>

      <div className={`flex items-start gap-2.5 px-4 py-2.5 rounded-xl border text-xs leading-relaxed ${active.bannerClass}`}>
        <BannerIcon className="w-4 h-4 shrink-0 mt-0.5" />
        <span>{active.description}</span>
      </div>
    </div>
  );
}
