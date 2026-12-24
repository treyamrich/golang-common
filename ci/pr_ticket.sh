#!/usr/bin/env bash
# PR hygiene shared by every homelab repo (argoapps-homelab
# .github/actions/pr-ticket; this public repo can't use that private
# action, so this is a copy of its ci/pr_ticket.sh: keep them in step;
# tracker AOS-5, AOS-20):
#   1. the PR body names its ticket on a line of its own:
#        Tracker: <KEY>-<n>      e.g. Tracker: AOS-6
#      unless the PR has the `no-ticket` label (trivial changes);
#   2. added lines (outside *.md) don't cite the retired TODO.md numbers
#      or HOMELAB ids. Cite a tracker id or a design § instead; the old ->
#      new map is ai/docs/homelab/project-tracker/homelab-split-ids.md.
#
# Inputs (env): PR_BODY, PR_LABELS (JSON array of names), BASE_SHA,
# HEAD_SHA. Check 2 runs only inside a git checkout that has both SHAs.
# Pure bash + grep: the runners don't all have Python.
set -uo pipefail

fail=0

if grep -qE '"no-ticket"' <<<"${PR_LABELS:-[]}"; then
  echo "ticket: skipped (label no-ticket)"
elif tr -d '\r' <<<"${PR_BODY:-}" | grep -qE '^[[:space:]>*_-]*Tracker:[*_]*[[:space:]]+[A-Z][A-Z0-9]{1,9}-[0-9]+([^0-9A-Za-z]|$)'; then
  echo "ticket: $(tr -d '\r' <<<"${PR_BODY:-}" | grep -oE 'Tracker:[*_]*[[:space:]]+[A-Z][A-Z0-9]{1,9}-[0-9]+' | head -1)"
else
  echo "::error title=No ticket::The PR body needs a line 'Tracker: <KEY>-<n>' (e.g. 'Tracker: AOS-6'), or the label no-ticket for a trivial change."
  fail=1
fi

old_ref='TODO ?#[0-9]+|HOMELAB-[0-9]+'
if [ -n "${BASE_SHA:-}" ] && [ -n "${HEAD_SHA:-}" ] \
  && git rev-parse -q --verify "${BASE_SHA}^{commit}" >/dev/null 2>&1 \
  && git rev-parse -q --verify "${HEAD_SHA}^{commit}" >/dev/null 2>&1; then
  hits=$(git diff -U0 --no-color "$BASE_SHA...$HEAD_SHA" -- . ':(exclude)*.md' \
    | awk '/^\+\+\+ /{f=substr($0,7); next} /^\+/{print f": "substr($0,2)}' \
    | grep -E "$old_ref" || true)
  if [ -n "$hits" ]; then
    echo "$hits"
    echo "::error title=Old TODO ref::Added lines cite a TODO.md number or HOMELAB id (above). Cite the tracker id (map: ai/docs/homelab/project-tracker/homelab-split-ids.md) or a design section."
    fail=1
  else
    echo "old refs: none added"
  fi
else
  echo "old refs: skipped (no checkout with both SHAs; use actions/checkout with fetch-depth: 0)"
fi

exit $fail
