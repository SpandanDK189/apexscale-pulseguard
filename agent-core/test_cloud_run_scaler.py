"""Unit tests for keyless GCPAuthProvider, CloudRunAdminClient, and live-scale agent wiring."""

from __future__ import annotations

from datetime import datetime, timezone
import json
import os
from pathlib import Path
import sys
import tempfile
import unittest

import httpx

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))

from agent_loop import PulseGuardAgent
from cloud_run_scaler import CloudRunAdminClient, FAILSAFE_STATUS
from gcp_auth import GCPAuthProvider
from models import AgentDecision, TelemetryWindow


class StaticAuthProvider:
    def __init__(self, token: str = "test-token", error: Exception | None = None) -> None:
        self._token = token
        self._error = error

    def get_token(self, timeout_sec: float = 1.5) -> str:
        if self._error is not None:
            raise self._error
        return self._token


class TestGCPAuthProvider(unittest.TestCase):
    def test_workload_identity_metadata_and_caching(self) -> None:
        calls = {"token": 0}

        def handler(request: httpx.Request) -> httpx.Response:
            self.assertEqual(request.headers.get("Metadata-Flavor"), "Google")
            if request.url.path == "/computeMetadata/v1/instance/service-accounts/default/token":
                calls["token"] += 1
                return httpx.Response(200, json={"access_token": "wi-py-token", "expires_in": 3600})
            if request.url.path == "/computeMetadata/v1/project/project-id":
                return httpx.Response(200, text="py-wi-proj")
            return httpx.Response(404)

        provider = GCPAuthProvider(
            metadata_base_url="http://metadata.local",
            default_adc_path="/nonexistent/adc.json",
            transport=httpx.MockTransport(handler),
        )
        self.assertEqual(provider.auth_mode, "workload_identity")
        self.assertEqual(provider.project_id, "py-wi-proj")
        self.assertEqual(provider.get_token(), "wi-py-token")
        self.assertEqual(provider.get_token(), "wi-py-token")
        self.assertEqual(calls["token"], 1)

    def test_authorized_user_adc_file(self) -> None:
        def handler(request: httpx.Request) -> httpx.Response:
            if request.url.host == "metadata.local":
                return httpx.Response(404)
            if request.url.path == "/token":
                body = request.content.decode("utf-8")
                self.assertIn("grant_type=refresh_token", body)
                self.assertIn("refresh_token=rt-py", body)
                return httpx.Response(200, json={"access_token": "adc-py-token", "expires_in": 3600})
            return httpx.Response(404)

        with tempfile.TemporaryDirectory() as tmp:
            adc_path = Path(tmp) / "adc.json"
            adc_path.write_text(
                json.dumps(
                    {
                        "type": "authorized_user",
                        "client_id": "cid",
                        "client_secret": "csecret",
                        "refresh_token": "rt-py",
                        "quota_project_id": "py-adc-proj",
                    }
                ),
                encoding="utf-8",
            )
            provider = GCPAuthProvider(
                metadata_base_url="http://metadata.local",
                token_endpoint="https://oauth.local/token",
                default_adc_path=str(adc_path),
                transport=httpx.MockTransport(handler),
            )
            self.assertEqual(provider.auth_mode, "gcloud_adc")
            self.assertEqual(provider.project_id, "py-adc-proj")
            self.assertEqual(provider.get_token(), "adc-py-token")

    def test_graceful_none_mode(self) -> None:
        def handler(request: httpx.Request) -> httpx.Response:
            return httpx.Response(404)

        provider = GCPAuthProvider(
            metadata_base_url="http://metadata.local",
            default_adc_path="/nonexistent/adc.json",
            transport=httpx.MockTransport(handler),
        )
        self.assertEqual(provider.auth_mode, "none")
        with self.assertRaises(RuntimeError):
            provider.get_token()


class TestCloudRunAdminClient(unittest.TestCase):
    def _surge_decision(self, recommended: int = 25, confidence: float = 0.94) -> AgentDecision:
        return AgentDecision(
            surge_detected=True,
            confidence_score=confidence,
            predicted_peak_rps=220.0,
            recommended_min_instances=recommended if recommended <= 15 else 15,
            lock_external_inventory=False,
            reasoning="Flash sale ramp detected",
            action_required=True,
        )

    def test_dry_run_guard_skips_http(self) -> None:
        called = {"count": 0}

        def handler(request: httpx.Request) -> httpx.Response:
            called["count"] += 1
            return httpx.Response(200)

        client = CloudRunAdminClient(
            project_id="pulseguard-apexscale",
            region="asia-south1",
            service_name="pulseguard-store",
            live_scale=False,
            auth_provider=StaticAuthProvider("tok"),
            transport=httpx.MockTransport(handler),
        )
        res = client.patch_min_instances(self._surge_decision(recommended=6), previous_min=1)
        self.assertEqual(res.status, "DRY_RUN_APPLIED")
        self.assertTrue(res.applied)
        self.assertEqual(res.min_instances, 6)
        self.assertEqual(called["count"], 0)

    def test_live_patch_auth_and_clamping(self) -> None:
        captured: dict = {}

        def handler(request: httpx.Request) -> httpx.Response:
            captured["method"] = request.method
            captured["url"] = str(request.url)
            captured["auth"] = request.headers.get("Authorization")
            captured["body"] = json.loads(request.content.decode("utf-8"))
            return httpx.Response(200, json={"done": False})

        client = CloudRunAdminClient(
            project_id="pulseguard-apexscale",
            region="asia-south1",
            service_name="pulseguard-store",
            live_scale=True,
            base_url="https://run.local",
            auth_provider=StaticAuthProvider("live-py-tok"),
            transport=httpx.MockTransport(handler),
        )
        # Bypass Pydantic max validation to verify client-side hard clamping too.
        decision = self._surge_decision(recommended=15, confidence=0.95).model_copy(
            update={"recommended_min_instances": 25}
        )
        res = client.patch_min_instances(decision, previous_min=2)
        self.assertEqual(res.status, "APPLIED")
        self.assertTrue(res.applied)
        self.assertFalse(res.failsafe_engaged)
        self.assertEqual(res.min_instances, 15)
        self.assertEqual(captured["method"], "PATCH")
        self.assertEqual(
            captured["url"],
            "https://run.local/v2/projects/pulseguard-apexscale/locations/asia-south1/"
            "services/pulseguard-store?updateMask=template.scaling.minInstanceCount",
        )
        self.assertEqual(captured["auth"], "Bearer live-py-tok")
        self.assertEqual(captured["body"]["template"]["scaling"]["minInstanceCount"], 15)

    def test_confidence_gate_holds(self) -> None:
        client = CloudRunAdminClient(
            project_id="pulseguard-apexscale",
            region="asia-south1",
            service_name="pulseguard-store",
            live_scale=True,
            auth_provider=StaticAuthProvider("tok"),
        )
        res = client.patch_min_instances(self._surge_decision(confidence=0.70), previous_min=3)
        self.assertEqual(res.status, "IGNORED_LOW_CONFIDENCE")
        self.assertFalse(res.applied)
        self.assertEqual(res.min_instances, 3)

    def test_http_500_engages_failsafe(self) -> None:
        def handler(request: httpx.Request) -> httpx.Response:
            return httpx.Response(500, text="boom")

        client = CloudRunAdminClient(
            project_id="pulseguard-apexscale",
            region="asia-south1",
            service_name="pulseguard-store",
            live_scale=True,
            base_url="https://run.local",
            auth_provider=StaticAuthProvider("tok"),
            transport=httpx.MockTransport(handler),
        )
        res = client.patch_min_instances(self._surge_decision(recommended=8), previous_min=2)
        self.assertTrue(res.failsafe_engaged)
        self.assertEqual(res.status, FAILSAFE_STATUS)
        self.assertFalse(res.applied)
        self.assertEqual(res.min_instances, 2)

    def test_auth_error_engages_failsafe(self) -> None:
        client = CloudRunAdminClient(
            project_id="pulseguard-apexscale",
            region="asia-south1",
            service_name="pulseguard-store",
            live_scale=True,
            auth_provider=StaticAuthProvider(error=RuntimeError("no creds")),
        )
        res = client.patch_min_instances(self._surge_decision(recommended=6), previous_min=1)
        self.assertTrue(res.failsafe_engaged)
        self.assertEqual(res.status, FAILSAFE_STATUS)
        self.assertEqual(res.min_instances, 1)

    def test_agent_loop_live_scale_integration(self) -> None:
        def handler(request: httpx.Request) -> httpx.Response:
            return httpx.Response(200, json={"done": False})

        cr_client = CloudRunAdminClient(
            project_id="pulseguard-apexscale",
            region="asia-south1",
            service_name="pulseguard-store",
            live_scale=True,
            base_url="https://run.local",
            auth_provider=StaticAuthProvider("agent-tok"),
            transport=httpx.MockTransport(handler),
        )
        agent = PulseGuardAgent(
            cloud_run_service="pulseguard-store",
            live_scale=True,
            gcp_project="pulseguard-apexscale",
            gcp_region="asia-south1",
            cloud_run_client=cr_client,
        )
        window = TelemetryWindow(
            timestamp=datetime.now(timezone.utc).isoformat(),
            current_rps=60.0,
            delta_rps=50.0,
            p50_latency_ms=300.0,
            p95_latency_ms=490.0,
            latency_slope=30.0,
            error_rate_5xx=0.02,
            active_instances=1,
            current_concurrency_per_instance=8.5,
            marketplace_webhook_lag_ms=200.0,
        )
        decision, report = agent.run_single_tick(window)
        self.assertTrue(decision.action_required)
        self.assertGreater(agent.current_instances, 1)
        self.assertEqual(agent.current_instances, decision.recommended_min_instances)
        self.assertFalse(decision.failsafe_active)
        self.assertTrue(report.watchdog_status.startswith("PASS"))


if __name__ == "__main__":
    unittest.main()
