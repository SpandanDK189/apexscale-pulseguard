import asyncio
import json
from pathlib import Path
import tempfile
import unittest

import httpx

import trace_replay as tr


SAMPLE_DIR = Path(__file__).resolve().parent / "sample_traces"


def _make_wave_events(
    duration_sec: int,
    upstream_start: int | None,
    checkout_start: int | None,
    base_up: int = 2,
    surge_up: int = 16,
    base_ch: int = 1,
    surge_ch: int = 16,
) -> list[tr.TraceEvent]:
    events: list[tr.TraceEvent] = []
    for sec in range(duration_sec):
        n_up = surge_up if (upstream_start is not None and sec >= upstream_start) else base_up
        n_ch = surge_ch if (checkout_start is not None and sec >= checkout_start) else base_ch
        for i in range(n_up):
            events.append(
                tr.TraceEvent(
                    offset_sec=sec + (i / max(1, n_up)) * 0.8,
                    endpoint="/api/products",
                    method="GET",
                    channel="amazon",
                    sku="PROD-FLASH-001",
                    quantity=1,
                    stage="upstream",
                )
            )
        for i in range(n_ch):
            events.append(
                tr.TraceEvent(
                    offset_sec=sec + (i / max(1, n_ch)) * 0.8,
                    endpoint="/api/checkout",
                    method="POST",
                    channel="d2c",
                    sku="PROD-FLASH-001",
                    quantity=1,
                    stage="checkout",
                )
            )
    events.sort(key=lambda e: e.offset_sec)
    return events


class TraceReplayTests(unittest.TestCase):
    def test_load_csv_and_jsonl_timestamp_formats(self):
        with tempfile.TemporaryDirectory() as tmp:
            tmp_path = Path(tmp)

            csv_file = tmp_path / "trace.csv"
            csv_file.write_text(
                "timestamp,endpoint,method,channel,sku,quantity\n"
                "2026-12-25T10:00:05Z,/api/checkout,POST,flipkart,PROD-FLASH-001,2\n"
                "2026-12-25T10:00:00Z,/api/products,GET,amazon,PROD-FLASH-001,1\n"
                "2026-12-25T10:00:02Z,/cart/add,,ondc,,\n",
                encoding="utf-8",
            )
            csv_events = tr.load_trace(csv_file)
            self.assertEqual(len(csv_events), 3)
            self.assertEqual([e.offset_sec for e in csv_events], [0.0, 2.0, 5.0])
            self.assertEqual([e.stage for e in csv_events], ["upstream", "upstream", "checkout"])
            self.assertEqual(csv_events[2].quantity, 2)
            self.assertEqual(csv_events[1].method, "GET")

            jsonl_file = tmp_path / "trace.jsonl"
            lines = [
                json.dumps({"timestamp": 1700000010000, "endpoint": "/order/create", "channel": "myntra"}),
                json.dumps({"timestamp": 1700000000000, "endpoint": "/catalog/phones", "channel": "d2c"}),
                json.dumps({"timestamp": 1700000005000, "endpoint": "/static/logo.png"}),
            ]
            jsonl_file.write_text("\n".join(lines) + "\n", encoding="utf-8")
            j_events = tr.load_trace(jsonl_file)
            self.assertEqual([e.offset_sec for e in j_events], [0.0, 5.0, 10.0])
            self.assertEqual([e.stage for e in j_events], ["upstream", "other", "checkout"])
            self.assertEqual(j_events[2].method, "POST")

    def test_sample_early_browse_surge_validates_cloud_run_only(self):
        path = SAMPLE_DIR / "sample_early_browse_surge.csv"
        events = tr.load_trace(path)
        res = tr.analyze_trace_events(events, source_name=path.name)
        self.assertEqual(res["verdict"], "VALIDATED_CLOUD_RUN_ONLY")
        self.assertTrue(res["beats_cloud_run"])
        self.assertFalse(res["beats_gke"])
        self.assertIsNotNone(res["lead_time_sec"])
        self.assertGreaterEqual(res["lead_time_sec"], 35.0)
        self.assertLessEqual(res["lead_time_sec"], 55.0)

    def test_sample_instant_checkout_drop_recommends_pivot(self):
        path = SAMPLE_DIR / "sample_instant_checkout_drop.jsonl"
        events = tr.load_trace(path)
        res = tr.analyze_trace_events(events, source_name=path.name)
        self.assertEqual(res["verdict"], "PIVOT_RECOMMENDED")
        self.assertFalse(res["beats_cloud_run"])
        self.assertFalse(res["beats_gke"])
        self.assertIsNotNone(res["lead_time_sec"])
        self.assertLessEqual(res["lead_time_sec"], 15.0)
        self.assertEqual(len(res["pivot_options"]), 2)

    def test_gke_validation_and_insufficient_signal(self):
        gke_events = _make_wave_events(duration_sec=140, upstream_start=25, checkout_start=95)
        gke_res = tr.analyze_trace_events(gke_events, source_name="gke_case")
        self.assertEqual(gke_res["verdict"], "VALIDATED_CLOUD_RUN_AND_GKE")
        self.assertTrue(gke_res["beats_cloud_run"])
        self.assertTrue(gke_res["beats_gke"])
        self.assertGreater(gke_res["lead_time_sec"], 60.0)

        flat_events = _make_wave_events(duration_sec=60, upstream_start=None, checkout_start=None)
        flat_res = tr.analyze_trace_events(flat_events, source_name="flat_case")
        self.assertEqual(flat_res["verdict"], "INSUFFICIENT_SIGNAL")
        self.assertIsNone(flat_res["lead_time_sec"])

    def test_multi_trace_median_aggregation(self):
        with tempfile.TemporaryDirectory() as tmp:
            tmp_path = Path(tmp)
            specs = [
                ("t1.jsonl", 100, 25, 35),  # ~10s lead
                ("t2.jsonl", 120, 25, 70),  # ~45s lead
                ("t3.jsonl", 140, 25, 95),  # ~70s lead
            ]
            paths = []
            for name, dur, up_s, ch_s in specs:
                evs = _make_wave_events(dur, up_s, ch_s)
                p = tmp_path / name
                with p.open("w", encoding="utf-8") as fh:
                    for ev in evs:
                        fh.write(json.dumps({
                            "offset_sec": ev.offset_sec,
                            "endpoint": ev.endpoint,
                            "method": ev.method,
                            "channel": ev.channel,
                        }) + "\n")
                paths.append(p)

            report = tr.analyze_traces(paths)
            agg = report["aggregate"]
            self.assertEqual(agg["count"], 3)
            self.assertEqual(agg["valid_count"], 3)
            self.assertTrue(agg["beats_cloud_run"])
            self.assertFalse(agg["beats_gke"])
            self.assertEqual(agg["verdict"], "VALIDATED_CLOUD_RUN_ONLY")
            self.assertGreaterEqual(agg["median_lead_time_sec"], 35.0)
            self.assertLessEqual(agg["median_lead_time_sec"], 55.0)

    def test_replay_trace_with_mock_transport(self):
        seen_requests: list[tuple[str, str, str]] = []

        def handler(request: httpx.Request) -> httpx.Response:
            seen_requests.append((request.method, request.url.path, request.headers.get("X-Client-Channel", "")))
            if request.url.path == "/api/checkout":
                if len(seen_requests) == 2:
                    return httpx.Response(503, json={"detail": "saturated"})
                if len(seen_requests) == 3:
                    return httpx.Response(409, json={"detail": "locked"})
                return httpx.Response(200, json={"success": True})
            return httpx.Response(200, json={"products": []})

        events = [
            tr.TraceEvent(0.0, "/catalog/sale", "GET", "amazon", "PROD-FLASH-001", 1, "upstream"),
            tr.TraceEvent(0.02, "/order/buy", "POST", "flipkart", "PROD-FLASH-001", 1, "checkout"),
            tr.TraceEvent(0.04, "/order/buy", "POST", "ondc", "PROD-FLASH-001", 1, "checkout"),
            tr.TraceEvent(0.06, "/order/buy", "POST", "d2c", "PROD-FLASH-001", 1, "checkout"),
        ]
        result = asyncio.run(
            tr.replay_trace(
                events,
                target_url="http://mock.local",
                speed=2.0,
                upstream_warning_sec=0,
                transport=httpx.MockTransport(handler),
            )
        )
        self.assertEqual(result["total_requests"], 4)
        self.assertEqual(result["totals"]["200"], 2)
        self.assertEqual(result["totals"]["503"], 1)
        self.assertEqual(result["totals"]["409"], 1)
        self.assertIsNotNone(result["first_503_sec"])
        self.assertIsNotNone(result["live_lead_time_sec"])
        self.assertIn(("GET", "/api/products", "amazon"), seen_requests)
        self.assertIn(("POST", "/api/checkout", "flipkart"), seen_requests)


if __name__ == "__main__":
    unittest.main()
