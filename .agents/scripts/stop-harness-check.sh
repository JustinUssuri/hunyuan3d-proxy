#!/usr/bin/env bash
set -euo pipefail

payload="$(cat)"
eval_result="$(
  PAYLOAD="$payload" python3 - <<'PY'
import json, os, pathlib, re, subprocess, sys

try:
    data = json.loads(os.environ.get("PAYLOAD", "") or "{}")
except Exception:
    print("{}")
    sys.exit(0)

if data.get("continuationActive"):
    print("{}")
    sys.exit(0)

if data.get("terminationReason", "NO_TOOL_CALL") != "NO_TOOL_CALL":
    print("{}")
    sys.exit(0)

cwd = data.get("cwd") or os.getcwd()
os.chdir(cwd)

# Only inspect when git repo has dirty changes
st = subprocess.run(["git", "status", "--porcelain"], capture_output=True, text=True)
if st.returncode != 0 or not st.stdout.strip():
    print("{}")
    sys.exit(0)

issues = []
agents = pathlib.Path("AGENTS.md")
if not agents.exists():
    issues.append("Missing AGENTS.md at repo root.")
else:
    if agents.stat().st_size > 24000:
        issues.append("AGENTS.md exceeds 24,000 bytes.")
    text = agents.read_text(encoding="utf-8", errors="ignore")
    for m in re.finditer(r"`((?:src|scripts|app|lib|tests|docs)/[A-Za-z0-9_.\-/]+)`", text):
        p = m.group(1).rstrip("/")
        if "*" in p or "<" in p:
            continue
        if not pathlib.Path(p).exists():
            issues.append(f"AGENTS.md references missing path `{p}`.")

claude = pathlib.Path("CLAUDE.md")
if claude.exists() and not claude.is_symlink():
    head = claude.read_text(encoding="utf-8", errors="ignore")[:200]
    if "@AGENTS.md" not in head:
        issues.append("CLAUDE.md should symlink to AGENTS.md (`ln -sf AGENTS.md CLAUDE.md`).")

if issues:
    print(json.dumps({
        "decision": "continue",
        "reason": "Automated harness check failed before finishing: " + " ".join(issues)
    }))
else:
    print("{}")
PY
)"
printf '%s\n' "$eval_result"
