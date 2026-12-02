#!/usr/bin/env bash
# The major hold's verdict: does this release run cut a tag, or does it stand
# down while main carries a breaking change? Driven by
# .github/workflows/version.yml, which gathers the facts from the tree
# release-it is about to release and hands them over as environment variables.
#
# Why it is a file: the verdict decides whether a version tag is cut at all,
# and as inline workflow bash nothing in the tree could redden on it — not the
# exact-version rule, not the numeric major compare, not the refusal of a
# non-major dispatch. internal/ciguard/release_major_hold_test.go runs THIS
# script over crafted facts.
#
# The rule: release-it cuts a major from a single `feat!:` commit, and an
# explicit dispatch increment overrides the bump its changelog recommends
# (@release-it/conventional-changelog reads the explicit increment last) — so
# the first `!` after v7 would auto-cut v8, and a dispatched `minor` would ship
# the breaking changes under a 7.x minor. This release hold answers every run
# instead:
#   - an automatic run (the release that follows a green heavy run of main)
#     skips GREEN with a notice naming the held version and the dispatch
#     that cuts it;
#   - a dispatched patch, minor, explicit same-major version or blank input
#     from main is refused while a major is pending;
#   - only the exact N+1.0.0 dispatch cuts a major (`major` and every version
#     above N are refused with that message);
#   - on a release/vN maintenance line, no major is ever cut: a dispatch
#     releases patch, minor or an explicit vN.x.y version, and is refused
#     when it asks for a major (`major`, any other major's version) or when
#     the line itself carries a breaking change (a recommended major) — the
#     line ships fixes under vN, and its major is main's to cut. A line whose
#     last release is not a vN.x.y (release/v7 carrying v8.x tags) is refused
#     too, and so is an automatic run on a line: only a dispatch releases
#     one;
#   - any other ref is refused: version.yml releases main or release/vN;
#   - on every ref, an input that is not blank, patch, minor, major or an
#     explicit X.Y.Z (each number of at most eight digits) is refused before
#     any rule reads it, and an explicit X.Y.Z that is not above CURRENT is
#     refused: release-it releases any valid version it is handed, and a
#     lower one becomes the branch's last tag, the base of every later bump
#     (7.44.1 cut over main's 8.0.0 makes main's next release 7.45.0).
# The release hold (this script, automatic, from the first `!`) and the cut
# gate (the operator's go/no-go checklist) are two different events; this
# script is only the former.
#
# Environment — every value as the workflow gathers it:
#   EVENT        github.event_name: workflow_run (the automatic release) or
#                workflow_dispatch.
#   REF          the branch being released (`git rev-parse --abbrev-ref
#                HEAD`).
#   INPUT        the workflow_dispatch `version` input; empty on every other
#                event.
#   CURRENT      the latest released version, bare X.Y.Z (`git describe
#                --tags --abbrev=0` with the leading `v` stripped).
#   RECOMMENDED  the version release-it computes with no increment
#                (`release-it --release-version --ci`); empty when no commit
#                since the last tag bumps.
#
# Output on stdout, exactly one line, for the caller to append to
# $GITHUB_OUTPUT:
#   verdict=release|skip
# Everything else goes to stderr: it belongs in the job log, not in the
# caller's parsing.
#
# Exit code: 0 with a verdict, 1 when the request is refused (the step fails
# and release-it is skipped), 2 when the facts cannot support any verdict —
# a hold that answers on a guess releases on a guess.
set -euo pipefail
# [0-9] is ASCII digits only in the C locale: under a UTF-8 locale bash's
# regex also matches other scripts' digits, which no numeric compare reads.
export LC_ALL=C

say() { printf '%s\n' "$*" >&2; }

refuse() {
  echo "::error::$*" >&2
  exit 1
}

# unusable <message> — the facts cannot support any verdict, release or skip.
unusable() {
  say "release-major-hold: $*"
  exit 2
}

# Every number is canonical — no leading zero, which `$(( ))` would read as
# octal — and at most nine digits: bash's `[ -gt ]` fails on a number past
# its integer range, and inside an `if` that failure reads as false — a
# compare that silently answers "not greater" releases.
VERSION_RE='^(0|[1-9][0-9]{0,8})\.(0|[1-9][0-9]{0,8})\.(0|[1-9][0-9]{0,8})$'

event="${EVENT:-}"
ref="${REF:-}"
input="${INPUT:-}"
current="${CURRENT:-}"
recommended="${RECOMMENDED:-}"
# The input as the log shows it: shell-quoted, so a newline in operator text
# cannot start a line the runner would read as a workflow command.
shown="$(printf '%q' "$input")"

case "$event" in
  workflow_run|workflow_dispatch) ;;
  *) unusable "EVENT is '${event}', expected workflow_run or workflow_dispatch" ;;
esac
[ -n "$ref" ] || unusable "REF is empty — the hold judges the branch being released, none was given"
# `[[ =~ ]]` matches the whole value; a grep would match line by line and
# pass a multi-line value whose other lines are no version.
[[ "$current" =~ $VERSION_RE ]] || unusable "CURRENT is $(printf '%q' "$current"), expected a bare X.Y.Z version"
[ -z "$recommended" ] || [[ "$recommended" =~ $VERSION_RE ]] || unusable "RECOMMENDED is $(printf '%q' "$recommended"), expected a bare X.Y.Z version or empty"
case "$event" in
  workflow_run)
    [ -z "$input" ] || unusable "EVENT is $event, which carries no version input, but INPUT is ${shown}"
    ;;
esac

# The input's shapes, on every ref: blank, patch, minor, major (refused
# below with its own message) or an explicit X.Y.Z, each number without a
# leading zero and of at most eight digits, one below VERSION_RE's nine, so
# the input's tag and release-it's next bump of it (99999999 → 100000000)
# both stay versions a later run of the branch can judge.
# release-it releases any other input under a version no rule below judges:
# `v9.0.0` as the tag vv9.0.0, ` 9.0.0` with its space, `7` coerced to 7.0.0,
# `premajor` as the next major's prerelease. A prerelease or a number past
# eight digits is refused too: its tag, or the next bump of it, becomes a
# CURRENT or RECOMMENDED no later run of the branch can judge (exit 2), and
# `7.44.0-.` is no semver at all —
# release-it releases nothing and exits 0.
case "$input" in
  ''|patch|minor|major) ;;
  *)
    [[ "$input" =~ ^(0|[1-9][0-9]{0,7})\.(0|[1-9][0-9]{0,7})\.(0|[1-9][0-9]{0,7})$ ]] ||
      refuse "the version input is patch, minor or an explicit X.Y.Z version (numbers of at most eight digits, no leading zero) — received ${shown}"
    ;;
esac

major="${current%%.*}"
next=$((major + 1))

# number_above A B — canonical decimal digit strings (no leading zero, as
# VERSION_RE and the input shape require): true when A > B. It compares
# digit strings, never bash integers, so no compare depends on `-gt`.
number_above() {
  local a="$1" b="$2"
  [ "${#a}" -ne "${#b}" ] && { [ "${#a}" -gt "${#b}" ]; return; }
  [[ "$a" > "$b" ]]
}

# refuse_unless_above_current — the explicit input X.Y.Z is above CURRENT,
# compared component by component, or the dispatch is refused.
refuse_unless_above_current() {
  local i1 i2 i3 c1 c2 c3
  IFS=. read -r i1 i2 i3 <<<"$input"
  IFS=. read -r c1 c2 c3 <<<"$current"
  if [ "$i1" != "$c1" ]; then
    number_above "$i1" "$c1" && return 0
    # Only a line release-line-ref.sh accepts is named as the remedy.
    if [[ "$i1" =~ ^[1-9][0-9]{0,3}$ ]]; then
      refuse "v${i1}.x ships from release/v${i1}, never from ${ref}, which released v${current} — dispatch with ref release/v${i1}; received ${shown}"
    fi
    refuse "v${i1}.x has no release line and never ships from ${ref}, which released v${current}; received ${shown}"
  fi
  if [ "$i2" != "$c2" ]; then
    number_above "$i2" "$c2" && return 0
  elif number_above "$i3" "$c3"; then
    return 0
  fi
  refuse "an explicit version is cut above the last release v${current} of ${ref} — received ${shown}"
}

# A major is pending when the recommended bump leaves the current major. The
# compare is numeric on purpose: a string compare reads 10.0.0 as below 9.x.
held=false
if [ -n "$recommended" ] && [ "${recommended%%.*}" -gt "$major" ]; then
  held=true
fi

# A release/vN maintenance line: patch and minor of vN, never a major. Its
# compares are string equalities of canonical numbers (no leading zero on
# either side), so an unexpected value is unequal and refused.
if [[ "$ref" =~ ^release/v([1-9][0-9]{0,3})$ ]]; then
  line="${BASH_REMATCH[1]}"
  [ "$event" = workflow_dispatch ] || refuse "${ref} is released by an operator's dispatch only — an automatic run releases main"
  if [ "$major" != "$line" ]; then
    refuse "${ref} ships v${line}.x only, but its last release is v${current} — the line was cut from the wrong commit"
  fi
  if [ "$held" = true ]; then
    refuse "${ref} carries a breaking change (its commits since v${current} recommend v${recommended}): a maintenance line takes fixes, never a major — revert the breaking commit on ${ref}, or land it on main for v${next}.0.0"
  fi
  case "$input" in
    ''|patch|minor) ;;
    major) refuse "${ref} never cuts a major: it ships v${line}.x fixes, and v${next}.0.0 is cut from main" ;;
    *)
      leading="${input%%.*}"
      if [ "$leading" != "$line" ]; then
        refuse "${ref} ships v${line}.x only — received ${shown}; dispatch patch, minor or an explicit ${line}.x.y"
      fi
      refuse_unless_above_current
      ;;
  esac
  printf 'verdict=release\n'
  exit 0
fi

[ "$ref" = main ] || refuse "the release hold answers main and release/vN lines only — received ref $(printf '%q' "$ref")"

case "$event" in
  workflow_run)
    if [ "$held" = true ]; then
      say "::notice::Release held: the commits since v${current} recommend v${recommended}, a major. No tag is cut; an operator cuts it by dispatching this workflow with version ${next}.0.0."
      printf 'verdict=skip\n'
      exit 0
    fi
    printf 'verdict=release\n'
    exit 0
    ;;
esac

# workflow_dispatch: an operator's explicit request. Its one door to a major
# is the exact next version.
if [ "$input" = "${next}.0.0" ]; then
  printf 'verdict=release\n'
  exit 0
fi

if [ "$input" = "major" ]; then
  refuse "a major is cut by dispatching exactly ${next}.0.0, not with the word 'major'"
fi

leading="${input%%.*}"
case "$leading" in
  ''|*[!0-9]*) ;;
  *)
    if number_above "$leading" "$major"; then
      refuse "a major is cut by dispatching exactly ${next}.0.0 — received ${shown} claims a version above v${major}"
    fi
    refuse_unless_above_current
    ;;
esac

# Every remaining input — patch, minor, an explicit version of the current
# major, an empty input (the recommended bump) — would ship the pending
# breaking changes under the old major.
if [ "$held" = true ]; then
  refuse "main is held for v${next}: a patch or minor cut from main would ship its breaking changes under v${major}. Dispatch version ${next}.0.0 to cut the major, or release the fix from release/v${major} — received ${shown}"
fi
printf 'verdict=release\n'
