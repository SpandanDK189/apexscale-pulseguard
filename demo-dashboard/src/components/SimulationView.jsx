import React, { useState, useEffect, useRef } from 'react';
import {
  Activity,
  ShieldAlert,
  ShieldCheck,
  Server,
  TrendingUp,
  AlertTriangle,
  RotateCcw,
  Play,
  Pause,
  Layers,
  DollarSign,
  Clock,
  Calendar,
  ArrowUpRight,
  Cloud,
  ShoppingBag,
  Building2,
  HelpCircle,
  X,
  ChevronRight,
  ChevronLeft,
  Sparkles,
  CheckCircle2
} from 'lucide-react';
import { getDefaultEndpoints } from '../services/telemetryClient.js';

function SimBadge({ label = 'SIMULATED' }) {
  return (
    <span className="px-2 py-0.5 rounded text-[10px] font-mono font-semibold bg-amber-950/80 text-amber-300 border border-amber-600/50">
      {label}
    </span>
  );
}

export default function SimulationView() {
  // Configurable Timer & Simulation State
  const [durationMinutes, setDurationMinutes] = useState(1);
  const [isRunning, setIsRunning] = useState(false);
  const [isFailsafe, setIsFailsafe] = useState(false);
  const [elapsedSec, setElapsedSec] = useState(0);

  // Explicit opt-in so Simulation Mode NEVER silently writes fake rows to live BigQuery/Interceptor
  const [mirrorToInterceptor, setMirrorToInterceptor] = useState(false);

  // Total Traffic & Optional Mirror Stream Trackers
  const [totalSimulatedRequests, setTotalSimulatedRequests] = useState(0);
  const [streamedToBigQuery, setStreamedToBigQuery] = useState(0);
  const [samplingMode, setSamplingMode] = useState('15%');

  // Dynamic Traffic & Wave Generation
  const [currentRps, setCurrentRps] = useState(5);
  const [trafficPattern, setTrafficPattern] = useState('IDLE');

  // Interactive Guided Tour State
  const [tourStep, setTourStep] = useState(0);
  const [showCompletionDebrief, setShowCompletionDebrief] = useState(false);

  const closeTour = () => {
    setTourStep(0);
    try {
      localStorage.setItem('pulseguard_tour_seen', 'true');
    } catch {
      // Ignore storage errors
    }
  };

  const restartTour = () => {
    setTourStep(1);
    setShowCompletionDebrief(false);
  };

  // Illustrative Simulation Financial Model Parameters (NOT measured production data)
  const COMPUTE_RATE_PER_INSTANCE_SEC = 0.0000361;
  const ECOM_503_BOUNCE_LOSS = 0.12;
  const ECOM_OVERSELL_PENALTY = 15.0;
  const CSP_SRE_OVERHEAD_PER_SEC = 0.04;
  const CSP_SLA_REFUND_CREDIT_PER_SEC = 0.025;

  const [reactiveFinancials, setReactiveFinancials] = useState({
    computeCost: 0,
    ecomLoss: 0,
    cspLoss: 0,
    totalLoss: 0
  });

  const [pulseFinancials, setPulseFinancials] = useState({
    computeCost: 0,
    ecomLoss: 0,
    cspLoss: 0,
    totalLoss: 0
  });

  // Opt-in synthetic event mirror to local Go Telemetry Interceptor
  const dispatchSyntheticMirror = async (rps, instances) => {
    if (!mirrorToInterceptor) return;
    try {
      let sampleCount = rps;
      if (samplingMode === '15%') {
        sampleCount = Math.max(1, Math.min(30, Math.round(rps * 0.15)));
      }

      const { interceptorUrl } = getDefaultEndpoints();
      const targetUrl = `${interceptorUrl}/telemetry/record`;
      const channels = ['amazon', 'flipkart', 'myntra', 'ondc', 'd2c'];
      setStreamedToBigQuery((prev) => prev + sampleCount);

      for (let i = 0; i < sampleCount; i++) {
        const channel = channels[Math.floor(Math.random() * channels.length)];
        const isCheckout = Math.random() < 0.8;
        const latency = isCheckout
          ? (rps > 80 ? 350 + Math.random() * 400 : 120 + Math.random() * 60)
          : 40 + Math.random() * 40;

        fetch(targetUrl, {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({
            endpoint: isCheckout ? '/api/checkout' : '/api/products',
            http_method: isCheckout ? 'POST' : 'GET',
            status_code: 200,
            latency_ms: Math.round(latency * 10) / 10,
            queue_depth: Math.round(latency / 50),
            active_instances: instances,
            channel
          })
        }).catch(() => {});
      }
    } catch {
      // Ignored if local interceptor is offline
    }
  };

  // Simulated Reactive Autoscaler Stats (Before)
  const [reactiveStats, setReactiveStats] = useState({
    instances: 1,
    latencyMs: 195,
    error503s: 0,
    oversoldItems: 0,
    status: 'OPTIMAL'
  });

  // Simulated PulseGuard Stats (After)
  const [pulseStats, setPulseStats] = useState({
    instances: 1,
    latencyMs: 180,
    error503s: 0,
    lockedStock: 0,
    oversoldItems: 0,
    confidenceScore: 0.94,
    predictedRps: 5,
    idempotencyKey: null,
    lockedChannels: [],
    status: 'ACTIVE'
  });

  const waveRef = useRef({
    pattern: 'BASELINE',
    targetRps: 5,
    patternTimer: 0
  });

  const pickNextPattern = (currentSec, totalSec) => {
    const remaining = totalSec - currentSec;
    if (remaining <= 5) {
      return { pattern: 'COOLDOWN', targetRps: 8, duration: remaining };
    }

    const patterns = ['SUDDEN_SPIKE', 'GRADUAL_UP', 'SUDDEN_DROP', 'STEADY_BASELINE'];
    const chosen = patterns[Math.floor(Math.random() * patterns.length)];

    let targetRps = 10;
    let duration = 6 + Math.floor(Math.random() * 8);

    if (chosen === 'SUDDEN_SPIKE') {
      targetRps = 160 + Math.floor(Math.random() * 80);
      duration = 5 + Math.floor(Math.random() * 6);
    } else if (chosen === 'GRADUAL_UP') {
      targetRps = 80 + Math.floor(Math.random() * 60);
      duration = 8 + Math.floor(Math.random() * 6);
    } else if (chosen === 'SUDDEN_DROP') {
      targetRps = 10 + Math.floor(Math.random() * 15);
      duration = 5 + Math.floor(Math.random() * 5);
    } else {
      targetRps = 5 + Math.floor(Math.random() * 10);
      duration = 5 + Math.floor(Math.random() * 5);
    }

    return { pattern: chosen, targetRps, duration: Math.min(duration, remaining) };
  };

  useEffect(() => {
    let timer;
    if (isRunning) {
      timer = setInterval(() => {
        setElapsedSec((prev) => {
          const nextSec = prev + 1;
          const totalSec = durationMinutes * 60;

          if (nextSec >= totalSec) {
            setIsRunning(false);
            setShowCompletionDebrief(true);
          }

          const wave = waveRef.current;
          wave.patternTimer -= 1;
          if (wave.patternTimer <= 0) {
            const nextPattern = pickNextPattern(nextSec, totalSec);
            wave.pattern = nextPattern.pattern;
            wave.targetRps = nextPattern.targetRps;
            wave.patternTimer = nextPattern.duration;
            setTrafficPattern(nextPattern.pattern);
          }

          let nextRps = currentRps;
          if (wave.pattern === 'SUDDEN_SPIKE' || wave.pattern === 'SUDDEN_DROP') {
            nextRps = wave.targetRps;
          } else {
            const diff = wave.targetRps - nextRps;
            nextRps = Math.round(nextRps + diff * 0.35);
          }
          nextRps = Math.max(5, nextRps);
          setCurrentRps(nextRps);
          setTotalSimulatedRequests((prevTotal) => prevTotal + nextRps);

          let rInstances = reactiveStats.instances;
          let rLatency = 200;
          let new503s = 0;
          let newOversold = 0;
          let rStatus = 'OPTIMAL';
          let isOutageSec = false;

          if (nextRps > 70) {
            rInstances = Math.min(3, Math.max(1, Math.round(rInstances + 0.15)));
            rLatency = Math.min(3500, reactiveStats.latencyMs + (nextRps > 150 ? 450 : 200));
            new503s = Math.round((nextRps - rInstances * 15) * 0.45);
            newOversold = nextRps > 120 ? 2 : 0;
            rStatus = 'CRITICAL_LAG';
            isOutageSec = true;
          } else {
            rInstances = Math.max(1, rInstances - 1);
            rLatency = Math.max(190, reactiveStats.latencyMs - 120);
            rStatus = 'STABILIZED';
          }

          setReactiveStats((prevR) => ({
            instances: rInstances,
            latencyMs: rLatency,
            error503s: prevR.error503s + Math.max(0, new503s),
            oversoldItems: prevR.oversoldItems + newOversold,
            status: rStatus
          }));

          let pInstances = 1;
          let pLatency = 180;
          let pStatus = 'ACTIVE';
          let pLockedStock = 0;
          let pChannels = [];

          if (isFailsafe) {
            pInstances = rInstances;
            pLatency = rLatency;
            pStatus = 'FAILSAFE_ENGAGED: Native Autoscaler Active';
          } else if (nextRps > 50) {
            pInstances = Math.min(15, Math.max(2, Math.ceil((nextRps * 0.3) / 8)));
            pLatency = Math.floor(180 + Math.random() * 35);
            pLockedStock = 30;
            pChannels = ['amazon', 'flipkart'];
            pStatus = 'GUARDRAILS_ENGAGED';
          } else {
            pInstances = Math.max(1, Math.ceil(nextRps / 12));
            pLatency = 175;
            pStatus = 'OPTIMAL_STANDBY';
          }

          setPulseStats((prevP) => ({
            ...prevP,
            instances: pInstances,
            latencyMs: pLatency,
            error503s: 0,
            lockedStock: pLockedStock,
            oversoldItems: 0,
            idempotencyKey: pLockedStock > 0 ? 'e4b1c872-9b93-4a18-b2ef-3701a2b9e601' : null,
            lockedChannels: pChannels,
            status: pStatus
          }));

          dispatchSyntheticMirror(nextRps, pInstances);

          setReactiveFinancials((prevF) => {
            const computeInc = rInstances * COMPUTE_RATE_PER_INSTANCE_SEC;
            const ecomLossInc = Math.max(0, new503s) * ECOM_503_BOUNCE_LOSS + newOversold * ECOM_OVERSELL_PENALTY;
            const cspLossInc = isOutageSec ? CSP_SRE_OVERHEAD_PER_SEC + CSP_SLA_REFUND_CREDIT_PER_SEC : 0;
            return {
              computeCost: prevF.computeCost + computeInc,
              ecomLoss: prevF.ecomLoss + ecomLossInc,
              cspLoss: prevF.cspLoss + cspLossInc,
              totalLoss: prevF.computeCost + computeInc + prevF.ecomLoss + ecomLossInc + prevF.cspLoss + cspLossInc
            };
          });

          setPulseFinancials((prevF) => {
            const computeInc = pInstances * COMPUTE_RATE_PER_INSTANCE_SEC;
            const ecomLossInc = isFailsafe
              ? Math.max(0, new503s) * ECOM_503_BOUNCE_LOSS + newOversold * ECOM_OVERSELL_PENALTY
              : 0;
            const cspLossInc = isFailsafe && isOutageSec ? CSP_SRE_OVERHEAD_PER_SEC + CSP_SLA_REFUND_CREDIT_PER_SEC : 0;
            return {
              computeCost: prevF.computeCost + computeInc,
              ecomLoss: prevF.ecomLoss + ecomLossInc,
              cspLoss: prevF.cspLoss + cspLossInc,
              totalLoss: prevF.computeCost + computeInc + prevF.ecomLoss + ecomLossInc + prevF.cspLoss + cspLossInc
            };
          });

          return nextSec;
        });
      }, 1000);
    }
    return () => clearInterval(timer);
  }, [isRunning, isFailsafe, durationMinutes, currentRps, reactiveStats.latencyMs, reactiveStats.instances, mirrorToInterceptor, samplingMode]);

  const handleStartSimulation = () => {
    setShowCompletionDebrief(false);
    waveRef.current = {
      pattern: 'BASELINE',
      targetRps: 5,
      patternTimer: 5
    };
    setIsRunning(true);
  };

  const handlePauseSimulation = () => setIsRunning(false);

  const handleReset = () => {
    setIsRunning(false);
    setShowCompletionDebrief(false);
    setElapsedSec(0);
    setCurrentRps(5);
    setTotalSimulatedRequests(0);
    setStreamedToBigQuery(0);
    setIsFailsafe(false);
    setTrafficPattern('IDLE');
    setReactiveFinancials({ computeCost: 0, ecomLoss: 0, cspLoss: 0, totalLoss: 0 });
    setPulseFinancials({ computeCost: 0, ecomLoss: 0, cspLoss: 0, totalLoss: 0 });
    setReactiveStats({
      instances: 1,
      latencyMs: 195,
      error503s: 0,
      oversoldItems: 0,
      status: 'OPTIMAL'
    });
    setPulseStats({
      instances: 1,
      latencyMs: 180,
      error503s: 0,
      lockedStock: 0,
      oversoldItems: 0,
      confidenceScore: 0.94,
      predictedRps: 5,
      idempotencyKey: null,
      lockedChannels: [],
      status: 'ACTIVE'
    });
  };

  const calcDetailedProjections = () => {
    const elapsed = Math.max(1, elapsedSec);
    const multiplier = (seconds) => seconds / elapsed;

    const getHorizon = (seconds) => {
      const m = multiplier(seconds);
      const rCompute = reactiveFinancials.computeCost * m;
      const rEcom = reactiveFinancials.ecomLoss * m;
      const rCsp = reactiveFinancials.cspLoss * m;
      const rTotal = rCompute + rEcom + rCsp;

      const pCompute = pulseFinancials.computeCost * m;
      const pEcom = pulseFinancials.ecomLoss * m;
      const pCsp = pulseFinancials.cspLoss * m;
      const pTotal = pCompute + pEcom + pCsp;

      return {
        rCompute,
        rEcom,
        rCsp,
        rTotal,
        pCompute,
        pEcom,
        pCsp,
        pTotal,
        netSavings: Math.max(0, rTotal - pTotal)
      };
    };

    return {
      day: getHorizon(86400),
      week: getHorizon(604800),
      month: getHorizon(2592000),
      year: getHorizon(31536000)
    };
  };

  const projections = calcDetailedProjections();

  const tourSteps = [
    {
      title: 'Simulation Mode Walkthrough',
      content:
        'This view runs a client-side synthetic traffic simulation to illustrate the difference between reactive autoscaling and PulseGuard. Switch to Live Telemetry or Shadow Mode at any time for real backend metrics.'
    },
    {
      title: '1. Traffic Waves & Duration Controls',
      content:
        'Set your simulation duration (1 to 10 minutes). Click Start Multi-Wave Sim to generate synthetic baselines, ramps, and sudden flash-sale bursts up to 240 RPS.'
    },
    {
      title: '2. Opt-In Interceptor Mirroring',
      content:
        'Mirroring synthetic events to the local telemetry interceptor is OFF by default so simulation runs never pollute live BigQuery data. Enable the checkbox only when testing local ingestion with 15% or 100% configurable head-based sampling for demo ingestion volume.'
    },
    {
      title: '3. Illustrative BEFORE vs. AFTER Cards',
      content:
        'Both cards display clearly labeled SIMULATED outputs illustrating how reactive lag leads to 503 bursts and oversells versus bounded proactive scaling.'
    },
    {
      title: '4. Illustrative Financial Model',
      content:
        'Projections below extrapolate the synthetic simulation run using fixed assumption rates. They are NOT measured customer ROI — verified production metrics belong in Shadow Mode reports (SN-05).'
    },
    {
      title: '5. 2000ms Watchdog Fail-Safe Simulation',
      content:
        'Click Test 2000ms Watchdog to simulate an agent timeout and confirm fallback to FAILSAFE_ENGAGED: Native Autoscaler Active.'
    }
  ];

  return (
    <div className="space-y-6">
      {/* GUIDED TOUR MODAL */}
      {tourStep > 0 && (
        <div className="fixed inset-0 z-50 bg-black/80 backdrop-blur-sm flex items-center justify-center p-4">
          <div className="bg-slate-900 border border-amber-500/40 rounded-2xl p-6 max-w-lg w-full space-y-5 shadow-2xl">
            <div className="flex items-center justify-between border-b border-slate-800 pb-3">
              <div className="flex items-center gap-2 text-amber-300 font-semibold text-sm">
                <Sparkles className="w-4 h-4" />
                Simulation Tour (Step {tourStep} of {tourSteps.length})
              </div>
              <button
                type="button"
                onClick={closeTour}
                className="text-slate-400 hover:text-white p-1 rounded-lg hover:bg-slate-800 transition"
              >
                <X className="w-5 h-5" />
              </button>
            </div>

            <div className="space-y-2">
              <h3 className="text-xl font-bold text-white">{tourSteps[tourStep - 1].title}</h3>
              <p className="text-sm text-slate-300 leading-relaxed">{tourSteps[tourStep - 1].content}</p>
            </div>

            <div className="flex items-center justify-between pt-3 border-t border-slate-800">
              <div className="flex items-center gap-1.5">
                {tourSteps.map((_, idx) => (
                  <span
                    key={idx}
                    className={`h-2 rounded-full transition-all duration-300 ${
                      idx + 1 === tourStep ? 'w-6 bg-amber-500' : 'w-2 bg-slate-700'
                    }`}
                  />
                ))}
              </div>
              <div className="flex items-center gap-2">
                {tourStep > 1 && (
                  <button
                    type="button"
                    onClick={() => setTourStep(tourStep - 1)}
                    className="flex items-center gap-1 px-3 py-1.5 rounded-lg border border-slate-700 text-xs text-slate-300 hover:bg-slate-800 transition"
                  >
                    <ChevronLeft className="w-3.5 h-3.5" />
                    Back
                  </button>
                )}
                {tourStep < tourSteps.length ? (
                  <button
                    type="button"
                    onClick={() => setTourStep(tourStep + 1)}
                    className="flex items-center gap-1 px-4 py-1.5 rounded-lg bg-amber-600 hover:bg-amber-500 text-xs font-semibold text-white transition"
                  >
                    Next
                    <ChevronRight className="w-3.5 h-3.5" />
                  </button>
                ) : (
                  <button
                    type="button"
                    onClick={closeTour}
                    className="flex items-center gap-1 px-4 py-1.5 rounded-lg bg-emerald-600 hover:bg-emerald-500 text-xs font-semibold text-white transition"
                  >
                    Got It
                  </button>
                )}
              </div>
            </div>
          </div>
        </div>
      )}

      {/* POST-SIMULATION DEBRIEF */}
      {showCompletionDebrief && (
        <div className="bg-gradient-to-r from-amber-950/60 via-slate-900 to-slate-900 border border-amber-500/40 rounded-2xl p-5 space-y-4">
          <div className="flex items-start justify-between gap-3">
            <div className="flex items-center gap-3">
              <span className="p-2 rounded-xl bg-amber-500/20 border border-amber-500/40 text-amber-300">
                <CheckCircle2 className="w-6 h-6" />
              </span>
              <div>
                <h3 className="text-lg font-bold text-white flex flex-wrap items-center gap-2">
                  Simulation Complete — Illustrative Summary
                  <SimBadge label="SIMULATED · NOT MEASURED" />
                </h3>
                <p className="text-xs text-slate-300">
                  Client-side demo output illustrating reactive lag versus proactive scaling. Do not cite these numbers as production benchmarks.
                </p>
              </div>
            </div>
            <button
              type="button"
              onClick={() => setShowCompletionDebrief(false)}
              className="text-slate-400 hover:text-white p-1 rounded hover:bg-slate-800 transition"
            >
              <X className="w-4 h-4" />
            </button>
          </div>

          <div className="grid grid-cols-1 md:grid-cols-3 gap-3 text-xs">
            <div className="p-3 rounded-xl bg-slate-950/70 border border-slate-800 space-y-1">
              <div className="font-semibold text-rose-300 flex items-center gap-1.5">
                <ShieldAlert className="w-4 h-4 text-rose-500" />
                Simulated Reactive Failure
              </div>
              <p className="text-slate-400 text-[11px] leading-relaxed">
                Synthetic lag produced <strong>{reactiveStats.error503s}</strong> 503 errors and <strong>{reactiveStats.oversoldItems}</strong> oversold orders.
              </p>
            </div>
            <div className="p-3 rounded-xl bg-slate-950/70 border border-emerald-900/50 space-y-1">
              <div className="font-semibold text-emerald-300 flex items-center gap-1.5">
                <ShieldCheck className="w-4 h-4 text-emerald-400" />
                Simulated Proactive Defense
              </div>
              <p className="text-slate-400 text-[11px] leading-relaxed">
                Modeled pre-warming held simulated latency near ~180ms with <strong>0 crashes</strong>.
              </p>
            </div>
            <div className="p-3 rounded-xl bg-slate-950/70 border border-amber-900/50 space-y-1">
              <div className="font-semibold text-amber-300 flex items-center gap-1.5">
                <DollarSign className="w-4 h-4 text-amber-400" />
                Illustrative Annual Delta
              </div>
              <p className="text-slate-400 text-[11px] leading-relaxed">
                Extrapolated assumption-based savings: <strong>${projections.year.netSavings.toLocaleString('en-US', { maximumFractionDigits: 0 })}</strong>.
              </p>
            </div>
          </div>
        </div>
      )}

      {/* Control Strip */}
      <div className="bg-slate-900/80 border border-amber-900/40 rounded-xl p-4 space-y-4">
        <div className="flex flex-wrap items-center justify-between gap-4">
          <div className="flex flex-wrap items-center gap-5">
            <div>
              <div className="text-xs uppercase text-slate-400 font-semibold tracking-wider flex items-center gap-1.5">
                Synthetic Traffic <SimBadge />
              </div>
              <div className="text-2xl font-bold text-white flex items-center gap-2 font-mono mt-0.5">
                {currentRps} <span className="text-sm font-normal text-slate-400">RPS</span>
              </div>
            </div>

            <div className="h-8 w-px bg-slate-800 hidden sm:block" />

            <div>
              <div className="text-xs uppercase text-slate-400 font-semibold tracking-wider flex items-center gap-1.5">
                <Clock className="w-3.5 h-3.5 text-amber-400" />
                Duration
              </div>
              <select
                disabled={isRunning}
                value={durationMinutes}
                onChange={(e) => setDurationMinutes(Number(e.target.value))}
                className="mt-1 bg-slate-950 border border-slate-700 text-white rounded px-2.5 py-1 text-sm font-mono focus:outline-none focus:border-amber-500 disabled:opacity-50"
              >
                <option value={1}>1 Minute</option>
                <option value={2}>2 Minutes</option>
                <option value={3}>3 Minutes</option>
                <option value={5}>5 Minutes</option>
                <option value={10}>10 Minutes</option>
              </select>
            </div>

            <div className="h-8 w-px bg-slate-800 hidden sm:block" />

            <div>
              <div className="text-xs uppercase text-slate-400 font-semibold tracking-wider">Progress</div>
              <div className="text-2xl font-bold text-white font-mono">
                {elapsedSec}s <span className="text-xs font-normal text-slate-400">/ {durationMinutes * 60}s</span>
              </div>
            </div>

            <div className="h-8 w-px bg-slate-800 hidden sm:block" />

            <div>
              <div className="text-xs uppercase text-slate-400 font-semibold tracking-wider">Wave Pattern</div>
              <div className="text-sm font-medium mt-1">
                {trafficPattern === 'IDLE' && <span className="text-slate-400">Ready</span>}
                {trafficPattern === 'STEADY_BASELINE' && <span className="text-blue-400">Steady Baseline (5-15 RPS)</span>}
                {trafficPattern === 'GRADUAL_UP' && <span className="text-yellow-400 font-semibold">Gradual Traffic Ramp</span>}
                {trafficPattern === 'SUDDEN_SPIKE' && <span className="text-amber-400 font-bold">Sudden Flash Surge (160-240 RPS)</span>}
                {trafficPattern === 'SUDDEN_DROP' && <span className="text-cyan-400 font-semibold">Sudden Traffic Drop</span>}
                {trafficPattern === 'COOLDOWN' && <span className="text-emerald-400">Cooldown</span>}
              </div>
            </div>
          </div>

          <div className="flex flex-wrap items-center gap-2">
            <button
              type="button"
              onClick={restartTour}
              className="flex items-center gap-1.5 px-3 py-2 rounded-lg border border-amber-700/50 bg-amber-950/30 hover:bg-amber-900/40 text-xs text-amber-200 font-medium transition"
            >
              <HelpCircle className="w-3.5 h-3.5" />
              Tour
            </button>

            {!isRunning ? (
              <button
                type="button"
                onClick={handleStartSimulation}
                className="flex items-center gap-2 px-4 py-2 bg-amber-600 hover:bg-amber-500 text-white rounded-lg font-medium text-sm transition"
              >
                <Play className="w-4 h-4" />
                Start Multi-Wave Sim
              </button>
            ) : (
              <button
                type="button"
                onClick={handlePauseSimulation}
                className="flex items-center gap-2 px-4 py-2 bg-slate-700 hover:bg-slate-600 text-white rounded-lg font-medium text-sm transition"
              >
                <Pause className="w-4 h-4" />
                Pause
              </button>
            )}

            <button
              type="button"
              onClick={() => setIsFailsafe((f) => !f)}
              className={`flex items-center gap-2 px-3 py-2 border rounded-lg font-medium text-xs transition ${
                isFailsafe
                  ? 'bg-amber-600/20 border-amber-500 text-amber-200'
                  : 'border-slate-700 hover:bg-slate-800 text-slate-300'
              }`}
            >
              <AlertTriangle className="w-4 h-4 text-amber-400" />
              {isFailsafe ? 'Disable Fail-Safe' : 'Test 2000ms Watchdog'}
            </button>

            <button
              type="button"
              onClick={handleReset}
              className="p-2 border border-slate-700 hover:bg-slate-800 text-slate-300 rounded-lg transition"
              title="Reset Simulation"
            >
              <RotateCcw className="w-4 h-4" />
            </button>
          </div>
        </div>

        {/* Isolated Opt-In Mirror Control */}
        <div className="pt-3 border-t border-slate-800 flex flex-wrap items-center justify-between gap-3 text-xs">
          <label className="flex items-center gap-2 text-slate-300 cursor-pointer">
            <input
              type="checkbox"
              checked={mirrorToInterceptor}
              onChange={(e) => setMirrorToInterceptor(e.target.checked)}
              className="rounded border-slate-600 bg-slate-950 text-amber-500 focus:ring-amber-500"
            />
            <span>Mirror synthetic traffic to local Interceptor (off by default)</span>
          </label>

          <div className="flex flex-wrap items-center gap-3 font-mono text-[11px]">
            <span className="text-slate-400">
              Synthetic total: <strong className="text-slate-200">{totalSimulatedRequests.toLocaleString()}</strong>
            </span>
            <span className={mirrorToInterceptor ? 'text-amber-300' : 'text-slate-500'}>
              Mirrored: {streamedToBigQuery.toLocaleString()} ({samplingMode})
            </span>
            <div className="flex items-center bg-slate-950 border border-slate-700 rounded p-0.5 text-[10px]">
              <button
                type="button"
                disabled={isRunning}
                onClick={() => setSamplingMode('15%')}
                className={`px-1.5 py-0.5 rounded transition ${
                  samplingMode === '15%' ? 'bg-amber-600 text-white font-bold' : 'text-slate-400 hover:text-white'
                }`}
                title="Configurable head-based sampling for demo ingestion volume"
              >
                15% Sample
              </button>
              <button
                type="button"
                disabled={isRunning}
                onClick={() => setSamplingMode('100%')}
                className={`px-1.5 py-0.5 rounded transition ${
                  samplingMode === '100%' ? 'bg-emerald-600 text-white font-bold' : 'text-slate-400 hover:text-white'
                }`}
                title="Send 100% of synthetic demo requests when mirroring is enabled"
              >
                100% Full
              </button>
            </div>
          </div>
        </div>
      </div>

      {/* Failsafe status strip inside Simulation */}
      <div
        className={`px-3 py-1.5 rounded-lg text-xs font-mono font-medium inline-flex items-center gap-2 border ${
          isFailsafe
            ? 'bg-amber-950/60 text-amber-300 border-amber-600/50'
            : 'bg-slate-900 text-emerald-300 border-emerald-700/40'
        }`}
      >
        <span className="w-2 h-2 rounded-full bg-current" />
        {isFailsafe
          ? 'SIMULATED: FAILSAFE_ENGAGED: Native Autoscaler Active'
          : 'SIMULATED: AGENTIC_CORE: Autonomous Pre-Warm & Inventory Guard Active'}
      </div>

      {/* Side-by-Side Comparison Grid */}
      <div className="grid grid-cols-1 lg:grid-cols-2 gap-6">
        {/* BEFORE: Simulated Reactive Autoscaling Card */}
        <div className="bg-slate-900/50 border border-rose-900/35 rounded-2xl p-6 space-y-6 relative overflow-hidden">
          <div className="absolute top-0 right-0 px-3 py-1 bg-amber-500/15 border-b border-l border-amber-500/40 text-amber-300 text-[10px] font-mono font-semibold rounded-bl-lg">
            SIMULATED · BEFORE (Reactive)
          </div>

          <div className="pr-44">
            <h2 className="text-lg font-bold text-rose-200 flex items-center gap-2">
              <ShieldAlert className="w-5 h-5 text-rose-500" />
              Native Cloud Autoscaling
            </h2>
            <p className="text-xs text-slate-400 mt-1">
              Synthetic model of 2–5 min container provisioning lag after CPU breaches 80%
            </p>
          </div>

          <div className="grid grid-cols-2 gap-4">
            <div className="bg-slate-950/60 border border-slate-800 p-4 rounded-xl">
              <div className="flex items-center justify-between text-slate-400 text-xs">
                <span>Active Instances</span>
                <Server className="w-4 h-4 text-slate-500" />
              </div>
              <div className="text-3xl font-bold text-white mt-2 font-mono">
                {reactiveStats.instances}
                <span className="text-xs font-normal text-rose-400 ml-2">
                  {currentRps > 80 && reactiveStats.instances <= 2 ? '(Lagging)' : ''}
                </span>
              </div>
            </div>

            <div className="bg-slate-950/60 border border-slate-800 p-4 rounded-xl">
              <div className="flex items-center justify-between text-slate-400 text-xs">
                <span>P95 Latency</span>
                <Activity className="w-4 h-4 text-slate-500" />
              </div>
              <div className={`text-3xl font-bold mt-2 font-mono ${reactiveStats.latencyMs > 500 ? 'text-rose-400' : 'text-white'}`}>
                {reactiveStats.latencyMs} <span className="text-sm font-normal text-slate-400">ms</span>
              </div>
            </div>

            <div className="bg-slate-950/60 border border-slate-800 p-4 rounded-xl">
              <div className="flex items-center justify-between text-slate-400 text-xs">
                <span>503 Errors</span>
                <AlertTriangle className="w-4 h-4 text-rose-500" />
              </div>
              <div className="text-3xl font-bold text-rose-400 mt-2 font-mono">{reactiveStats.error503s}</div>
            </div>

            <div className="bg-slate-950/60 border border-slate-800 p-4 rounded-xl">
              <div className="flex items-center justify-between text-slate-400 text-xs">
                <span>Oversold Orders</span>
                <Layers className="w-4 h-4 text-rose-500" />
              </div>
              <div className="text-3xl font-bold text-rose-400 mt-2 font-mono">{reactiveStats.oversoldItems}</div>
            </div>
          </div>

          <div className="bg-rose-950/20 border border-rose-900/50 p-4 rounded-xl space-y-3">
            <div className="flex items-center justify-between border-b border-rose-900/40 pb-2">
              <div className="text-xs text-rose-300 font-semibold uppercase tracking-wider flex items-center gap-2">
                Illustrative Incident Loss <SimBadge />
              </div>
              <div className="text-2xl font-bold text-rose-400 font-mono">
                ${reactiveFinancials.totalLoss.toFixed(2)}
              </div>
            </div>
            <div className="grid grid-cols-3 gap-2 text-xs">
              <div className="p-2 rounded bg-slate-950/70 border border-slate-800">
                <div className="flex items-center gap-1 text-slate-400">
                  <Cloud className="w-3 h-3 text-indigo-400" />
                  Compute:
                </div>
                <div className="font-mono text-slate-200 font-semibold mt-1">${reactiveFinancials.computeCost.toFixed(4)}</div>
              </div>
              <div className="p-2 rounded bg-slate-950/70 border border-rose-900/40">
                <div className="flex items-center gap-1 text-rose-300">
                  <ShoppingBag className="w-3 h-3 text-rose-400" />
                  E-Com Loss:
                </div>
                <div className="font-mono text-rose-400 font-bold mt-1">${reactiveFinancials.ecomLoss.toFixed(2)}</div>
              </div>
              <div className="p-2 rounded bg-slate-950/70 border border-amber-900/40">
                <div className="flex items-center gap-1 text-amber-300">
                  <Building2 className="w-3 h-3 text-amber-400" />
                  CSP Loss:
                </div>
                <div className="font-mono text-amber-400 font-bold mt-1">${reactiveFinancials.cspLoss.toFixed(2)}</div>
              </div>
            </div>
          </div>
        </div>

        {/* AFTER: Simulated PulseGuard Agent Card */}
        <div className="bg-slate-900/50 border border-emerald-900/40 rounded-2xl p-6 space-y-6 relative overflow-hidden">
          <div className="absolute top-0 right-0 px-3 py-1 bg-amber-500/15 border-b border-l border-amber-500/40 text-amber-300 text-[10px] font-mono font-semibold rounded-bl-lg">
            SIMULATED · AFTER (PulseGuard)
          </div>

          <div className="pr-44">
            <h2 className="text-lg font-bold text-emerald-200 flex items-center gap-2">
              <ShieldCheck className="w-5 h-5 text-emerald-400" />
              PulseGuard Autonomous Resilience
            </h2>
            <p className="text-xs text-slate-400 mt-1">
              Synthetic model of proactive pre-warming &amp; idempotent marketplace safety locks
            </p>
          </div>

          <div className="grid grid-cols-2 gap-4">
            <div className="bg-slate-950/60 border border-slate-800 p-4 rounded-xl">
              <div className="flex items-center justify-between text-slate-400 text-xs">
                <span>Active Instances</span>
                <Server className="w-4 h-4 text-emerald-400" />
              </div>
              <div className="text-3xl font-bold text-emerald-400 mt-2 font-mono">
                {pulseStats.instances}
                <span className="text-xs font-normal text-emerald-300 ml-2">
                  {currentRps > 50 && !isFailsafe ? '(Pre-warmed)' : ''}
                </span>
              </div>
            </div>

            <div className="bg-slate-950/60 border border-slate-800 p-4 rounded-xl">
              <div className="flex items-center justify-between text-slate-400 text-xs">
                <span>P95 Latency</span>
                <Activity className="w-4 h-4 text-emerald-400" />
              </div>
              <div className="text-3xl font-bold text-emerald-300 mt-2 font-mono">
                {pulseStats.latencyMs} <span className="text-sm font-normal text-slate-400">ms</span>
              </div>
            </div>

            <div className="bg-slate-950/60 border border-slate-800 p-4 rounded-xl">
              <div className="flex items-center justify-between text-slate-400 text-xs">
                <span>503 Errors</span>
                <TrendingUp className="w-4 h-4 text-emerald-400" />
              </div>
              <div className="text-3xl font-bold text-emerald-400 mt-2 font-mono">0</div>
            </div>

            <div className="bg-slate-950/60 border border-slate-800 p-4 rounded-xl">
              <div className="flex items-center justify-between text-slate-400 text-xs">
                <span>Safety Stock Buffer</span>
                <Layers className="w-4 h-4 text-emerald-400" />
              </div>
              <div className="text-3xl font-bold text-emerald-300 mt-2 font-mono">
                {pulseStats.lockedStock} <span className="text-xs text-slate-400 font-normal">units</span>
              </div>
            </div>
          </div>

          <div className="bg-emerald-950/20 border border-emerald-900/50 p-4 rounded-xl space-y-3">
            <div className="flex items-center justify-between border-b border-emerald-900/40 pb-2">
              <div className="text-xs text-emerald-300 font-semibold uppercase tracking-wider flex items-center gap-2">
                Illustrative Incident Cost <SimBadge />
              </div>
              <div className="text-2xl font-bold text-emerald-400 font-mono">
                ${pulseFinancials.totalLoss.toFixed(4)}
              </div>
            </div>
            <div className="grid grid-cols-3 gap-2 text-xs">
              <div className="p-2 rounded bg-slate-950/70 border border-slate-800">
                <div className="flex items-center gap-1 text-slate-400">
                  <Cloud className="w-3 h-3 text-indigo-400" />
                  Compute:
                </div>
                <div className="font-mono text-slate-200 font-semibold mt-1">${pulseFinancials.computeCost.toFixed(4)}</div>
              </div>
              <div className="p-2 rounded bg-slate-950/70 border border-emerald-900/40">
                <div className="flex items-center gap-1 text-emerald-300">
                  <ShoppingBag className="w-3 h-3 text-emerald-400" />
                  E-Com Loss:
                </div>
                <div className="font-mono text-emerald-400 font-bold mt-1">${pulseFinancials.ecomLoss.toFixed(2)}</div>
              </div>
              <div className="p-2 rounded bg-slate-950/70 border border-emerald-900/40">
                <div className="flex items-center gap-1 text-emerald-300">
                  <Building2 className="w-3 h-3 text-emerald-400" />
                  CSP Loss:
                </div>
                <div className="font-mono text-emerald-400 font-bold mt-1">${pulseFinancials.cspLoss.toFixed(2)}</div>
              </div>
            </div>
          </div>
        </div>
      </div>

      {/* ILLUSTRATIVE FINANCIAL EXTRAPOLATION */}
      <div className="bg-slate-900/80 border border-amber-900/35 rounded-2xl p-6 space-y-5">
        <div className="flex flex-col sm:flex-row sm:items-center justify-between gap-3 border-b border-slate-800 pb-4">
          <div>
            <h3 className="text-lg font-bold text-white flex flex-wrap items-center gap-2">
              <DollarSign className="w-5 h-5 text-amber-400" />
              Illustrative Financial Extrapolation
              <SimBadge label="SIMULATED · ASSUMPTION-BASED" />
            </h3>
            <p className="text-xs text-slate-400 mt-0.5">
              Client-side formula projections ($0.0000361/inst-s, $0.12/503, $15/oversell). Not measured customer results.
            </p>
          </div>
          <div className="flex items-center gap-2 text-xs font-mono bg-amber-950/50 border border-amber-700/50 text-amber-200 px-3 py-1.5 rounded-lg">
            <span>Simulated Annual Delta:</span>
            <strong className="text-base font-bold text-amber-300">
              ${projections.year.netSavings.toLocaleString('en-US', { minimumFractionDigits: 0, maximumFractionDigits: 0 })}
            </strong>
          </div>
        </div>

        <div className="grid grid-cols-1 md:grid-cols-2 lg:grid-cols-4 gap-4">
          {[
            { label: '1 Day (Simulated)', data: projections.day, digits: 2, Icon: Calendar },
            { label: '1 Week (Simulated)', data: projections.week, digits: 2, Icon: Calendar },
            { label: '1 Month (Simulated)', data: projections.month, digits: 2, Icon: Calendar },
            { label: '1 Year (Simulated)', data: projections.year, digits: 0, Icon: ArrowUpRight }
          ].map(({ label, data, digits, Icon }) => (
            <div key={label} className="bg-slate-950/60 border border-slate-800/80 p-4 rounded-xl space-y-3">
              <div className="flex items-center justify-between text-xs text-slate-400 border-b border-slate-800/60 pb-2">
                <span className="font-semibold text-slate-200">{label}</span>
                <Icon className="w-4 h-4 text-slate-500" />
              </div>
              <div className="text-xs space-y-1.5 text-slate-400">
                <div className="flex justify-between">
                  <span>Compute:</span>
                  <span className="font-mono text-slate-300">${data.rCompute.toFixed(digits)}</span>
                </div>
                <div className="flex justify-between text-rose-300">
                  <span>E-Com Loss:</span>
                  <span className="font-mono font-semibold">${data.rEcom.toFixed(digits)}</span>
                </div>
                <div className="flex justify-between text-amber-300">
                  <span>CSP Loss:</span>
                  <span className="font-mono font-semibold">${data.rCsp.toFixed(digits)}</span>
                </div>
                <div className="flex justify-between pt-1 border-t border-slate-800 font-bold text-white">
                  <span>Reactive Loss:</span>
                  <span className="font-mono text-rose-400">${data.rTotal.toFixed(digits)}</span>
                </div>
              </div>
              <div className="pt-2 border-t border-slate-800/80 flex items-center justify-between text-xs font-bold text-amber-300 bg-amber-950/20 p-2 rounded">
                <span>Simulated ROI:</span>
                <span className="font-mono">+${data.netSavings.toFixed(digits)}</span>
              </div>
            </div>
          ))}
        </div>
      </div>
    </div>
  );
}
