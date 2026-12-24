#!/usr/bin/env bash
# The done gate: a Claude Code Stop hook that runs the repo's check
# before an interactive session may end its turn. If the check fails,
# the stop is blocked (exit 2) and the failure output goes back to
# Claude, so it can't report work finished while the checks fail.
#
# Canonical copy: golang-common/lint/done-gate.sh. Repos copy it to
# .claude/hooks/done-gate.sh and wire it in .claude/settings.json:
#   {"hooks": {"Stop": [{"hooks": [{"type": "command", "timeout": 900,
#     "command": "\"$CLAUDE_PROJECT_DIR\"/.claude/hooks/done-gate.sh"}]}]}}
# Arguments, if any, are the check command. Without them: `make check`
# if the Makefile has a check target, else `npx tsc --noEmit && npx
# vitest run` if there is a package.json (homelab-dashboard). The
# task-Job gate in agent-sdk (app/done_gate.py) uses the same rules.
#
# Skipped when:
#   - stop_hook_active is true (Claude is already continuing because of
#     this hook; blocking again would loop);
#   - the session changed nothing: clean working tree and no commits
#     ahead of the upstream (or origin/main);
#   - CLAUDE_DONE_GATE=0 is set in the environment Claude Code runs in.
set -uo pipefail

input=$(cat)
if printf '%s' "$input" | grep -Eq '"stop_hook_active"[[:space:]]*:[[:space:]]*true'; then
  exit 0
fi
[ "${CLAUDE_DONE_GATE:-1}" = 0 ] && exit 0

cd "${CLAUDE_PROJECT_DIR:-$(dirname "$0")/../..}" || exit 0
git rev-parse --git-dir >/dev/null 2>&1 || exit 0

if [ -z "$(git status --porcelain 2>/dev/null)" ]; then
  base=$(git rev-parse -q --verify '@{upstream}' 2>/dev/null || git rev-parse -q --verify origin/main 2>/dev/null || true)
  if [ -z "$base" ] || [ -z "$(git rev-list -n1 "$base..HEAD" 2>/dev/null)" ]; then
    exit 0
  fi
fi

if [ $# -eq 0 ]; then
  if [ -f Makefile ] && grep -Eq '^check[[:space:]]*:' Makefile; then
    set -- make check
  elif [ -f package.json ]; then
    set -- sh -c 'npx tsc --noEmit && npx vitest run'
  else
    exit 0
  fi
fi
log=$(mktemp)
trap 'rm -f "$log"' EXIT
if "$@" >"$log" 2>&1; then
  exit 0
fi
{
  echo "Done gate: \`$*\` fails, so the work is not finished. Fix it (or say plainly that it still fails and why) before ending the turn. Last lines of output:"
  echo
  tail -n 60 "$log"
} >&2
exit 2
