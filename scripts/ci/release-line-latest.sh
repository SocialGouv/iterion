#!/usr/bin/env bash
# Is this release the repository's latest? A release of a maintenance line
# (release/vN) cut after a higher major exists, or any release below an
# existing stable one, must not become GitHub's "Latest release", nor move
# the images' `:latest` tag: both would send every reader of "latest" back to
# an older build.
#
# Callers, one predicate — main's copy for all three, never a tag's own:
#   - .github/workflows/version.yml, before release-it creates the GitHub
#     release (`--github.makeLatest`);
#   - .github/workflows/release.yml, before softprops edits that release
#     (`make_latest` — an edit that omits it takes GitHub's default);
#   - .github/workflows/_build-image.yml, before docker/metadata-action
#     computes a tag build's image tags (`flavor: latest=`).
# internal/ciguard/release_line_test.go runs THIS script over crafted tags.
#
# The rule: VERSION is the latest unless it is a prerelease (GitHub never
# marks one latest, and an image's `:latest` is a stable release) or a stable
# vX.Y.Z tag ABOVE it exists — a higher major, or a higher minor or patch of
# its own major (a line cut from an older commit, a re-run for an older tag).
# A tag equal to VERSION is the release itself, re-run: still the latest. The
# compare is numeric per component, at any length: v10 is above v9, 7.44.0
# above 7.43.2.
#
# Input:
#   VERSION  the version being released, X.Y.Z or X.Y.Z-<prerelease>, with
#            or without a leading `v`; empty when release-it computes no
#            version (a range with nothing to bump), in which case nothing is
#            published and the answer is false — never a guess at true.
#   stdin    the repository's tags, one per line: bare names (`v7.43.1`),
#            `refs/tags/…` names, or `git ls-remote --tags` lines
#            (`<sha><TAB>refs/tags/…`). Lines that are not a stable vX.Y.Z
#            tag (prereleases, peeled `^{}` lines, other tags) are ignored.
#
# Output on stdout, exactly one line, for the caller to append to
# $GITHUB_OUTPUT:
#   latest=true|false
# The reason goes to stderr.
#
# Exit code: 0 with an answer, 2 when VERSION is not a version.
set -euo pipefail
# [0-9] is ASCII digits only in the C locale.
export LC_ALL=C

say() { printf '%s\n' "$*" >&2; }

unusable() {
  say "release-line-latest: $*"
  exit 2
}

version="${VERSION:-}"
version="${version#v}"

if [ -z "$version" ]; then
  # Drain stdin so a writer upstream of the pipe never sees EPIPE.
  cat >/dev/null
  say "release-line-latest: no version to release — nothing is published, nothing becomes latest"
  printf 'latest=false\n'
  exit 0
fi

if [[ ! "$version" =~ ^([0-9]+\.[0-9]+\.[0-9]+)(-[0-9A-Za-z.-]+)?$ ]]; then
  unusable "VERSION is $(printf '%q' "${VERSION:-}"), expected X.Y.Z or X.Y.Z-<prerelease>"
fi
core="${BASH_REMATCH[1]}"
prerelease="${BASH_REMATCH[2]}"

# num_cmp <a> <b> — prints -1, 0 or 1 for two digit strings compared as
# whole numbers of any length: leading zeros dropped, then the longer is
# greater, then the C-locale string order decides. No arithmetic, so no
# integer range to overflow.
num_cmp() {
  local a="${1#"${1%%[!0]*}"}" b="${2#"${2%%[!0]*}"}"
  if [ "${#a}" -ne "${#b}" ]; then
    [ "${#a}" -gt "${#b}" ] && echo 1 || echo -1
  elif [ "$a" = "$b" ]; then
    echo 0
  elif [[ "$a" > "$b" ]]; then
    echo 1
  else
    echo -1
  fi
}

# semver_cmp <X.Y.Z> <X.Y.Z> — the first non-equal component decides.
semver_cmp() {
  local -a a b
  local i c
  IFS=. read -r -a a <<<"$1"
  IFS=. read -r -a b <<<"$2"
  for i in 0 1 2; do
    c="$(num_cmp "${a[$i]}" "${b[$i]}")"
    if [ "$c" != 0 ]; then
      echo "$c"
      return
    fi
  done
  echo 0
}

higher=""
while IFS= read -r line || [ -n "$line" ]; do
  name="${line##*[[:space:]]}"
  name="${name#refs/tags/}"
  if [[ "$name" =~ ^v([0-9]+\.[0-9]+\.[0-9]+)$ ]]; then
    tag="${BASH_REMATCH[1]}"
    if [ "$(semver_cmp "$tag" "$core")" = 1 ]; then
      if [ -z "$higher" ] || [ "$(semver_cmp "$tag" "${higher#v}")" = 1 ]; then
        higher="v${tag}"
      fi
    fi
  fi
done

if [ -n "$prerelease" ]; then
  say "release-line-latest: v${version} is a prerelease — never the latest release"
  printf 'latest=false\n'
  exit 0
fi
if [ -n "$higher" ]; then
  say "release-line-latest: ${higher} is released, above v${version} — v${version} is not the latest release"
  printf 'latest=false\n'
  exit 0
fi
say "release-line-latest: no stable tag above v${version} — v${version} is the latest release"
printf 'latest=true\n'
