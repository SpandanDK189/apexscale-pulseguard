---
name: dev-progress-tracker
description: >-
  Tracks done, in-progress, pending, and blocked PulseGuard roadmap tasks per
  developer (Spandan, Mayur, Santosh, and shared Team milestones) in
  conflict-free tracking/*.json files and auto-syncs PROGRESS.md. Use whenever
  checking next roadmap tasks, starting work, finishing work, reporting
  blockers, adding new tasks, or preparing commits and pushes to remote branches.
---

# Developer Progress Tracker (`dev-progress-tracker`)

Use the zero-dependency CLI script [tracker.py](./scripts/tracker.py) (Python 3 stdlib only — no `pip install` needed).

## Why This Design Avoids Merge Conflicts
- Each developer owns **only** their JSON file:
  - Spandan (`dev-spandan`): `tracking/spandan.json`
  - Mayur (`dev-mayur`): `tracking/mayur.json`
  - Santosh (`dev-santosh`): `tracking/santosh.json`
  - Shared milestones: `tracking/team.json`
- `PROGRESS.md` at the repo root is auto-generated from `tracking/*.json`. **Never edit `PROGRESS.md` by hand.**

## Standard Agent Workflow

1. **Identify the active developer** (auto-detected from git branch or git user config):
   ```bash
   python .agents/skills/dev-progress-tracker/scripts/tracker.py whoami
   ```
2. **Check active, blocked, and next unblocked tasks:**
   ```bash
   python .agents/skills/dev-progress-tracker/scripts/tracker.py next
   ```
3. **Mark a task `in_progress` when starting work:**
   ```bash
   python .agents/skills/dev-progress-tracker/scripts/tracker.py update <ID> --status in_progress --note "Short plan"
   ```
4. **Mark a task `done` (with verification evidence) or `blocked` (with reason):**
   ```bash
   python .agents/skills/dev-progress-tracker/scripts/tracker.py update <ID> --status done --commit auto --note "Verified with tests/build"
   python .agents/skills/dev-progress-tracker/scripts/tracker.py update <ID> --status blocked --blocker "Waiting on <ID or external dependency>"
   ```
5. **Add newly discovered tasks to your own tracker:**
   ```bash
   python .agents/skills/dev-progress-tracker/scripts/tracker.py add --title "Short title" --phase "Phase 2: Production Tech" --priority P1 --depends-on "SP-05"
   ```
6. **Validate before committing/pushing:**
   ```bash
   python .agents/skills/dev-progress-tracker/scripts/tracker.py validate
   ```
7. **Always commit and push tracking updates with your work:**
   - Stage your owned `tracking/<dev>.json` and the regenerated `PROGRESS.md` in the same commit as your feature/fix (plus `tracking/team.json` if you updated a shared `TM-*` item).
   - **Strict ownership rule:** Never modify another developer's `tracking/<other>.json` file unless explicitly instructed (`--force`).
   - **Commit message format:** Before every commit/push, generate and validate `<Developer>|<TaskID>| <Title>` using [git-commit-push-format](../git-commit-push-format/SKILL.md).

## Resolving `PROGRESS.md` Merge Conflicts
If `PROGRESS.md` shows a conflict during `git pull`, `git merge`, or `git rebase`, accept either side and regenerate it deterministically:
```bash
python .agents/skills/dev-progress-tracker/scripts/tracker.py sync
python .agents/skills/dev-progress-tracker/scripts/tracker.py validate
git add PROGRESS.md
```

## Optional Local Pre-Push Guard
Each developer may optionally install a local git pre-push check:
```bash
python .agents/skills/dev-progress-tracker/scripts/tracker.py install-hook
```
(GitHub Actions CI also validates `tracking/*.json` and `PROGRESS.md` automatically on push/PR.)
