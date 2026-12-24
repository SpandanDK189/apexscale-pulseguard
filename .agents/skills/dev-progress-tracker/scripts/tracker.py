#!/usr/bin/env python3
"""PulseGuard Multi-Developer Progress Tracker (zero-dependency, stdlib only).

Maintains conflict-free per-developer JSON trackers under ``tracking/*.json`` and
deterministically regenerates the unified root board ``PROGRESS.md``.
"""

from __future__ import annotations

import argparse
from datetime import datetime, timezone
import json
from pathlib import Path
import re
import subprocess
import sys
from typing import Any

try:
    sys.stdout.reconfigure(encoding="utf-8")
    sys.stderr.reconfigure(encoding="utf-8")
except (AttributeError, OSError):
    pass

REPO_ROOT = Path(__file__).resolve().parents[4]
TRACKING_DIR = REPO_ROOT / "tracking"
PROGRESS_FILE = REPO_ROOT / "PROGRESS.md"

DEV_ORDER = ["spandan", "mayur", "santosh", "team"]
NAMED_DEVS = ["spandan", "mayur", "santosh"]
VALID_STATUSES = ["done", "in_progress", "pending", "blocked"]
VALID_PRIORITIES = ["P0", "P1", "P2"]

REQUIRED_TOP_KEYS = [
    "developer",
    "display_name",
    "role",
    "branch",
    "id_prefix",
    "last_updated",
    "tasks",
]
REQUIRED_TASK_KEYS = [
    "id",
    "phase",
    "title",
    "status",
    "priority",
    "target_weeks",
    "depends_on",
    "blocker",
    "deliverable",
    "commit_ref",
    "notes",
    "updated_at",
]

STATUS_BADGE = {
    "done": "✅ Done",
    "in_progress": "🔄 In Progress",
    "pending": "⏳ Pending",
    "blocked": "🚫 Blocked",
}
PRIORITY_RANK = {"P0": 0, "P1": 1, "P2": 2}


def utc_now_iso() -> str:
    return datetime.now(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")


def run_git(*args: str) -> str:
    try:
        proc = subprocess.run(
            ["git", *args],
            cwd=REPO_ROOT,
            capture_output=True,
            text=True,
            encoding="utf-8",
            check=False,
        )
        if proc.returncode == 0:
            return proc.stdout.strip()
    except OSError:
        pass
    return ""


def detect_dev(explicit_dev: str | None = None) -> tuple[str | None, str]:
    """Detect active developer from --dev, git branch, or git user config."""
    if explicit_dev:
        dev = explicit_dev.strip().lower()
        if dev in DEV_ORDER:
            return dev, f"--dev flag ({dev})"
        return None, f"unknown --dev '{explicit_dev}'"

    branch = run_git("rev-parse", "--abbrev-ref", "HEAD")
    branch_low = branch.lower()
    for name in NAMED_DEVS:
        if name in branch_low:
            return name, f"git branch '{branch}'"

    git_name = run_git("config", "user.name")
    git_email = run_git("config", "user.email")
    combined = f"{git_name} {git_email}".lower()
    for name in NAMED_DEVS:
        if name in combined:
            return name, f"git config ({git_name} <{git_email}>)"

    return None, f"could not detect dev from branch '{branch}' or git user '{git_name} <{git_email}>'"


def load_tracker(dev: str) -> dict[str, Any]:
    path = TRACKING_DIR / f"{dev}.json"
    with path.open("r", encoding="utf-8") as fh:
        return json.load(fh)


def load_all_trackers() -> dict[str, dict[str, Any]]:
    data: dict[str, dict[str, Any]] = {}
    for dev in DEV_ORDER:
        path = TRACKING_DIR / f"{dev}.json"
        if path.exists():
            data[dev] = load_tracker(dev)
    return data


def save_tracker(dev: str, data: dict[str, Any]) -> None:
    path = TRACKING_DIR / f"{dev}.json"
    payload = json.dumps(data, indent=2, ensure_ascii=False) + "\n"
    with path.open("w", encoding="utf-8", newline="\n") as fh:
        fh.write(payload)


def build_task_index(trackers: dict[str, dict[str, Any]]) -> dict[str, tuple[str, dict[str, Any]]]:
    index: dict[str, tuple[str, dict[str, Any]]] = {}
    for dev, data in trackers.items():
        for task in data.get("tasks", []):
            index[task["id"]] = (dev, task)
    return index


def make_bar(done: int, total: int, width: int = 10) -> str:
    if total <= 0:
        return "░" * width
    filled = round((done / total) * width)
    return "█" * filled + "░" * (width - filled)


def pct(done: int, total: int) -> int:
    return round((done / total) * 100) if total > 0 else 0


def esc(value: Any) -> str:
    text = str(value if value is not None else "")
    return text.replace("\r\n", " ").replace("\n", " ").replace("|", "\\|").strip()


def count_statuses(tasks: list[dict[str, Any]]) -> dict[str, int]:
    counts = {s: 0 for s in VALID_STATUSES}
    for t in tasks:
        st = t.get("status")
        if st in counts:
            counts[st] += 1
    return counts


def render_progress_md(trackers: dict[str, dict[str, Any]]) -> str:
    index = build_task_index(trackers)

    all_tasks: list[dict[str, Any]] = []
    last_synced = "1970-01-01T00:00:00Z"
    for dev in DEV_ORDER:
        if dev not in trackers:
            continue
        data = trackers[dev]
        all_tasks.extend(data.get("tasks", []))
        ts = data.get("last_updated", "")
        if ts > last_synced:
            last_synced = ts

    overall = count_statuses(all_tasks)
    total_all = len(all_tasks)
    overall_pct = pct(overall["done"], total_all)
    overall_bar = make_bar(overall["done"], total_all, width=20)

    lines: list[str] = [
        "<!-- AUTO-GENERATED by .agents/skills/dev-progress-tracker/scripts/tracker.py — DO NOT EDIT MANUALLY -->",
        "<!-- Edit tracking/<dev>.json via tracker.py and run: python .agents/skills/dev-progress-tracker/scripts/tracker.py sync -->",
        "",
        "# PulseGuard — Live Team Progress Board",
        "",
        f"> **Last Synced (UTC):** `{last_synced}` | **Source of Truth:** `tracking/*.json` | **Roadmap:** [ROADMAP.md](./ROADMAP.md)  ",
        "> **Conflict-Free Rule:** Each developer's agent edits **only** their own file (`tracking/spandan.json`, `tracking/mayur.json`, or `tracking/santosh.json`) and regenerates this board with `tracker.py sync`.",
        "",
        "---",
        "",
        "## Overall Progress",
        "",
        f"**`{overall_bar}` {overall_pct}%** ({overall['done']} / {total_all} tasks done) — "
        f"🔄 {overall['in_progress']} In Progress | "
        f"⏳ {overall['pending']} Pending | "
        f"🚫 {overall['blocked']} Blocked",
        "",
        "---",
        "",
        "## Developer Scoreboard",
        "",
        "| Developer | Role | Branch | Done | In Progress | Blocked | Pending | Progress | Last Updated (UTC) |",
        "| :--- | :--- | :--- | :---: | :---: | :---: | :---: | :--- | :--- |",
    ]

    for dev in DEV_ORDER:
        if dev not in trackers:
            continue
        data = trackers[dev]
        tasks = data.get("tasks", [])
        c = count_statuses(tasks)
        t = len(tasks)
        bar = f"`{make_bar(c['done'], t, 10)}` {pct(c['done'], t)}%"
        lines.append(
            f"| **{esc(data['display_name'])}** | {esc(data['role'])} | `{esc(data['branch'])}` | "
            f"{c['done']} | {c['in_progress']} | {c['blocked']} | {c['pending']} | {bar} | `{esc(data['last_updated'])}` |"
        )

    lines.extend(["", "---", "", "## Active & Blocked Spotlight", ""])

    spotlight_rows: list[str] = []
    dep_alerts: list[str] = []
    for dev in DEV_ORDER:
        if dev not in trackers:
            continue
        data = trackers[dev]
        for task in data.get("tasks", []):
            st = task.get("status")
            if st in ("in_progress", "blocked"):
                unfinished_deps = [
                    dep
                    for dep in task.get("depends_on", [])
                    if dep in index and index[dep][1].get("status") != "done"
                ]
                dep_note = ", ".join(unfinished_deps) if unfinished_deps else "—"
                if unfinished_deps:
                    dep_alerts.append(
                        f"- **{task['id']}** ({esc(data['display_name'])}, `{st}`) waits on unfinished: "
                        + ", ".join(
                            f"`{d}` ({esc(index[d][0])}: `{index[d][1]['status']}`)"
                            for d in unfinished_deps
                        )
                    )
                detail = task.get("blocker") or task.get("notes") or "—"
                spotlight_rows.append(
                    f"| `{esc(task['id'])}` | {esc(data['display_name'])} | {STATUS_BADGE[st]} | "
                    f"{esc(task['priority'])} | {esc(task['title'])} | {esc(dep_note)} | {esc(detail)} |"
                )

    if spotlight_rows:
        lines.extend([
            "| ID | Owner | Status | Priority | Task | Unfinished Deps | Blocker / Notes |",
            "| :--- | :--- | :--- | :---: | :--- | :--- | :--- |",
            *spotlight_rows,
        ])
    else:
        lines.append("_No tasks are currently `in_progress` or `blocked`. Run `tracker.py next` to pick your next unblocked P0 task._")

    if dep_alerts:
        lines.extend(["", "### Cross-Dev Dependency Alerts", "", *dep_alerts])

    for dev in DEV_ORDER:
        if dev not in trackers:
            continue
        data = trackers[dev]
        heading = f"{data['display_name']} (`{data['branch']}`)"
        lines.extend([
            "",
            "---",
            "",
            f"## {heading}",
            "",
            f"**Role:** {esc(data['role'])} | **Tracker File:** `tracking/{dev}.json`",
            "",
            "| ID | Status | Priority | Phase | Weeks | Task | Deliverable | Depends On | Commit | Notes |",
            "| :--- | :--- | :---: | :--- | :--- | :--- | :--- | :--- | :--- | :--- |",
        ])
        for task in data.get("tasks", []):
            deps = ", ".join(f"`{d}`" for d in task.get("depends_on", [])) or "—"
            commit = f"`{esc(task['commit_ref'])}`" if task.get("commit_ref") else "—"
            note_parts = []
            if task.get("blocker"):
                note_parts.append(f"**BLOCKER:** {task['blocker']}")
            if task.get("notes"):
                note_parts.append(task["notes"])
            note_cell = esc(" | ".join(note_parts)) if note_parts else "—"
            lines.append(
                f"| `{esc(task['id'])}` | {STATUS_BADGE[task['status']]} | `{esc(task['priority'])}` | "
                f"{esc(task['phase'])} | {esc(task['target_weeks'])} | {esc(task['title'])} | "
                f"{esc(task['deliverable'])} | {deps} | {commit} | {note_cell} |"
            )

    lines.extend([
        "",
        "---",
        "",
        "## Quick Agent CLI Cheat Sheet",
        "",
        "```bash",
        "# Check who the tracker detects (from git branch / git config)",
        "python .agents/skills/dev-progress-tracker/scripts/tracker.py whoami",
        "",
        "# Show your active and highest-priority unblocked tasks",
        "python .agents/skills/dev-progress-tracker/scripts/tracker.py next",
        "",
        "# Start a task (auto-updates PROGRESS.md)",
        "python .agents/skills/dev-progress-tracker/scripts/tracker.py update SP-04 --status in_progress --note \"Debugging startup probe\"",
        "",
        "# Complete a task with commit ref",
        "python .agents/skills/dev-progress-tracker/scripts/tracker.py update SP-04 --status done --commit auto --note \"Both services healthy\"",
        "",
        "# Report a blocker",
        "python .agents/skills/dev-progress-tracker/scripts/tracker.py update SP-06 --status blocked --blocker \"Waiting on IAM role\"",
        "",
        "# Add a new task to your own tracker",
        "python .agents/skills/dev-progress-tracker/scripts/tracker.py add --title \"New task\" --phase \"Phase 2: Production Tech\" --priority P1",
        "",
        "# Regenerate PROGRESS.md (also resolves PROGRESS.md merge conflicts)",
        "python .agents/skills/dev-progress-tracker/scripts/tracker.py sync",
        "",
        "# Validate all JSON schemas, dependencies, and PROGRESS.md freshness",
        "python .agents/skills/dev-progress-tracker/scripts/tracker.py validate",
        "```",
        "",
    ])

    return "\n".join(lines)


def write_progress_md(trackers: dict[str, dict[str, Any]]) -> None:
    content = render_progress_md(trackers)
    with PROGRESS_FILE.open("w", encoding="utf-8", newline="\n") as fh:
        fh.write(content)


def cmd_whoami(args: argparse.Namespace) -> int:
    dev, source = detect_dev(args.dev)
    branch = run_git("rev-parse", "--abbrev-ref", "HEAD") or "<unknown>"
    git_name = run_git("config", "user.name") or "<unset>"
    git_email = run_git("config", "user.email") or "<unset>"
    print(f"Detected developer : {dev or '<none>'}")
    print(f"Detection source   : {source}")
    print(f"Git branch         : {branch}")
    print(f"Git user           : {git_name} <{git_email}>")
    if dev:
        print(f"Owned tracker file : tracking/{dev}.json")
        return 0
    print("Tip: pass --dev <spandan|mayur|santosh|team> or switch to a dev-<name> branch.")
    return 1


def cmd_list(args: argparse.Namespace) -> int:
    trackers = load_all_trackers()
    target = (args.dev or "all").lower()
    devs = DEV_ORDER if target == "all" else [target]
    if target != "all" and target not in trackers:
        print(f"Error: unknown developer '{target}'. Expected one of: {', '.join(DEV_ORDER)}, all", file=sys.stderr)
        return 1

    matched = 0
    for dev in devs:
        if dev not in trackers:
            continue
        data = trackers[dev]
        tasks = [
            t for t in data.get("tasks", [])
            if not args.status or t.get("status") == args.status
        ]
        if not tasks:
            continue
        print(f"\n=== {data['display_name']} ({data['branch']}) — tracking/{dev}.json ===")
        for t in tasks:
            deps = f" [deps: {', '.join(t['depends_on'])}]" if t.get("depends_on") else ""
            print(f"  {t['id']}  {STATUS_BADGE[t['status']]:<16} {t['priority']}  {t['title']}{deps}")
            matched += 1
    if matched == 0:
        print("No tasks matched the given filter.")
    return 0


def cmd_next(args: argparse.Namespace) -> int:
    trackers = load_all_trackers()
    index = build_task_index(trackers)
    dev, source = detect_dev(args.dev)
    if not dev:
        print(f"Error: {source}. Pass --dev <spandan|mayur|santosh|team>.", file=sys.stderr)
        return 1

    data = trackers[dev]
    tasks = data.get("tasks", [])
    in_progress = [t for t in tasks if t.get("status") == "in_progress"]
    blocked = [t for t in tasks if t.get("status") == "blocked"]

    unblocked_pending = []
    waiting_pending = []
    for t in tasks:
        if t.get("status") != "pending":
            continue
        unfinished = [
            d for d in t.get("depends_on", [])
            if d in index and index[d][1].get("status") != "done"
        ]
        if unfinished:
            waiting_pending.append((t, unfinished))
        else:
            unblocked_pending.append(t)

    unblocked_pending.sort(key=lambda t: (PRIORITY_RANK.get(t.get("priority", "P2"), 9), t["id"]))

    print(f"Developer: {data['display_name']} (via {source})")
    print(f"\nIn Progress ({len(in_progress)}):")
    for t in in_progress or []:
        print(f"  {t['id']} [{t['priority']}] {t['title']}")
    if not in_progress:
        print("  (none)")

    print(f"\nBlocked ({len(blocked)}):")
    for t in blocked:
        print(f"  {t['id']} [{t['priority']}] {t['title']} — Blocker: {t.get('blocker') or '(unspecified)'}")
    if not blocked:
        print("  (none)")

    print(f"\nNext Unblocked Pending ({len(unblocked_pending)}):")
    for t in unblocked_pending:
        print(f"  {t['id']} [{t['priority']}] ({t['target_weeks']}) {t['title']}")
    if not unblocked_pending:
        print("  (none)")

    if waiting_pending:
        print(f"\nWaiting on Dependencies ({len(waiting_pending)}):")
        for t, deps in waiting_pending:
            dep_str = ", ".join(f"{d} ({index[d][0]}:{index[d][1]['status']})" for d in deps)
            print(f"  {t['id']} [{t['priority']}] {t['title']} <- {dep_str}")

    return 0


def cmd_update(args: argparse.Namespace) -> int:
    trackers = load_all_trackers()
    index = build_task_index(trackers)
    task_id = args.task_id.strip().upper()
    if task_id not in index:
        print(f"Error: task ID '{task_id}' not found in tracking/*.json.", file=sys.stderr)
        return 1

    owner, task = index[task_id]
    active_dev, source = detect_dev(args.dev)

    if owner != "team" and active_dev != owner and not args.force:
        print(
            f"Ownership guardrail blocked update: '{task_id}' belongs to '{owner}' "
            f"(tracking/{owner}.json), but detected developer is '{active_dev or 'unknown'}' ({source}).\n"
            f"To avoid merge conflicts, only update your own tracker file. "
            f"If intentionally overriding, pass --force.",
            file=sys.stderr,
        )
        return 1

    now = utc_now_iso()
    old_status = task["status"]
    task["status"] = args.status
    task["updated_at"] = now

    if args.note is not None:
        task["notes"] = args.note.strip()

    if args.blocker is not None:
        task["blocker"] = args.blocker.strip()
    elif args.status == "done":
        task["blocker"] = ""

    if args.commit is not None:
        if args.commit.lower() == "auto":
            sha = run_git("rev-parse", "--short", "HEAD")
            if not sha:
                print("Error: --commit auto failed because git HEAD could not be resolved.", file=sys.stderr)
                return 1
            task["commit_ref"] = sha
        else:
            task["commit_ref"] = args.commit.strip()

    trackers[owner]["last_updated"] = now
    save_tracker(owner, trackers[owner])
    write_progress_md(trackers)

    print(f"Updated {task_id} in tracking/{owner}.json: {old_status} -> {args.status}")
    print("Regenerated PROGRESS.md")
    return 0


def cmd_add(args: argparse.Namespace) -> int:
    trackers = load_all_trackers()
    index = build_task_index(trackers)
    dev, source = detect_dev(args.dev)
    if not dev:
        print(f"Error: {source}. Pass --dev <spandan|mayur|santosh|team>.", file=sys.stderr)
        return 1

    deps: list[str] = []
    if args.depends_on:
        for raw in args.depends_on.split(","):
            dep = raw.strip().upper()
            if not dep:
                continue
            if dep not in index:
                print(f"Error: dependency ID '{dep}' does not exist in tracking/*.json.", file=sys.stderr)
                return 1
            if dep not in deps:
                deps.append(dep)

    data = trackers[dev]
    prefix = data["id_prefix"]
    max_num = 0
    pattern = re.compile(rf"^{re.escape(prefix)}-(\d+)$")
    for t in data.get("tasks", []):
        m = pattern.match(t.get("id", ""))
        if m:
            max_num = max(max_num, int(m.group(1)))
    new_id = f"{prefix}-{max_num + 1:02d}"

    now = utc_now_iso()
    new_task = {
        "id": new_id,
        "phase": args.phase.strip(),
        "title": args.title.strip(),
        "status": args.status,
        "priority": args.priority,
        "target_weeks": args.weeks.strip(),
        "depends_on": deps,
        "blocker": args.blocker.strip() if args.blocker else "",
        "deliverable": args.deliverable.strip() if args.deliverable else "",
        "commit_ref": "",
        "notes": args.note.strip() if args.note else "",
        "updated_at": now,
    }

    data.setdefault("tasks", []).append(new_task)
    data["last_updated"] = now
    save_tracker(dev, data)
    write_progress_md(trackers)

    print(f"Added {new_id} to tracking/{dev}.json (via {source})")
    print("Regenerated PROGRESS.md")
    return 0


def cmd_sync(_: argparse.Namespace) -> int:
    trackers = load_all_trackers()
    if not trackers:
        print(f"Error: no tracker files found in {TRACKING_DIR}", file=sys.stderr)
        return 1
    write_progress_md(trackers)
    print(f"Synced PROGRESS.md from {len(trackers)} tracker files.")
    return 0


def cmd_validate(_: argparse.Namespace) -> int:
    errors: list[str] = []
    if not TRACKING_DIR.is_dir():
        print(f"ERROR: missing directory {TRACKING_DIR}", file=sys.stderr)
        return 1

    trackers: dict[str, dict[str, Any]] = {}
    seen_ids: dict[str, str] = {}

    for dev in DEV_ORDER:
        path = TRACKING_DIR / f"{dev}.json"
        if not path.exists():
            errors.append(f"Missing tracker file: tracking/{dev}.json")
            continue
        try:
            with path.open("r", encoding="utf-8") as fh:
                data = json.load(fh)
        except json.JSONDecodeError as exc:
            errors.append(f"Invalid JSON in tracking/{dev}.json: {exc}")
            continue

        for key in REQUIRED_TOP_KEYS:
            if key not in data:
                errors.append(f"tracking/{dev}.json missing top-level key '{key}'")

        if data.get("developer") != dev:
            errors.append(f"tracking/{dev}.json developer='{data.get('developer')}' expected '{dev}'")

        tasks = data.get("tasks")
        if not isinstance(tasks, list):
            errors.append(f"tracking/{dev}.json 'tasks' must be a list")
            continue

        for i, task in enumerate(tasks):
            if not isinstance(task, dict):
                errors.append(f"tracking/{dev}.json tasks[{i}] must be an object")
                continue
            for key in REQUIRED_TASK_KEYS:
                if key not in task:
                    errors.append(f"tracking/{dev}.json tasks[{i}] missing key '{key}'")
            tid = task.get("id", "")
            if not tid:
                errors.append(f"tracking/{dev}.json tasks[{i}] has empty 'id'")
                continue
            if tid in seen_ids:
                errors.append(f"Duplicate task ID '{tid}' in {seen_ids[tid]} and tracking/{dev}.json")
            seen_ids[tid] = f"tracking/{dev}.json"

            if task.get("status") not in VALID_STATUSES:
                errors.append(f"{tid}: invalid status '{task.get('status')}'")
            if task.get("priority") not in VALID_PRIORITIES:
                errors.append(f"{tid}: invalid priority '{task.get('priority')}'")
            if not isinstance(task.get("depends_on"), list):
                errors.append(f"{tid}: 'depends_on' must be a list")

        trackers[dev] = data

    # Validate dependency references
    for dev, data in trackers.items():
        for task in data.get("tasks", []):
            tid = task.get("id", "")
            for dep in task.get("depends_on", []):
                if dep == tid:
                    errors.append(f"{tid}: cannot depend on itself")
                elif dep not in seen_ids:
                    errors.append(f"{tid} (tracking/{dev}.json): unknown dependency '{dep}'")

    # Validate PROGRESS.md freshness (CRLF-normalized)
    if not errors:
        expected = render_progress_md(trackers).replace("\r\n", "\n")
        if not PROGRESS_FILE.exists():
            errors.append("PROGRESS.md does not exist. Run: tracker.py sync")
        else:
            actual = PROGRESS_FILE.read_text(encoding="utf-8").replace("\r\n", "\n")
            if actual != expected:
                errors.append(
                    "PROGRESS.md is out of sync with tracking/*.json. "
                    "Run: python .agents/skills/dev-progress-tracker/scripts/tracker.py sync"
                )

    if errors:
        print("VALIDATION FAILED:", file=sys.stderr)
        for err in errors:
            print(f"  - {err}", file=sys.stderr)
        return 1

    print(
        f"VALIDATION PASSED: {len(trackers)} tracker files, "
        f"{len(seen_ids)} tasks, dependencies valid, PROGRESS.md in sync."
    )
    return 0


def cmd_install_hook(_: argparse.Namespace) -> int:
    hooks_dir = REPO_ROOT / ".git" / "hooks"
    if not hooks_dir.is_dir():
        print(f"Error: {hooks_dir} not found.", file=sys.stderr)
        return 1
    hook_path = hooks_dir / "pre-push"
    script = (
        "#!/bin/sh\n"
        "# Installed by dev-progress-tracker: validate tracking/*.json and PROGRESS.md before push\n"
        "if command -v python3 >/dev/null 2>&1; then\n"
        "  python3 .agents/skills/dev-progress-tracker/scripts/tracker.py validate\n"
        "else\n"
        "  python .agents/skills/dev-progress-tracker/scripts/tracker.py validate\n"
        "fi\n"
    )
    with hook_path.open("w", encoding="utf-8", newline="\n") as fh:
        fh.write(script)
    try:
        hook_path.chmod(0o755)
    except OSError:
        pass
    print(f"Installed pre-push hook at {hook_path}")
    return 0


def build_parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(
        description="PulseGuard multi-developer progress tracker (Spandan, Mayur, Santosh, Team)."
    )
    sub = parser.add_subparsers(dest="command", required=True)

    p_who = sub.add_parser("whoami", help="Show auto-detected developer and owned tracker file.")
    p_who.add_argument("--dev", help="Override developer (spandan, mayur, santosh, team).")
    p_who.set_defaults(func=cmd_whoami)

    p_list = sub.add_parser("list", help="List tasks filtered by developer and/or status.")
    p_list.add_argument("--dev", default="all", help="spandan, mayur, santosh, team, or all.")
    p_list.add_argument("--status", choices=VALID_STATUSES, help="Filter by task status.")
    p_list.set_defaults(func=cmd_list)

    p_next = sub.add_parser("next", help="Show active, blocked, and next unblocked pending tasks.")
    p_next.add_argument("--dev", help="Override developer (spandan, mayur, santosh, team).")
    p_next.set_defaults(func=cmd_next)

    p_upd = sub.add_parser("update", help="Update a task status and regenerate PROGRESS.md.")
    p_upd.add_argument("task_id", help="Task ID, e.g. SP-04.")
    p_upd.add_argument("--status", required=True, choices=VALID_STATUSES)
    p_upd.add_argument("--note", help="Progress or verification note.")
    p_upd.add_argument("--blocker", help="Blocker description (auto-cleared on done if omitted).")
    p_upd.add_argument("--commit", help="Commit SHA or 'auto' for current HEAD short SHA.")
    p_upd.add_argument("--dev", help="Override developer detection.")
    p_upd.add_argument("--force", action="store_true", help="Override owner guardrail.")
    p_upd.set_defaults(func=cmd_update)

    p_add = sub.add_parser("add", help="Add a new task to your tracker and regenerate PROGRESS.md.")
    p_add.add_argument("--title", required=True, help="Short task title.")
    p_add.add_argument("--phase", required=True, help="Roadmap phase label.")
    p_add.add_argument("--dev", help="Override developer (spandan, mayur, santosh, team).")
    p_add.add_argument("--status", default="pending", choices=VALID_STATUSES)
    p_add.add_argument("--priority", default="P1", choices=VALID_PRIORITIES)
    p_add.add_argument("--weeks", default="TBD", help="Target weeks/timeframe.")
    p_add.add_argument("--depends-on", dest="depends_on", help="Comma-separated task IDs.")
    p_add.add_argument("--deliverable", default="", help="Expected file/service deliverable.")
    p_add.add_argument("--blocker", default="", help="Blocker reason if blocked.")
    p_add.add_argument("--note", default="", help="Additional context.")
    p_add.set_defaults(func=cmd_add)

    p_sync = sub.add_parser("sync", help="Deterministically regenerate PROGRESS.md from tracking/*.json.")
    p_sync.set_defaults(func=cmd_sync)

    p_val = sub.add_parser("validate", help="Validate tracking/*.json schemas, deps, and PROGRESS.md.")
    p_val.set_defaults(func=cmd_validate)

    p_hook = sub.add_parser("install-hook", help="Install optional local .git/hooks/pre-push validator.")
    p_hook.set_defaults(func=cmd_install_hook)

    return parser


def main() -> int:
    parser = build_parser()
    args = parser.parse_args()
    return args.func(args)


if __name__ == "__main__":
    raise SystemExit(main())
