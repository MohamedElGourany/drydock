#!/usr/bin/env bash
# The work of the GitHub Action. All inputs come in as environment variables, so
# that nothing in them is ever read as a command.
set -euo pipefail

work=$(mktemp -d)
(cd "$GITHUB_ACTION_PATH" && go build -o "$work/drydock" ./cmd/drydock)

args=(check -quiet -markdown "$work/report.md")
option() { if [[ -n "$2" ]]; then args+=("$1" "$2"); fi; }
option -config "${DRYDOCK_CONFIG:-}"
option -schema "${DRYDOCK_SCHEMA:-}"
option -stats "${DRYDOCK_STATS:-}"
option -queries "${DRYDOCK_QUERIES:-}"
option -fail-on "${DRYDOCK_FAIL_ON:-}"
option -html "${DRYDOCK_HTML:-}"
option -sarif "${DRYDOCK_SARIF:-}"

since=${DRYDOCK_SINCE:-}
if [[ -z "$since" && -n "${GITHUB_BASE_REF:-}" ]]; then
  # A pull request: check what its target branch does not have.
  git fetch --quiet --depth=1 origin "+refs/heads/$GITHUB_BASE_REF:refs/remotes/origin/$GITHUB_BASE_REF"
  since="origin/$GITHUB_BASE_REF"
fi
option -since "$since"
if [[ -n "${DRYDOCK_PATH:-}" ]]; then args+=(-- "$DRYDOCK_PATH"); fi

code=0
"$work/drydock" "${args[@]}" || code=$?
if [[ ! -f "$work/report.md" ]]; then
  exit "$code" # it did not get as far as a report
fi
cat "$work/report.md" >> "${GITHUB_STEP_SUMMARY:-/dev/null}"

if [[ "${DRYDOCK_COMMENT:-}" == true && "${DRYDOCK_PULL_REQUEST:-}" =~ ^[0-9]+$ ]]; then
  comments="repos/$GITHUB_REPOSITORY/issues/$DRYDOCK_PULL_REQUEST/comments"
  # There is one comment for each pull request, which is kept up to date.
  filter='.[] | select(.user.type == "Bot" and (.body | startswith("<!-- drydock -->"))) | .id'
  if id=$(gh api --paginate "$comments" --jq "$filter" | head -n 1) && {
    if [[ -n "$id" ]]; then
      gh api --silent --method PATCH "repos/$GITHUB_REPOSITORY/issues/comments/$id" -F "body=@$work/report.md"
    else
      gh api --silent --method POST "$comments" -F "body=@$work/report.md"
    fi
  }; then :; else
    # A pull request from a fork gets a token that may not write.
    echo "::notice::The comment could not be written. The report is in the summary of this run."
  fi
fi
exit "$code"
