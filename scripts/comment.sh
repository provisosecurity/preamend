#!/usr/bin/env bash
# Used by action.yml: checks the chart versions a pull request changes and
# keeps one comment on it up to date.  scripts/comment.sh PATH_TO_PREAMEND
set -euo pipefail
[ -n "${PR:-}" ] || { echo "::error::preamend runs on pull_request events only"; exit 1; }
# actions/checkout gives the merge commit. Its first parent is the base.
git rev-parse -q --verify 'HEAD^1^{commit}' >/dev/null || git fetch -q --depth=2 origin "$GITHUB_REF"
marker='<!-- preamend -->'
body=$(mktemp)
"$1" --dir "$DIR" --against 'HEAD^1' --show all > "$body"
cat "$body" >> "$GITHUB_STEP_SUMMARY"

comments="repos/$GITHUB_REPOSITORY/issues/$PR/comments"
warn() { echo "::warning::preamend couldn't comment. It needs 'pull-requests: write', which pull requests from forks don't get. The report is in this run's summary."; exit 0; }
old=$(gh api --paginate "$comments" --jq ".[] | select(.user.type == \"Bot\" and (.body | startswith(\"$marker\"))) | .id" | sed -n 1p) || warn
if [ ! -s "$body" ]; then
  [ -n "$old" ] || exit 0
  echo "This pull request no longer changes a chart version." > "$body"
fi
{ echo "$marker"; cat "$body"; } > "$body.full"
if [ -n "$old" ]; then
  gh api -X PATCH "repos/$GITHUB_REPOSITORY/issues/comments/$old" -F "body=@$body.full" >/dev/null || warn
else
  gh api "$comments" -F "body=@$body.full" >/dev/null || warn
fi
