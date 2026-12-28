---
name: git-sync-workflow
description: >-
  Mandatory pre-work Git synchronization workflow for PulseGuard developers
  (Spandan, Mayur, Santosh). MUST be executed at the start of every task or
  prompt BEFORE analysis, planning, or editing code: save and push local work
  to the developer's own remote branch (dev-<name>), then pull latest
  origin/staging into it.
---

# Pre-Work Git Sync Workflow (`git-sync-workflow`)

Always run this workflow **before** inspecting code for changes, planning edits, or writing code on any new request.

## Mandatory 4-Step Sequence

1. **Confirm active developer branch**
   ```bash
   git branch --show-current
   ```
   - Must be your own branch: `dev-spandan`, `dev-mayur`, or `dev-santosh`.
   - Never develop or commit directly on `staging`, `master`, or `Production`.

2. **Save local work and push to your remote branch first**
   ```bash
   git status --short
   ```
   - If there are uncommitted **non-secret** changes (never stage `gcp-key.json`, `.env`, `*.key`, `.gocache/`, `__pycache__/`, or compiled `.exe` binaries):
     1. Update your `tracking/<dev>.json` and regenerate `PROGRESS.md` if applicable (`dev-progress-tracker`).
     2. Format the commit message as `<Developer>|<TaskID>| <Title>` (`git-commit-push-format`).
     3. Stage explicitly, commit, and push to your own remote branch:
        ```bash
        git add <your-files> tracking/<dev>.json PROGRESS.md
        git commit -m "<Developer>|<TaskID>| <Title>"
        git push origin <your-branch>
        ```
   - If your working tree is clean but local branch is ahead of `origin/<your-branch>`, still push:
     ```bash
     git push origin <your-branch>
     ```

3. **Fetch and pull latest `origin/staging` into your branch**
   ```bash
   git fetch origin --prune
   git pull origin staging
   ```
   - **If only `PROGRESS.md` conflicts:** resolve deterministically and complete the merge:
     ```bash
     python .agents/skills/dev-progress-tracker/scripts/tracker.py sync
     python .agents/skills/dev-progress-tracker/scripts/tracker.py validate
     git add PROGRESS.md
     git commit --no-edit
     ```
   - **If any code or config file conflicts:** stop immediately, list the conflicting files, and ask/re-plan before proceeding. Never guess conflict resolutions blindly.

4. **Review incoming changes before starting analysis or development**
   ```bash
   git log -n 5 --oneline --stat
   python .agents/skills/dev-progress-tracker/scripts/tracker.py next
   ```
   - Check whether teammates renamed, deleted, or migrated any files (e.g., Python → Go) that affect your planned work or open files.
   - Only after completing steps 1–4 should you start analysis, planning, and implementation.
