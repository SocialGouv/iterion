#!/usr/bin/env bash
# Is this release the repository's latest? A release of a maintenance line
# (release/vN) cut after a higher major exists must not become GitHub's
# "Latest release", nor move the images' `:latest` tag: both would send every
# reader of "latest" back to the older major.
#
# Callers, one predicate:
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
# v* tag of a HIGHER major exists. Within one major the releases are cut in
# order — the release/vN line exists only once main is held for N+1 and cuts
# no N.x of its own — so the release being cut is that major's newest. The
# compare is numeric: v10 is above v9.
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

if [[ ! "$version" =~ ^([0-9]+)\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$ ]]; then
  unusable "VERSION is $(printf '%q' "${VERSION:-}"), expected X.Y.Z or X.Y.Z-<prerelease>"
fi
major="${BASH_REMATCH[1]}"
prerelease="${BASH_REMATCH[2]}"

higher=""
while IFS= read -r line || [ -n "$line" ]; do
  name="${line##*[[:space:]]}"
  name="${name#refs/tags/}"
  if [[ "$name" =~ ^v([0-9]+)\.[0-9]+\.[0-9]+$ ]]; then
    # 10#: a numeric compare that also reads a leading zero as decimal.
    if (( 10#${BASH_REMATCH[1]} > 10#$major )); then
      if [ -z "$higher" ] || (( 10#${BASH_REMATCH[1]} > 10#${higher#v} )); then
        higher="v${BASH_REMATCH[1]}"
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
  say "release-line-latest: ${higher} is released, above v${major} — v${version} is a maintenance release, not the latest"
  printf 'latest=false\n'
  exit 0
fi
say "release-line-latest: no stable tag above v${major} — v${version} is the latest release"
printf 'latest=true\n'
