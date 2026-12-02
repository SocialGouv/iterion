#!/usr/bin/env bash
# The branch a release run releases: main, or a release/vN maintenance line.
# Driven by .github/workflows/version.yml, which runs it from main's tree —
# the checkout always starts on main — before the run touches the requested
# branch.
#
# Why it is a file: the `ref` dispatch input is operator text that ends up in
# git commands of a job holding the App token and `id-token: write`. Its
# validation decides which branch receives a release commit and a tag, and
# as inline workflow bash nothing in the tree could redden on it.
# internal/ciguard/release_line_test.go runs THIS script over crafted inputs.
#
# The rule:
#   - an automatic run (workflow_run, the release that follows a green heavy
#     run of main) releases main, whatever else is set — the maintenance
#     line ships only on an operator's dispatch;
#   - a dispatch releases its `ref` input when it is exactly `main` or
#     `release/vN` (N a positive whole number of at most four digits, without
#     leading zeros — the line number the hold compares), and is
#     refused otherwise — an empty input, a tag, a sha, `refs/heads/…`, a
#     feature branch, anything carrying more than that one shape;
#   - a dispatch must run the workflow definition of main (`--ref main`): the
#     `ref` input picks the line, while a definition read from another branch
#     would run guards nobody reviewed on main.
#
# Environment — every value as the workflow gathers it:
#   EVENT         github.event_name: workflow_run or workflow_dispatch.
#   WORKFLOW_REF  github.ref: the ref the workflow definition was read from.
#   INPUT_REF     the workflow_dispatch `ref` input; empty on every other
#                 event.
#
# Output on stdout, exactly one line, for the caller to append to
# $GITHUB_OUTPUT:
#   branch=main|release/vN
# Everything else goes to stderr.
#
# Exit code: 0 with a branch, 1 when the request is refused, 2 when the facts
# cannot support any answer.
set -euo pipefail
# [0-9] is ASCII digits only in the C locale: under a UTF-8 locale bash's
# regex also matches other scripts' digits.
export LC_ALL=C

say() { printf '%s\n' "$*" >&2; }

refuse() {
  echo "::error::$*" >&2
  exit 1
}

unusable() {
  say "release-line-ref: $*"
  exit 2
}

event="${EVENT:-}"
workflow_ref="${WORKFLOW_REF:-}"
input="${INPUT_REF:-}"
# The input as the log shows it: shell-quoted, so a newline in operator text
# cannot start a line the runner would read as a workflow command.
shown="$(printf '%q' "$input")"

case "$event" in
  workflow_run)
    if [ -n "$input" ]; then
      say "release-line-ref: an automatic run releases main — the ref input ${shown} is a dispatch's and is ignored"
    fi
    printf 'branch=main\n'
    exit 0
    ;;
  workflow_dispatch) ;;
  *) unusable "EVENT is '${event}', expected workflow_run or workflow_dispatch" ;;
esac

if [ "$workflow_ref" != "refs/heads/main" ]; then
  refuse "dispatch this workflow from main (gh workflow run version.yml --ref main -f ref=<branch>) — it was dispatched from $(printf '%q' "$workflow_ref"); the ref input picks the line to release"
fi

if [ "$input" = "main" ] || [[ "$input" =~ ^release/v[1-9][0-9]{0,3}$ ]]; then
  printf 'branch=%s\n' "$input"
  exit 0
fi
refuse "the ref input is ${shown}: a release runs on main or on a release/vN maintenance line (e.g. release/v7), nothing else"
