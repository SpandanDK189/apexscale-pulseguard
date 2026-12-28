#!/usr/bin/env python3
"""
PulseGuard Real Traffic Trace Replay Runner & Cold-Start Lead-Time Analyzer (SN-04)

Purpose:
  Empirically validate Phase 1's core hypothesis (ROADMAP.md Section 1):
    Does upstream browsing/catalog/cart acceleration arrive early enough
    to beat container/node cold starts (Cloud Run ~30s, GKE ~60s+)?

Features:
  - Offline analysis (zero third-party dependencies): CSV / JSONL / NDJSON traces
  - Flexible timestamp parsing: relative offset_sec / t, ISO-8601, epoch s / ms
  - Onset detection (3s rolling mean), peak lag, and Pearson cross-correlation lag
  - Multi-trace median aggregation with Phase 1 Go / Pivot verdict
  - Optional live HTTP replay (`--replay`) via httpx.AsyncClient (lazy-imported)
"""

from __future__ import annotations

import argparse
import asyncio
import csv
from dataclasses import asdict, dataclass
from datetime import datetime, timezone
import json
import math
from pathlib import Path
import statistics
import sys
import time
from typing import Any, Callable, Iterable, Sequence
import uuid

try:
    sys.stdout.reconfigure(encoding="utf-8")
    sys.stderr.reconfigure(encoding="utf-8")
except (AttributeError, OSError):
    pass

DEFAULT_UPSTREAM_PATTERNS: tuple[str, ...] = (
    "/products",
    "/catalog",
    "/browse",
    "/search",
    "/cart",
    "/home",
    "/category",
)

DEFAULT_CHECKOUT_PATTERNS: tuple[str, ...] = (
    "/checkout",
    "/order",
    "/payment",
    "/pay",
    "/purchase",
)

SUPPORTED_EXTENSIONS = {".csv", ".jsonl", ".ndjson"}
DEFAULT_SKU = "PROD-FLASH-001"
DEFAULT_CHANNEL = "d2c"

PIVOT_OPTIONS = [
    "Option A (ROADMAP.md): Pre-warm from marketing calendars, webhook events, or campaign signals.",
    "Option B (ROADMAP.md): Focus strictly on high-concurrency inventory contention & multi-channel stock locking.",
]


@dataclass(frozen=True)
class TraceEvent:
    offset_sec: float
    endpoint: str
    method: str
    channel: str
    sku: str
    quantity: int
    stage: str  # "upstream" | "checkout" | "other"


@dataclass(frozen=True)
class AnalysisConfig:
    baseline_window_sec: int | None = None
    rolling_window_sec: int = 3
    upstream_multiplier: float = 2.5
    checkout_multiplier: float = 2.5
    min_delta_rps: float = 10.0
    capacity_rps: float | None = None
    cloud_run_cold_start_sec: float = 30.0
    gke_cold_start_sec: float = 60.0
    upstream_patterns: tuple[str, ...] = DEFAULT_UPSTREAM_PATTERNS
    checkout_patterns: tuple[str, ...] = DEFAULT_CHECKOUT_PATTERNS


def classify_stage(
    endpoint: str,
    upstream_patterns: Sequence[str] = DEFAULT_UPSTREAM_PATTERNS,
    checkout_patterns: Sequence[str] = DEFAULT_CHECKOUT_PATTERNS,
) -> str:
    """Classify an endpoint path into 'checkout', 'upstream', or 'other'."""
    path_low = (endpoint or "").strip().lower()
    if any(pat.lower() in path_low for pat in checkout_patterns):
        return "checkout"
    if any(pat.lower() in path_low for pat in upstream_patterns):
        return "upstream"
    return "other"


def _parse_numeric_timestamp(value: Any) -> float | None:
    if isinstance(value, bool):
        return None
    if isinstance(value, (int, float)):
        num = float(value)
    elif isinstance(value, str):
        raw = value.strip()
        if not raw:
            return None
        try:
            num = float(raw)
        except ValueError:
            return None
    else:
        return None
    if not math.isfinite(num):
        return None
    # Epoch milliseconds (> ~year 2001 in ms? Actually 1e11 ms is ~1973-03-03; safe above 5138)
    if abs(num) > 1e11:
        num /= 1000.0
    return num


def _parse_timestamp_value(row: dict[str, Any]) -> tuple[float, bool]:
    """Return (raw_seconds, is_relative)."""
    for rel_key in ("offset_sec", "t"):
        if rel_key in row and row[rel_key] not in (None, ""):
            num = _parse_numeric_timestamp(row[rel_key])
            if num is None:
                raise ValueError(f"Invalid numeric {rel_key}: {row[rel_key]!r}")
            return num, True

    ts_raw = row.get("timestamp")
    if ts_raw in (None, ""):
        raise ValueError(f"Row missing timestamp / offset_sec / t: {row!r}")

    num = _parse_numeric_timestamp(ts_raw)
    if num is not None:
        return num, False

    if isinstance(ts_raw, str):
        iso = ts_raw.strip()
        if iso.endswith("Z"):
            iso = iso[:-1] + "+00:00"
        dt = datetime.fromisoformat(iso)
        if dt.tzinfo is None:
            dt = dt.replace(tzinfo=timezone.utc)
        return dt.timestamp(), False

    raise ValueError(f"Unsupported timestamp value: {ts_raw!r}")


def _row_to_event_raw(
    row: dict[str, Any],
    upstream_patterns: Sequence[str],
    checkout_patterns: Sequence[str],
) -> tuple[float, bool, str, str, str, str, int, str]:
    raw_ts, is_rel = _parse_timestamp_value(row)
    endpoint = str(row.get("endpoint") or row.get("path") or row.get("url") or "/").strip()
    if not endpoint.startswith("/"):
        endpoint = "/" + endpoint

    stage = classify_stage(endpoint, upstream_patterns, checkout_patterns)
    method_raw = row.get("method") or row.get("http_method") or ""
    method = str(method_raw).strip().upper()
    if not method:
        method = "POST" if stage == "checkout" else "GET"

    channel = str(row.get("channel") or DEFAULT_CHANNEL).strip() or DEFAULT_CHANNEL
    sku = str(row.get("sku") or row.get("product_id") or DEFAULT_SKU).strip() or DEFAULT_SKU

    qty_raw = row.get("quantity")
    try:
        quantity = int(qty_raw) if qty_raw not in (None, "") else 1
    except (TypeError, ValueError):
        quantity = 1
    quantity = max(1, min(5, quantity))

    return raw_ts, is_rel, endpoint, method, channel, sku, quantity, stage


def _detect_format(path: Path, fmt: str | None) -> str:
    if fmt:
        norm = fmt.strip().lower()
        if norm in ("csv", "jsonl", "ndjson"):
            return "jsonl" if norm == "ndjson" else norm
        raise ValueError(f"Unsupported trace format: {fmt!r} (expected csv or jsonl)")
    ext = path.suffix.lower()
    if ext == ".csv":
        return "csv"
    if ext in (".jsonl", ".ndjson"):
        return "jsonl"
    raise ValueError(f"Cannot infer format from extension {ext!r} for {path}. Pass --format csv|jsonl.")


def load_trace(
    path: str | Path,
    fmt: str | None = None,
    upstream_patterns: Sequence[str] = DEFAULT_UPSTREAM_PATTERNS,
    checkout_patterns: Sequence[str] = DEFAULT_CHECKOUT_PATTERNS,
) -> list[TraceEvent]:
    """Load and normalize a CSV or JSONL/NDJSON traffic trace sorted chronologically."""
    trace_path = Path(path)
    resolved_fmt = _detect_format(trace_path, fmt)

    raw_rows: list[dict[str, Any]] = []
    with trace_path.open("r", encoding="utf-8") as fh:
        if resolved_fmt == "csv":
            reader = csv.DictReader(fh)
            for row in reader:
                if not row:
                    continue
                if all(v is None or str(v).strip() == "" for v in row.values()):
                    continue
                raw_rows.append(row)
        else:
            for line_no, line in enumerate(fh, start=1):
                stripped = line.strip()
                if not stripped or stripped.startswith("#"):
                    continue
                parsed = json.loads(stripped)
                if not isinstance(parsed, dict):
                    raise ValueError(f"{trace_path}:{line_no}: expected JSON object per line")
                raw_rows.append(parsed)

    if not raw_rows:
        return []

    parsed_items = [
        _row_to_event_raw(row, upstream_patterns, checkout_patterns)
        for row in raw_rows
    ]
    min_ts = min(item[0] for item in parsed_items)

    events = [
        TraceEvent(
            offset_sec=round(item[0] - min_ts, 6),
            endpoint=item[2],
            method=item[3],
            channel=item[4],
            sku=item[5],
            quantity=item[6],
            stage=item[7],
        )
        for item in parsed_items
    ]
    events.sort(key=lambda ev: ev.offset_sec)
    return events


def expand_trace_paths(targets: Sequence[str | Path]) -> list[Path]:
    """Expand files and directories (containing .csv/.jsonl/.ndjson) into ordered paths."""
    resolved: list[Path] = []
    for target in targets:
        p = Path(target)
        if p.is_dir():
            children = sorted(
                child for child in p.iterdir()
                if child.is_file() and child.suffix.lower() in SUPPORTED_EXTENSIONS
            )
            resolved.extend(children)
        elif p.is_file():
            resolved.append(p)
        else:
            raise FileNotFoundError(f"Trace path not found: {p}")
    return resolved


def _rolling_mean(series: Sequence[float], window: int) -> list[float]:
    if not series:
        return []
    w = max(1, window)
    out: list[float] = []
    running = 0.0
    for idx, val in enumerate(series):
        running += val
        if idx >= w:
            running -= series[idx - w]
            out.append(running / w)
        else:
            out.append(running / (idx + 1))
    return out


def _pearson(xs: Sequence[float], ys: Sequence[float]) -> float:
    n = len(xs)
    if n < 2:
        return 0.0
    mx = sum(xs) / n
    my = sum(ys) / n
    num = sum((a - mx) * (b - my) for a, b in zip(xs, ys))
    dx = math.sqrt(sum((a - mx) ** 2 for a in xs))
    dy = math.sqrt(sum((b - my) ** 2 for b in ys))
    if dx == 0.0 or dy == 0.0:
        return 0.0
    return num / (dx * dy)


def _compute_xcorr_lag(upstream: Sequence[float], checkout: Sequence[float], duration_sec: int) -> tuple[int, float]:
    max_lag = min(300, duration_sec // 2)
    best_lag = 0
    best_score = 0.0
    for lag in range(0, max_lag + 1):
        if lag == 0:
            x, y = upstream, checkout
        else:
            x, y = upstream[:-lag], checkout[lag:]
        if len(x) < 3:
            break
        score = _pearson(x, y)
        if score > best_score:
            best_score = score
            best_lag = lag
    return best_lag, round(best_score, 4)


def _classify_verdict(
    lead_time_sec: float | None,
    cloud_run_sec: float,
    gke_sec: float,
) -> tuple[str, bool, bool, list[str]]:
    if lead_time_sec is None:
        return "INSUFFICIENT_SIGNAL", False, False, []
    beats_cloud_run = lead_time_sec > cloud_run_sec
    beats_gke = lead_time_sec > gke_sec
    if beats_cloud_run and beats_gke:
        return "VALIDATED_CLOUD_RUN_AND_GKE", True, True, []
    if beats_cloud_run:
        return "VALIDATED_CLOUD_RUN_ONLY", True, False, []
    return "PIVOT_RECOMMENDED", False, False, list(PIVOT_OPTIONS)


def _percentile(sorted_vals: Sequence[float], pct: float) -> float:
    if not sorted_vals:
        return 0.0
    if len(sorted_vals) == 1:
        return float(sorted_vals[0])
    pos = (len(sorted_vals) - 1) * (pct / 100.0)
    lo = math.floor(pos)
    hi = math.ceil(pos)
    if lo == hi:
        return float(sorted_vals[lo])
    frac = pos - lo
    return float(sorted_vals[lo] + (sorted_vals[hi] - sorted_vals[lo]) * frac)


def analyze_trace_events(
    events: Sequence[TraceEvent],
    config: AnalysisConfig | None = None,
    source_name: str = "<memory>",
) -> dict[str, Any]:
    """Compute empirical upstream-to-checkout lead time and Phase 1 verdict."""
    cfg = config or AnalysisConfig()
    if not events:
        return {
            "source": source_name,
            "total_events": 0,
            "duration_sec": 0,
            "baseline_window_sec": 0,
            "upstream_warning_sec": None,
            "checkout_saturation_sec": None,
            "lead_time_sec": None,
            "peak_lag_sec": None,
            "xcorr_lag_sec": 0,
            "xcorr_score": 0.0,
            "beats_cloud_run": False,
            "beats_gke": False,
            "verdict": "INSUFFICIENT_SIGNAL",
            "pivot_options": [],
            "stage_counts": {"upstream": 0, "checkout": 0, "other": 0},
        }

    max_sec = int(math.floor(max(ev.offset_sec for ev in events)))
    duration_sec = max_sec + 1

    upstream_rps = [0.0] * duration_sec
    checkout_rps = [0.0] * duration_sec
    total_rps = [0.0] * duration_sec
    stage_counts = {"upstream": 0, "checkout": 0, "other": 0}

    for ev in events:
        bucket = int(math.floor(ev.offset_sec))
        total_rps[bucket] += 1.0
        stage_counts[ev.stage] = stage_counts.get(ev.stage, 0) + 1
        if ev.stage == "upstream":
            upstream_rps[bucket] += 1.0
        elif ev.stage == "checkout":
            checkout_rps[bucket] += 1.0

    baseline_end = (
        max(1, min(cfg.baseline_window_sec, max(1, duration_sec - 1)))
        if cfg.baseline_window_sec is not None
        else max(5, min(30, duration_sec // 5))
    )
    baseline_end = min(baseline_end, duration_sec)

    up_base = sum(upstream_rps[:baseline_end]) / baseline_end
    ch_base = sum(checkout_rps[:baseline_end]) / baseline_end

    up_threshold = max(up_base * cfg.upstream_multiplier, up_base + cfg.min_delta_rps)
    if cfg.capacity_rps is not None:
        ch_threshold = float(cfg.capacity_rps)
    else:
        ch_threshold = max(ch_base * cfg.checkout_multiplier, ch_base + cfg.min_delta_rps)

    up_roll = _rolling_mean(upstream_rps, cfg.rolling_window_sec)
    ch_roll = _rolling_mean(checkout_rps, cfg.rolling_window_sec)

    upstream_warning_sec: int | None = None
    checkout_saturation_sec: int | None = None
    for sec in range(baseline_end, duration_sec):
        if upstream_warning_sec is None and up_roll[sec] >= up_threshold:
            upstream_warning_sec = sec
        if checkout_saturation_sec is None and ch_roll[sec] >= ch_threshold:
            checkout_saturation_sec = sec

    lead_time_sec: float | None = None
    if upstream_warning_sec is not None and checkout_saturation_sec is not None:
        lead_time_sec = float(checkout_saturation_sec - upstream_warning_sec)

    up_peak_val = max(upstream_rps)
    ch_peak_val = max(checkout_rps)
    up_peak_sec = upstream_rps.index(up_peak_val) if up_peak_val > 0 else None
    ch_peak_sec = checkout_rps.index(ch_peak_val) if ch_peak_val > 0 else None
    peak_lag_sec = (
        float(ch_peak_sec - up_peak_sec)
        if up_peak_sec is not None and ch_peak_sec is not None
        else None
    )

    xcorr_lag_sec, xcorr_score = _compute_xcorr_lag(upstream_rps, checkout_rps, duration_sec)
    verdict, beats_cloud_run, beats_gke, pivot_options = _classify_verdict(
        lead_time_sec,
        cfg.cloud_run_cold_start_sec,
        cfg.gke_cold_start_sec,
    )

    return {
        "source": source_name,
        "total_events": len(events),
        "duration_sec": duration_sec,
        "baseline_window_sec": baseline_end,
        "stage_counts": stage_counts,
        "upstream_baseline_rps": round(up_base, 2),
        "checkout_baseline_rps": round(ch_base, 2),
        "upstream_threshold_rps": round(up_threshold, 2),
        "checkout_threshold_rps": round(ch_threshold, 2),
        "upstream_warning_sec": upstream_warning_sec,
        "checkout_saturation_sec": checkout_saturation_sec,
        "lead_time_sec": lead_time_sec,
        "upstream_peak_sec": up_peak_sec,
        "upstream_peak_rps": round(up_peak_val, 2),
        "checkout_peak_sec": ch_peak_sec,
        "checkout_peak_rps": round(ch_peak_val, 2),
        "peak_lag_sec": peak_lag_sec,
        "xcorr_lag_sec": xcorr_lag_sec,
        "xcorr_score": xcorr_score,
        "cloud_run_cold_start_sec": cfg.cloud_run_cold_start_sec,
        "gke_cold_start_sec": cfg.gke_cold_start_sec,
        "beats_cloud_run": beats_cloud_run,
        "beats_gke": beats_gke,
        "verdict": verdict,
        "pivot_options": pivot_options,
    }


def analyze_traces(
    paths: Sequence[str | Path],
    config: AnalysisConfig | None = None,
    fmt: str | None = None,
) -> dict[str, Any]:
    """Analyze multiple trace files and compute Phase 1 aggregate median verdict."""
    cfg = config or AnalysisConfig()
    results = []
    for path in paths:
        events = load_trace(
            path,
            fmt=fmt,
            upstream_patterns=cfg.upstream_patterns,
            checkout_patterns=cfg.checkout_patterns,
        )
        results.append(analyze_trace_events(events, cfg, source_name=str(path)))

    valid_leads = sorted(
        float(r["lead_time_sec"]) for r in results if r["lead_time_sec"] is not None
    )
    if valid_leads:
        median_lead = float(statistics.median(valid_leads))
        min_lead = valid_leads[0]
        max_lead = valid_leads[-1]
        p25_lead = _percentile(valid_leads, 25)
        p75_lead = _percentile(valid_leads, 75)
    else:
        median_lead = min_lead = max_lead = p25_lead = p75_lead = None

    overall_verdict, beats_cloud_run, beats_gke, pivot_options = _classify_verdict(
        median_lead,
        cfg.cloud_run_cold_start_sec,
        cfg.gke_cold_start_sec,
    )

    return {
        "generated_at": datetime.now(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ"),
        "config": asdict(cfg),
        "traces": results,
        "aggregate": {
            "count": len(results),
            "valid_count": len(valid_leads),
            "median_lead_time_sec": round(median_lead, 2) if median_lead is not None else None,
            "min_lead_time_sec": round(min_lead, 2) if min_lead is not None else None,
            "max_lead_time_sec": round(max_lead, 2) if max_lead is not None else None,
            "p25_lead_time_sec": round(p25_lead, 2) if p25_lead is not None else None,
            "p75_lead_time_sec": round(p75_lead, 2) if p75_lead is not None else None,
            "beats_cloud_run": beats_cloud_run,
            "beats_gke": beats_gke,
            "verdict": overall_verdict,
            "pivot_options": pivot_options,
        },
    }


async def replay_trace(
    events: Sequence[TraceEvent],
    target_url: str,
    speed: float = 1.0,
    preserve_paths: bool = False,
    concurrency_limit: int = 300,
    request_timeout_sec: float = 5.0,
    upstream_warning_sec: int | None = None,
    transport: Any | None = None,
    progress_cb: Callable[[str], None] | None = None,
) -> dict[str, Any]:
    """Replay trace events against an HTTP target using httpx.AsyncClient."""
    import httpx

    if speed <= 0:
        raise ValueError(f"speed must be > 0, got {speed}")

    base_url = target_url.rstrip("/")
    semaphore = asyncio.Semaphore(max(1, concurrency_limit))
    stats_by_sec: dict[int, dict[str, Any]] = {}
    first_503_sec: float | None = None
    all_latencies: list[float] = []
    totals = {"200": 0, "503": 0, "409": 0, "400": 0, "other": 0}
    lock = asyncio.Lock()

    start_mono = time.perf_counter()

    async def send_one(client: httpx.AsyncClient, ev: TraceEvent) -> None:
        nonlocal first_503_sec
        delay = max(0.0, (ev.offset_sec / speed) - (time.perf_counter() - start_mono))
        if delay > 0:
            await asyncio.sleep(delay)

        async with semaphore:
            if preserve_paths:
                url = f"{base_url}{ev.endpoint}"
                method = ev.method
            elif ev.stage == "checkout":
                url = f"{base_url}/api/checkout"
                method = "POST"
            else:
                url = f"{base_url}/api/products"
                method = "GET"

            headers = {"X-Client-Channel": ev.channel}
            req_start = time.perf_counter()
            try:
                if method == "POST":
                    payload = {
                        "sku": ev.sku,
                        "product_id": ev.sku,
                        "quantity": ev.quantity,
                        "channel": ev.channel,
                        "customer_id": f"trace-{uuid.uuid4().hex[:6]}",
                    }
                    resp = await client.post(url, json=payload, headers=headers, timeout=request_timeout_sec)
                else:
                    resp = await client.request(method, url, headers=headers, timeout=request_timeout_sec)
                status_code = resp.status_code
            except httpx.TimeoutException:
                status_code = 504
            except Exception:
                status_code = 599

            latency_ms = round((time.perf_counter() - req_start) * 1000.0, 2)
            trace_elapsed = (time.perf_counter() - start_mono) * speed
            sec_bucket = int(math.floor(ev.offset_sec))

            async with lock:
                all_latencies.append(latency_ms)
                bucket = stats_by_sec.setdefault(
                    sec_bucket,
                    {"200": 0, "503": 0, "409": 0, "400": 0, "other": 0, "latencies": []},
                )
                bucket["latencies"].append(latency_ms)
                key = str(status_code) if status_code in (200, 503, 409, 400) else "other"
                bucket[key] += 1
                totals[key] += 1
                if status_code == 503 and (first_503_sec is None or trace_elapsed < first_503_sec):
                    first_503_sec = trace_elapsed

    limits = httpx.Limits(
        max_keepalive_connections=min(200, concurrency_limit),
        max_connections=max(200, concurrency_limit + 50),
    )
    timeout = httpx.Timeout(max(5.0, request_timeout_sec), connect=3.0)
    client_kwargs: dict[str, Any] = {"limits": limits, "timeout": timeout}
    if transport is not None:
        client_kwargs["transport"] = transport

    async with httpx.AsyncClient(**client_kwargs) as client:
        tasks = [asyncio.create_task(send_one(client, ev)) for ev in events]
        if tasks:
            await asyncio.gather(*tasks)

    sorted_lats = sorted(all_latencies)
    per_second = {}
    for sec in sorted(stats_by_sec):
        b = stats_by_sec[sec]
        blats = sorted(b["latencies"])
        per_second[str(sec)] = {
            "200": b["200"],
            "503": b["503"],
            "409": b["409"],
            "400": b["400"],
            "other": b["other"],
            "p50_ms": round(_percentile(blats, 50), 2),
            "p95_ms": round(_percentile(blats, 95), 2),
        }

    live_lead_time_sec = (
        round(first_503_sec - upstream_warning_sec, 2)
        if first_503_sec is not None and upstream_warning_sec is not None
        else None
    )

    result = {
        "target_url": base_url,
        "speed": speed,
        "preserve_paths": preserve_paths,
        "total_requests": len(events),
        "totals": totals,
        "p50_latency_ms": round(_percentile(sorted_lats, 50), 2),
        "p95_latency_ms": round(_percentile(sorted_lats, 95), 2),
        "first_503_sec": round(first_503_sec, 2) if first_503_sec is not None else None,
        "upstream_warning_sec": upstream_warning_sec,
        "live_lead_time_sec": live_lead_time_sec,
        "per_second": per_second,
    }
    if progress_cb:
        progress_cb(
            f"Replayed {len(events)} requests -> 200={totals['200']} 503={totals['503']} "
            f"409={totals['409']} 400={totals['400']} P95={result['p95_latency_ms']}ms "
            f"first_503_sec={result['first_503_sec']}"
        )
    return result


def _fmt_num(val: float | int | None, suffix: str = "") -> str:
    if val is None:
        return "—"
    if isinstance(val, float):
        return f"{val:.1f}{suffix}"
    return f"{val}{suffix}"


def print_report(report: dict[str, Any]) -> None:
    print("=" * 108)
    print("PulseGuard Traffic Trace Lead-Time Validation Report (SN-04 / Phase 1 Gate)")
    print("=" * 108)
    print(
        f"{'TRACE':<34} | {'DUR':>5} | {'UP_W':>5} | {'CH_S':>5} | {'LEAD':>6} | "
        f"{'PK_LG':>5} | {'XCORR':>11} | {'VERDICT'}"
    )
    print("-" * 108)
    for tr in report["traces"]:
        name = Path(tr["source"]).name
        if len(name) > 34:
            name = "..." + name[-31:]
        xcorr = f"{tr['xcorr_lag_sec']}s({tr['xcorr_score']:.2f})"
        print(
            f"{name:<34} | {_fmt_num(tr['duration_sec'], 's'):>5} | "
            f"{_fmt_num(tr['upstream_warning_sec'], 's'):>5} | "
            f"{_fmt_num(tr['checkout_saturation_sec'], 's'):>5} | "
            f"{_fmt_num(tr['lead_time_sec'], 's'):>6} | "
            f"{_fmt_num(tr['peak_lag_sec'], 's'):>5} | "
            f"{xcorr:>11} | {tr['verdict']}"
        )
    print("-" * 108)
    agg = report["aggregate"]
    print(
        f"Aggregate ({agg['valid_count']}/{agg['count']} valid): "
        f"median={_fmt_num(agg['median_lead_time_sec'], 's')}  "
        f"min={_fmt_num(agg['min_lead_time_sec'], 's')}  "
        f"p25={_fmt_num(agg['p25_lead_time_sec'], 's')}  "
        f"p75={_fmt_num(agg['p75_lead_time_sec'], 's')}  "
        f"max={_fmt_num(agg['max_lead_time_sec'], 's')}"
    )
    print(
        f"Thresholds: Cloud Run > {report['config']['cloud_run_cold_start_sec']}s | "
        f"GKE > {report['config']['gke_cold_start_sec']}s"
    )
    print(f"Overall Phase 1 Verdict: {agg['verdict']}")
    if agg["pivot_options"]:
        print("Recommended Pivot Options:")
        for opt in agg["pivot_options"]:
            print(f"  - {opt}")
    print("=" * 108)


def _split_patterns(raw: str | None, default: tuple[str, ...]) -> tuple[str, ...]:
    if not raw:
        return default
    parts = tuple(p.strip() for p in raw.split(",") if p.strip())
    return parts or default


def build_parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(
        description="Replay CSV/JSONL traffic traces and measure empirical cold-start lead time."
    )
    parser.add_argument(
        "--trace",
        nargs="+",
        required=True,
        help="One or more trace files (.csv, .jsonl, .ndjson) or directories.",
    )
    parser.add_argument("--format", choices=("csv", "jsonl", "ndjson"), default=None, help="Override file format.")
    parser.add_argument("--baseline-window", type=int, default=None, help="Baseline seconds (default auto).")
    parser.add_argument("--rolling-window", type=int, default=3, help="Rolling average seconds (default 3).")
    parser.add_argument("--upstream-multiplier", type=float, default=2.5, help="Upstream onset multiplier vs baseline.")
    parser.add_argument("--checkout-multiplier", type=float, default=2.5, help="Checkout onset multiplier vs baseline.")
    parser.add_argument("--min-delta-rps", type=float, default=10.0, help="Minimum RPS rise above baseline.")
    parser.add_argument("--capacity-rps", type=float, default=None, help="Explicit checkout saturation capacity RPS.")
    parser.add_argument("--cloud-run-cold-start", type=float, default=30.0, help="Cloud Run cold-start threshold (s).")
    parser.add_argument("--gke-cold-start", type=float, default=60.0, help="GKE cold-start threshold (s).")
    parser.add_argument("--upstream-patterns", default=None, help="Comma-separated upstream path substrings.")
    parser.add_argument("--checkout-patterns", default=None, help="Comma-separated checkout path substrings.")
    parser.add_argument("--replay", action="store_true", help="Replay trace(s) live against --url.")
    parser.add_argument("--url", default="http://127.0.0.1:8000", help="Target store service URL for --replay.")
    parser.add_argument("--speed", type=float, default=1.0, help="Replay speed multiplier (e.g. 2.0 = 2x faster).")
    parser.add_argument("--preserve-paths", action="store_true", help="Send original endpoint paths on replay.")
    parser.add_argument("--concurrency-limit", type=int, default=300, help="Max concurrent in-flight HTTP requests.")
    parser.add_argument("--output-json", default=None, help="Optional file path to write JSON report.")
    return parser


def main(argv: Sequence[str] | None = None) -> int:
    parser = build_parser()
    args = parser.parse_args(argv)

    paths = expand_trace_paths(args.trace)
    if not paths:
        print("ERROR: no supported trace files (.csv, .jsonl, .ndjson) found.", file=sys.stderr)
        return 1

    cfg = AnalysisConfig(
        baseline_window_sec=args.baseline_window,
        rolling_window_sec=args.rolling_window,
        upstream_multiplier=args.upstream_multiplier,
        checkout_multiplier=args.checkout_multiplier,
        min_delta_rps=args.min_delta_rps,
        capacity_rps=args.capacity_rps,
        cloud_run_cold_start_sec=args.cloud_run_cold_start,
        gke_cold_start_sec=args.gke_cold_start,
        upstream_patterns=_split_patterns(args.upstream_patterns, DEFAULT_UPSTREAM_PATTERNS),
        checkout_patterns=_split_patterns(args.checkout_patterns, DEFAULT_CHECKOUT_PATTERNS),
    )

    report = analyze_traces(paths, config=cfg, fmt=args.format)

    if args.replay:
        replay_results = []
        for path, tr in zip(paths, report["traces"]):
            events = load_trace(
                path,
                fmt=args.format,
                upstream_patterns=cfg.upstream_patterns,
                checkout_patterns=cfg.checkout_patterns,
            )
            res = asyncio.run(
                replay_trace(
                    events,
                    target_url=args.url,
                    speed=args.speed,
                    preserve_paths=args.preserve_paths,
                    concurrency_limit=args.concurrency_limit,
                    upstream_warning_sec=tr["upstream_warning_sec"],
                    progress_cb=print,
                )
            )
            res["source"] = str(path)
            replay_results.append(res)
        report["replay"] = replay_results

    print_report(report)

    if args.output_json:
        out_path = Path(args.output_json)
        out_path.parent.mkdir(parents=True, exist_ok=True)
        out_path.write_text(json.dumps(report, indent=2), encoding="utf-8")
        print(f"Saved JSON report to {out_path}")

    return 0


if __name__ == "__main__":
    raise SystemExit(main())
