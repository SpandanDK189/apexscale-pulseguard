package scaler

import "context"

// Actuator abstracts proactive scaling targets (Cloud Run, GKE HPA/KEDA, etc.)
// behind a single deterministic guardrail contract.
type Actuator interface {
	ApplyDecision(ctx context.Context, decision AgentDecision) ScalingResult
	CurrentMinInstances() int
	TargetServiceName() string
	KillSwitch() KillSwitch
	AuditLogger() AuditLogger
}

// ClampMaxReplicasCeiling enforces the non-negotiable ceiling (max_instances <= 30)
// and keeps an explicit ceiling at or above HardMaxInstances (15).
func ClampMaxReplicasCeiling(target int) int {
	if target <= 0 {
		return 0
	}
	if target < HardMaxInstances {
		return HardMaxInstances
	}
	if target > HardCeilingMaxInstance {
		return HardCeilingMaxInstance
	}
	return target
}
