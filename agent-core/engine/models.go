package engine

// EndpointMetric represents per-endpoint traffic and latency metrics in a telemetry window.
type EndpointMetric struct {
	Endpoint string  `json:"endpoint"`
	RPS      float64 `json:"rps"`
	P95Ms    float64 `json:"p95_ms"`
}

// TelemetryWindow conforms strictly to GEMINI.md Section 4.1.
type TelemetryWindow struct {
	Timestamp                     string           `json:"timestamp"`
	WindowSeconds                 int              `json:"window_seconds"`
	CurrentRPS                    float64          `json:"current_rps"`
	DeltaRPS                      float64          `json:"delta_rps"`
	P50LatencyMs                  float64          `json:"p50_latency_ms"`
	P95LatencyMs                  float64          `json:"p95_latency_ms"`
	LatencySlope                  float64          `json:"latency_slope"`
	ErrorRate5xx                  float64          `json:"error_rate_5xx"`
	ActiveInstances               int              `json:"active_instances"`
	CurrentConcurrencyPerInstance float64          `json:"current_concurrency_per_instance"`
	MonitoredEndpoints            []EndpointMetric `json:"monitored_endpoints,omitempty"`
	MarketplaceWebhookLagMs       float64          `json:"marketplace_webhook_lag_ms"`
}

// AnalysisReport is the comprehensive per-second report produced by the PulseGuard agent.
type AnalysisReport struct {
	ReportID                 string   `json:"report_id"`
	Timestamp                string   `json:"timestamp"`
	TrafficPhase             string   `json:"traffic_phase"`
	CurrentRPS               float64  `json:"current_rps"`
	DeltaRPS                 float64  `json:"delta_rps"`
	P95LatencyMs             float64  `json:"p95_latency_ms"`
	LatencySlope             float64  `json:"latency_slope"`
	ErrorRate5xx             float64  `json:"error_rate_5xx"`
	CurrentInstances         int      `json:"current_instances"`
	TargetInstances          int      `json:"target_instances"`
	InstancesDelta           int      `json:"instances_delta"`
	ScalingAction            string   `json:"scaling_action"` // SCALE_UP, SCALE_DOWN, HOLD
	ConfidenceScore          float64  `json:"confidence_score"`
	PredictedPeakRPS         float64  `json:"predicted_peak_rps"`
	InventoryLockTriggered   bool     `json:"inventory_lock_triggered"`
	LockedChannels           []string `json:"locked_channels"`
	IdempotencyKey           string   `json:"idempotency_key,omitempty"`
	Reasoning                string   `json:"reasoning"`
	CooldownSecondsRemaining int      `json:"cooldown_seconds_remaining"`
	DecisionLatencyMs        float64  `json:"decision_latency_ms"`
	WatchdogStatus           string   `json:"watchdog_status"`
	GuardrailsPassed         bool     `json:"guardrails_passed"`
}
