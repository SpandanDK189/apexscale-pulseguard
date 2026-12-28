"""Guarded Google Cloud Run Admin API v2 client for proactive min_instances scaling."""

from __future__ import annotations

from dataclasses import dataclass
import os
import time
from typing import Optional

import httpx

from gcp_auth import GCPAuthProvider
from models import AgentDecision

HARD_MIN_INSTANCES = 1
HARD_MAX_INSTANCES = 15
MIN_CONFIDENCE_THRESHOLD = 0.85
DEFAULT_CLOUD_RUN_BASE_URL = "https://run.googleapis.com"
DEFAULT_TIMEOUT_SEC = 1.8
FAILSAFE_STATUS = "FAILSAFE_ENGAGED: Native Autoscaler Active"


def clamp_min_instances(target: int) -> int:
    """Enforce non-negotiable Cloud Run min_instances bounds [1, 15]."""
    return max(HARD_MIN_INSTANCES, min(HARD_MAX_INSTANCES, int(target)))


@dataclass
class ScalingMutationResult:
    status: str
    applied: bool
    target_service: str
    previous_min: int
    min_instances: int
    execution_ms: float
    failsafe_engaged: bool
    reasoning: str
    mode: str  # "live" | "dry_run"


class CloudRunAdminClient:
    """Patches Cloud Run v2 minInstanceCount behind an explicit live_scale=True guard."""

    def __init__(
        self,
        project_id: Optional[str] = None,
        region: Optional[str] = None,
        service_name: str = "pulseguard-store",
        live_scale: bool = False,
        auth_provider: Optional[GCPAuthProvider] = None,
        base_url: str = DEFAULT_CLOUD_RUN_BASE_URL,
        timeout_sec: float = DEFAULT_TIMEOUT_SEC,
        transport: Optional[httpx.BaseTransport] = None,
    ) -> None:
        self.project_id = (
            (project_id or "").strip()
            or os.environ.get("GCP_PROJECT_ID", "").strip()
            or os.environ.get("GOOGLE_CLOUD_PROJECT", "").strip()
        )
        self.region = (region or os.environ.get("GCP_REGION", "asia-south1")).strip()
        self.service_name = service_name.strip()
        self.live_scale = bool(live_scale)
        self.base_url = base_url.rstrip("/")
        self.timeout_sec = min(float(timeout_sec), 1.9)
        self._transport = transport
        self._auth_provider = auth_provider

    def _get_auth_provider(self) -> GCPAuthProvider:
        if self._auth_provider is None:
            self._auth_provider = GCPAuthProvider(project_id=self.project_id or None)
        return self._auth_provider

    def patch_min_instances(self, decision: AgentDecision, previous_min: int) -> ScalingMutationResult:
        """Apply deterministic guardrails and optionally PATCH Cloud Run Admin API v2."""
        start = time.perf_counter()
        prev = clamp_min_instances(previous_min)
        mode = "live" if self.live_scale else "dry_run"

        if decision.confidence_score < MIN_CONFIDENCE_THRESHOLD:
            return ScalingMutationResult(
                status="IGNORED_LOW_CONFIDENCE",
                applied=False,
                target_service=self.service_name,
                previous_min=prev,
                min_instances=prev,
                execution_ms=(time.perf_counter() - start) * 1000.0,
                failsafe_engaged=False,
                reasoning=(
                    f"Confidence {decision.confidence_score:.2f} below threshold "
                    f"{MIN_CONFIDENCE_THRESHOLD:.2f}; holding at {prev}."
                ),
                mode=mode,
            )

        if not decision.action_required:
            return ScalingMutationResult(
                status="NO_ACTION_REQUIRED",
                applied=False,
                target_service=self.service_name,
                previous_min=prev,
                min_instances=prev,
                execution_ms=(time.perf_counter() - start) * 1000.0,
                failsafe_engaged=False,
                reasoning=decision.reasoning,
                mode=mode,
            )

        target = clamp_min_instances(decision.recommended_min_instances)

        if not self.live_scale:
            return ScalingMutationResult(
                status="DRY_RUN_APPLIED",
                applied=True,
                target_service=self.service_name,
                previous_min=prev,
                min_instances=target,
                execution_ms=(time.perf_counter() - start) * 1000.0,
                failsafe_engaged=False,
                reasoning=decision.reasoning,
                mode="dry_run",
            )

        if not (self.project_id and self.region and self.service_name):
            return ScalingMutationResult(
                status=FAILSAFE_STATUS,
                applied=False,
                target_service=self.service_name,
                previous_min=prev,
                min_instances=prev,
                execution_ms=(time.perf_counter() - start) * 1000.0,
                failsafe_engaged=True,
                reasoning=(
                    "Missing Cloud Run target config (project_id, region, or service_name) "
                    "for --live-scale."
                ),
                mode="live",
            )

        try:
            provider = self._get_auth_provider()
            token = provider.get_token(timeout_sec=min(self.timeout_sec, 1.0))
        except Exception as exc:
            return ScalingMutationResult(
                status=FAILSAFE_STATUS,
                applied=False,
                target_service=self.service_name,
                previous_min=prev,
                min_instances=prev,
                execution_ms=(time.perf_counter() - start) * 1000.0,
                failsafe_engaged=True,
                reasoning=f"GCP authentication failed: {exc}",
                mode="live",
            )

        elapsed_sec = time.perf_counter() - start
        remaining_timeout = max(0.1, self.timeout_sec - elapsed_sec)
        url = (
            f"{self.base_url}/v2/projects/{self.project_id}/locations/{self.region}"
            f"/services/{self.service_name}?updateMask=template.scaling.minInstanceCount"
        )
        payload = {"template": {"scaling": {"minInstanceCount": target}}}
        headers = {
            "Authorization": f"Bearer {token}",
            "Content-Type": "application/json",
        }

        try:
            with httpx.Client(timeout=remaining_timeout, transport=self._transport) as client:
                resp = client.patch(url, json=payload, headers=headers)
            if resp.status_code >= 400:
                return ScalingMutationResult(
                    status=FAILSAFE_STATUS,
                    applied=False,
                    target_service=self.service_name,
                    previous_min=prev,
                    min_instances=prev,
                    execution_ms=(time.perf_counter() - start) * 1000.0,
                    failsafe_engaged=True,
                    reasoning=f"Cloud Run API returned HTTP {resp.status_code}: {resp.text[:200]}",
                    mode="live",
                )
        except Exception as exc:
            return ScalingMutationResult(
                status=FAILSAFE_STATUS,
                applied=False,
                target_service=self.service_name,
                previous_min=prev,
                min_instances=prev,
                execution_ms=(time.perf_counter() - start) * 1000.0,
                failsafe_engaged=True,
                reasoning=f"Cloud Run API request error: {exc}",
                mode="live",
            )

        return ScalingMutationResult(
            status="APPLIED",
            applied=True,
            target_service=self.service_name,
            previous_min=prev,
            min_instances=target,
            execution_ms=(time.perf_counter() - start) * 1000.0,
            failsafe_engaged=False,
            reasoning=decision.reasoning,
            mode="live",
        )
