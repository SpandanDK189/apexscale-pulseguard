# PulseGuard — Agent Instructions

Read [GEMINI.md](./GEMINI.md) for full architecture contracts, team ownership, and **non-negotiable deterministic guardrails** (`1 <= min_instances <= 15`, `max_instances <= 30`, `confidence_score >= 0.85`, `2000ms` circuit breaker, UUIDv4 idempotent inventory locks).

## Planning & Live Progress Tracking (Zero Setup)
- **Roadmap:** [ROADMAP.md](./ROADMAP.md)
- **Live Team Board (auto-generated):** [PROGRESS.md](./PROGRESS.md)
- **Skill Runbook:** [.agents/skills/dev-progress-tracker/SKILL.md](./.agents/skills/dev-progress-tracker/SKILL.md)
- **CLI Tool (Python 3 stdlib):** `python .agents/skills/dev-progress-tracker/scripts/tracker.py`

### Rules Every Coding Agent Must Follow
1. **Auto-detect developer:** Run `tracker.py whoami` (uses current branch `dev-spandan` / `dev-mayur` / `dev-santosh` or `git config`).
2. **Track continuously:** Mark your task `in_progress` when starting work, and `done` (with `--note` and `--commit auto`) or `blocked` (with `--blocker`) when stopping.
3. **Never edit another dev's file:** Only update your own `tracking/<dev>.json` (or `tracking/team.json` for shared `TM-*` tasks) so parallel branches merge without conflicts.
4. **Never hand-edit `PROGRESS.md`:** Always regenerate it via `tracker.py sync` (or automatically via `tracker.py update` / `add`).
5. **Commit & push with your code:** Stage `tracking/<dev>.json` and `PROGRESS.md` alongside your changes, run `tracker.py validate`, and format every commit message as `<Developer>|<TaskID>| <Title>` (e.g. `Santosh|SN-08| Separate Simulation Mode from Live/Shadow Telemetry Mode in demo-dashboard`) via [.agents/skills/git-commit-push-format/SKILL.md](./.agents/skills/git-commit-push-format/SKILL.md).
6. **If `PROGRESS.md` conflicts on merge/rebase:** Run `tracker.py sync` to resolve cleanly.

## Pre-Work Git Sync (Run Before Every Task)
Before analyzing, planning, or editing code on any prompt, follow [.agents/skills/git-sync-workflow/SKILL.md](./.agents/skills/git-sync-workflow/SKILL.md):
1. **Save & push your branch first:** Ensure you are on `dev-spandan` / `dev-mayur` / `dev-santosh`, commit any pending non-secret changes using `<Developer>|<TaskID>| <Title>`, and push to `origin/<your-branch>`.
2. **Pull latest `origin/staging`:** Run `git fetch origin --prune` and `git pull origin staging`. If only `PROGRESS.md` conflicts, run `tracker.py sync` and complete the merge; stop on any code conflict.
3. **Analyze, then develop:** Review incoming commits (`git log -n 5 --oneline --stat`) and `tracker.py next` before modifying files.
