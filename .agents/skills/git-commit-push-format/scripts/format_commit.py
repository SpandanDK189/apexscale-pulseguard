#!/usr/bin/env python3
"""PulseGuard Standardized Commit Message Formatter & Validator (stdlib only).

Enforces the team commit message format on all branch pushes:
    <Developer>|<TaskID>| <Title>

Example:
    Santosh|SN-08| Separate Simulation Mode from Live/Shadow Telemetry Mode in demo-dashboard
"""

from __future__ import annotations

import argparse
import json
from pathlib import Path
import re
import stat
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

DEV_ORDER = ["spandan", "mayur", "santosh", "team"]
NAMED_DEVS = ["spandan", "mayur", "santosh"]
DISPLAY_NAMES = {
    "spandan": "Spandan",
    "mayur": "Mayur",
    "santosh": "Santosh",
}

COMMIT_SUBJECT_RE = re.compile(
    r"^(Spandan|Mayur|Santosh)\|"
    r"((?:SP|MY|SN|TM)-\d{2,}(?:,(?:SP|MY|SN|TM)-\d{2,})*)\|"
    r"\s*(\S.*)$"
)
TASK_ID_RE = re.compile(r"^(?:SP|MY|SN|TM)-\d{2,}$")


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
        if dev in NAMED_DEVS:
            return dev, f"--dev flag ({dev})"
        return None, f"unknown or non-named --dev '{explicit_dev}' (expected one of: {', '.join(NAMED_DEVS)})"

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


def load_all_tasks() -> dict[str, tuple[str, dict[str, Any]]]:
    """Return mapping of TASK_ID -> (tracker_dev, task_dict)."""
    tasks: dict[str, tuple[str, dict[str, Any]]] = {}
    for dev in DEV_ORDER:
        path = TRACKING_DIR / f"{dev}.json"
        if not path.is_file():
            continue
        with path.open("r", encoding="utf-8") as fh:
            data = json.load(fh)
        for task in data.get("tasks", []):
            tid = str(task.get("id", "")).strip()
            if tid:
                tasks[tid] = (dev, task)
    return tasks


def load_dev_tasks(dev: str) -> list[dict[str, Any]]:
    path = TRACKING_DIR / f"{dev}.json"
    if not path.is_file():
        return []
    with path.open("r", encoding="utf-8") as fh:
        data = json.load(fh)
    return list(data.get("tasks", []))


def sanitize_title(title: str) -> str:
    """Replace literal pipes and collapse whitespace so the 3-field format stays intact."""
    cleaned = title.replace("|", "-")
    return " ".join(cleaned.split())


def pick_default_task(dev: str) -> dict[str, Any] | None:
    """Pick the most recently updated 'done' task, falling back to 'in_progress'."""
    dev_tasks = load_dev_tasks(dev)
    for status in ("done", "in_progress"):
        candidates = [t for t in dev_tasks if t.get("status") == status]
        if candidates:
            candidates.sort(key=lambda t: (str(t.get("updated_at", "")), str(t.get("id", ""))), reverse=True)
            return candidates[0]
    return None


def cmd_generate(args: argparse.Namespace) -> int:
    dev, reason = detect_dev(args.dev)
    if not dev:
        print(f"ERROR: {reason}", file=sys.stderr)
        print("Pass --dev spandan|mayur|santosh.", file=sys.stderr)
        return 1

    all_tasks = load_all_tasks()
    display_name = DISPLAY_NAMES[dev]

    if args.task_id:
        raw_ids = [part.strip().upper() for part in args.task_id.split(",") if part.strip()]
        if not raw_ids:
            print("ERROR: empty task ID list.", file=sys.stderr)
            return 1

        resolved_titles: list[str] = []
        for tid in raw_ids:
            if not TASK_ID_RE.match(tid):
                print(f"ERROR: invalid task ID '{tid}' (expected SP-XX, MY-XX, SN-XX, or TM-XX).", file=sys.stderr)
                return 1
            if tid not in all_tasks:
                print(f"ERROR: task ID '{tid}' not found in tracking/*.json.", file=sys.stderr)
                return 1
            _, task = all_tasks[tid]
            resolved_titles.append(sanitize_title(str(task.get("title", ""))))

        ids_str = ",".join(raw_ids)
        title = sanitize_title(args.title) if args.title else "; ".join(resolved_titles)
    else:
        picked = pick_default_task(dev)
        if not picked:
            print(
                f"ERROR: no 'done' or 'in_progress' task found in tracking/{dev}.json. Pass a TASK_ID explicitly.",
                file=sys.stderr,
            )
            return 1
        ids_str = str(picked["id"]).strip().upper()
        title = sanitize_title(args.title) if args.title else sanitize_title(str(picked.get("title", "")))

    if not title:
        print("ERROR: resolved commit title is empty.", file=sys.stderr)
        return 1

    print(f"{display_name}|{ids_str}| {title}")
    return 0


def extract_subject(raw_text: str, from_file: bool) -> str:
    for line in raw_text.splitlines():
        stripped = line.strip()
        if not stripped:
            continue
        if from_file and stripped.startswith("#"):
            continue
        return stripped
    return ""


def cmd_validate(args: argparse.Namespace) -> int:
    if args.from_file:
        msg_path = Path(args.message)
        if not msg_path.is_file():
            print(f"ERROR: commit message file not found: {msg_path}", file=sys.stderr)
            return 1
        raw_text = msg_path.read_text(encoding="utf-8")
    else:
        raw_text = args.message

    subject = extract_subject(raw_text, from_file=args.from_file)
    if not subject:
        print("ERROR: commit message subject is empty.", file=sys.stderr)
        return 1

    if subject.startswith(("Merge ", "Revert ")):
        print(f"VALID (automated git commit): {subject}")
        return 0

    match = COMMIT_SUBJECT_RE.match(subject)
    if not match:
        print(f"ERROR: invalid commit message format: {subject!r}", file=sys.stderr)
        print("Expected: <Developer>|<TaskID>| <Title>", file=sys.stderr)
        print(
            "Example : Santosh|SN-08| Separate Simulation Mode from Live/Shadow Telemetry Mode in demo-dashboard",
            file=sys.stderr,
        )
        print("Allowed developers: Spandan, Mayur, Santosh", file=sys.stderr)
        print("Allowed task prefixes: SP-, MY-, SN-, TM- (comma-separated for multi-task commits)", file=sys.stderr)
        return 1

    ids_part = match.group(2)
    task_ids = [part.strip() for part in ids_part.split(",") if part.strip()]
    all_tasks = load_all_tasks()
    missing = [tid for tid in task_ids if tid not in all_tasks]
    if missing:
        print(
            f"ERROR: task ID(s) not found in tracking/*.json: {', '.join(missing)}",
            file=sys.stderr,
        )
        return 1

    print(f"VALID: {subject}")
    return 0


def cmd_install_hook(_: argparse.Namespace) -> int:
    hooks_dir = REPO_ROOT / ".git" / "hooks"
    if not hooks_dir.is_dir():
        print(f"ERROR: git hooks directory not found: {hooks_dir}", file=sys.stderr)
        return 1

    hook_path = hooks_dir / "commit-msg"
    hook_script = (
        "#!/bin/sh\n"
        "# PulseGuard standardized commit message check (<Developer>|<TaskID>| <Title>)\n"
        'PYTHON_BIN="python"\n'
        'command -v python3 >/dev/null 2>&1 && PYTHON_BIN="python3"\n'
        'exec "$PYTHON_BIN" .agents/skills/git-commit-push-format/scripts/format_commit.py validate --from-file "$1"\n'
    )
    hook_path.write_text(hook_script, encoding="utf-8", newline="\n")
    try:
        mode = hook_path.stat().st_mode
        hook_path.chmod(mode | stat.S_IXUSR | stat.S_IXGRP | stat.S_IXOTH)
    except OSError:
        pass
    print(f"Installed commit-msg hook at {hook_path}")
    return 0


def build_parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(
        description="Generate and validate PulseGuard pipe-delimited commit messages (<Developer>|<TaskID>| <Title>)."
    )
    sub = parser.add_subparsers(dest="command", required=True)

    p_gen = sub.add_parser("generate", help="Generate a standardized commit message from tracking/*.json")
    p_gen.add_argument("task_id", nargs="?", default=None, help="Task ID or comma-separated IDs (e.g. SN-08 or SN-08,SN-09)")
    p_gen.add_argument("--dev", default=None, help="Override developer (spandan, mayur, santosh)")
    p_gen.add_argument("--title", default=None, help="Optional title override")
    p_gen.set_defaults(func=cmd_generate)

    p_val = sub.add_parser("validate", help="Validate a commit message string or file")
    p_val.add_argument("message", help="Commit message string, or file path when --from-file is set")
    p_val.add_argument("--from-file", action="store_true", help="Read message from a file (e.g. .git/COMMIT_EDITMSG)")
    p_val.set_defaults(func=cmd_validate)

    p_hook = sub.add_parser("install-hook", help="Install local .git/hooks/commit-msg validator")
    p_hook.set_defaults(func=cmd_install_hook)

    return parser


def main() -> int:
    parser = build_parser()
    args = parser.parse_args()
    return args.func(args)


if __name__ == "__main__":
    raise SystemExit(main())
