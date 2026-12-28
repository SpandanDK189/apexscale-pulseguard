package engine

import (
	"math"
	"strings"
	"sync"
	"time"

	"github.com/SpandanDK189/pulseguard/agent-core/scaler"
)

// ForecasterConfig controls the sub-100ms statistical/GBM-style traffic slope forecaster.
// Uses Holt's Double Exponential Smoothing, AR(2) RPS acceleration, and upstream endpoint lead detection.
type ForecasterConfig struct {
	Alpha            float64 // Smoothing factor for level (0 < alpha <= 1)
	Beta             float64 // Smoothing factor for trend (0 < beta <= 1)
	HorizonSeconds   float64 // Look-ahead window in seconds for peak projection
	ColdStartLeadSec float64 // Target Cloud Run warm-up horizon
}

// DefaultTrafficForecasterConfig returns calibrated defaults for flash-sale traffic curves.
func DefaultTrafficForecasterConfig() ForecasterConfig {
	return ForecasterConfig{
		Alpha:            0.45,
		Beta:             0.30,
		HorizonSeconds:   15.0,
		ColdStartLeadSec: 30.0,
	}
}

// ForecastResult is the deterministic output of the fast statistical forecaster.
type ForecastResult struct {
	PredictedPeakRPS        float64 `json:"predicted_peak_rps"`
	PredictedSlopeRPS       float64 `json:"predicted_slope_rps"`
	RPSAcceleration         float64 `json:"rps_acceleration"`
	PredictedP95LatencyMs   float64 `json:"predicted_p95_latency_ms"`
	SurgeProbability        float64 `json:"surge_probability"`
	LeadTimeEstimateSec     float64 `json:"lead_time_estimate_sec"`
	UpstreamLeadSignal      bool    `json:"upstream_lead_signal"`
	RecommendedMinInstances int     `json:"recommended_min_instances"`
	ComputeLatencyMs        float64 `json:"compute_latency_ms"`
	SampleCount             int     `json:"sample_count"`
}

// TrafficForecaster maintains lightweight sliding state to predict sudden unscheduled spikes
// in well under 100ms (typically < 0.05ms per evaluation) with zero external dependencies.
type TrafficForecaster struct {
	mu  sync.Mutex
	cfg ForecasterConfig

	initialized   bool
	sampleCount   int
	rpsLevel      float64
	rpsTrend      float64
	latLevel      float64
	latTrend      float64
	prevDeltaRPS  float64
	prevEndpoints map[string]float64
}

// NewTrafficForecaster creates a new TrafficForecaster with sane default bounds.
func NewTrafficForecaster(cfg ForecasterConfig) *TrafficForecaster {
	def := DefaultTrafficForecasterConfig()
	if cfg.Alpha <= 0 || cfg.Alpha > 1 {
		cfg.Alpha = def.Alpha
	}
	if cfg.Beta <= 0 || cfg.Beta > 1 {
		cfg.Beta = def.Beta
	}
	if cfg.HorizonSeconds <= 0 {
		cfg.HorizonSeconds = def.HorizonSeconds
	}
	if cfg.ColdStartLeadSec <= 0 {
		cfg.ColdStartLeadSec = def.ColdStartLeadSec
	}
	return &TrafficForecaster{
		cfg:           cfg,
		prevEndpoints: make(map[string]float64),
	}
}

// Reset clears accumulated smoothing state.
func (f *TrafficForecaster) Reset() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.initialized = false
	f.sampleCount = 0
	f.rpsLevel = 0
	f.rpsTrend = 0
	f.latLevel = 0
	f.latTrend = 0
	f.prevDeltaRPS = 0
	f.prevEndpoints = make(map[string]float64)
}

func isUpstreamEndpoint(path string) bool {
	low := strings.ToLower(path)
	return strings.Contains(low, "product") ||
		strings.Contains(low, "catalog") ||
		strings.Contains(low, "browse") ||
		strings.Contains(low, "search") ||
		strings.Contains(low, "cart")
}

func isCheckoutEndpoint(path string) bool {
	low := strings.ToLower(path)
	return strings.Contains(low, "checkout") ||
		strings.Contains(low, "order") ||
		strings.Contains(low, "payment")
}

func clamp01(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 0
	}
	if v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}

func sigmoid(x float64) float64 {
	if x > 20 {
		return 1.0
	}
	if x < -20 {
		return 0.0
	}
	return 1.0 / (1.0 + math.Exp(-x))
}

// Forecast updates Holt Double Exponential Smoothing, AR(2) momentum, and upstream endpoint
// divergence signals, returning a deterministic capacity recommendation clamped to [1, 15].
func (f *TrafficForecaster) Forecast(w TelemetryWindow) ForecastResult {
	start := time.Now()
	f.mu.Lock()
	defer f.mu.Unlock()

	curRPS := math.Max(0, w.CurrentRPS)
	curLat := math.Max(0, w.P95LatencyMs)
	winSec := float64(w.WindowSeconds)
	if winSec <= 0 {
		winSec = 15.0
	}

	f.sampleCount++
	var rpsAccel float64
	if !f.initialized {
		f.rpsLevel = curRPS
		f.rpsTrend = w.DeltaRPS / winSec
		f.latLevel = curLat
		f.latTrend = w.LatencySlope
		f.prevDeltaRPS = w.DeltaRPS
		f.initialized = true
	} else {
		prevRPSLevel := f.rpsLevel
		f.rpsLevel = f.cfg.Alpha*curRPS + (1-f.cfg.Alpha)*(f.rpsLevel+f.rpsTrend)
		f.rpsTrend = f.cfg.Beta*(f.rpsLevel-prevRPSLevel) + (1-f.cfg.Beta)*f.rpsTrend

		prevLatLevel := f.latLevel
		f.latLevel = f.cfg.Alpha*curLat + (1-f.cfg.Alpha)*(f.latLevel+f.latTrend)
		f.latTrend = f.cfg.Beta*(f.latLevel-prevLatLevel) + (1-f.cfg.Beta)*f.latTrend

		rpsAccel = w.DeltaRPS - f.prevDeltaRPS
		f.prevDeltaRPS = w.DeltaRPS
	}

	// Upstream catalog/browse acceleration ahead of checkout saturation.
	upstreamDelta := 0.0
	checkoutDelta := 0.0
	upstreamSignal := false
	for _, ep := range w.MonitoredEndpoints {
		prev, seen := f.prevEndpoints[ep.Endpoint]
		delta := ep.RPS - prev
		if !seen {
			delta = 0
		}
		if isUpstreamEndpoint(ep.Endpoint) && delta > upstreamDelta {
			upstreamDelta = delta
		}
		if isCheckoutEndpoint(ep.Endpoint) && delta > checkoutDelta {
			checkoutDelta = delta
		}
		f.prevEndpoints[ep.Endpoint] = ep.RPS
	}
	if upstreamDelta >= 15.0 && upstreamDelta > checkoutDelta*1.25 {
		upstreamSignal = true
	}

	// Additive feature-stump scoring (lightweight GBM-style bounded logistic score).
	score := -2.1 // prior bias for calm baseline
	// Delta RPS velocity contribution.
	switch {
	case w.DeltaRPS >= 40:
		score += 2.6
	case w.DeltaRPS >= 20:
		score += 1.8
	case w.DeltaRPS >= 10:
		score += 0.9
	case w.DeltaRPS < -10:
		score -= 0.8
	}
	// AR(2) second-order acceleration contribution.
	if rpsAccel >= 15 {
		score += 1.1
	} else if rpsAccel >= 5 {
		score += 0.5
	}
	// Latency slope contribution.
	if w.LatencySlope >= 25 {
		score += 1.4
	} else if w.LatencySlope >= 15 {
		score += 0.9
	}
	// Concurrency saturation contribution.
	if w.CurrentConcurrencyPerInstance >= 7.0 {
		score += 1.0
	} else if w.CurrentConcurrencyPerInstance >= 5.0 {
		score += 0.4
	}
	// Error rate and webhook contention contribution.
	if w.ErrorRate5xx > 0.02 {
		score += 1.1
	} else if w.ErrorRate5xx > 0.005 {
		score += 0.4
	}
	if w.MarketplaceWebhookLagMs > 500 {
		score += 0.6
	}
	// Upstream catalog lead signal contribution.
	if upstreamSignal {
		score += 1.3
	}
	// Sustained peak safeguard.
	if curRPS >= 40.0 && w.DeltaRPS >= -5.0 {
		score += 1.2
	}

	surgeProb := clamp01(sigmoid(score))

	// Projected peak RPS combining Holt level+trend and positive AR(2) momentum.
	posTrend := math.Max(0, f.rpsTrend)
	posDelta := math.Max(0, w.DeltaRPS)
	posAccel := math.Max(0, rpsAccel)
	projectedPeak := f.rpsLevel + posTrend*f.cfg.HorizonSeconds + posDelta*0.6 + posAccel*0.25
	if upstreamSignal {
		projectedPeak += upstreamDelta * 1.2
	}
	if projectedPeak < curRPS {
		projectedPeak = curRPS
	}
	if projectedPeak < 5.0 && surgeProb < 0.5 {
		projectedPeak = math.Max(5.0, curRPS)
	}

	// Predicted P95 latency over the horizon.
	predictedLat := math.Max(curLat, f.latLevel+math.Max(0, f.latTrend)*5.0)

	// Lead-time estimate until single-instance saturation (40 RPS/instance) if trend continues.
	activeInst := w.ActiveInstances
	if activeInst < scaler.HardMinInstances {
		activeInst = scaler.HardMinInstances
	}
	instCapacity := float64(activeInst) * (TargetConcurrencyPerContainer / AvgCheckoutLatencySec)
	leadTimeSec := 0.0
	if curRPS < instCapacity && posDelta > 1.0 {
		rpsRatePerSec := posDelta / winSec
		if rpsRatePerSec > 0.1 {
			leadTimeSec = math.Min(300.0, (instCapacity-curRPS)/rpsRatePerSec)
		}
	}

	surgeLikely := surgeProb >= 0.55 || upstreamSignal
	recMin := CalculateTargetInstances(projectedPeak, surgeLikely)
	elapsedMs := roundTo(float64(time.Since(start).Microseconds())/1000.0, 3)

	return ForecastResult{
		PredictedPeakRPS:        roundTo(projectedPeak, 2),
		PredictedSlopeRPS:       roundTo(f.rpsTrend, 3),
		RPSAcceleration:         roundTo(rpsAccel, 2),
		PredictedP95LatencyMs:   roundTo(predictedLat, 2),
		SurgeProbability:        roundTo(surgeProb, 3),
		LeadTimeEstimateSec:     roundTo(leadTimeSec, 1),
		UpstreamLeadSignal:      upstreamSignal,
		RecommendedMinInstances: scaler.ClampMinInstances(recMin),
		ComputeLatencyMs:        elapsedMs,
		SampleCount:             f.sampleCount,
	}
}
