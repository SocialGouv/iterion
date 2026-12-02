#!/bin/sh
# Refuse a built Go binary that carries the iterion_exact build tag, before it
# is uploaded, pushed or promoted. Exact births compile only under that tag
# and no v7.x artifact may carry it (ADR-181 D1): this probe reads what the
# binary records, so a tag that reached the build by any route — -tags,
# GOFLAGS, a build ARG, a Taskfile var, a runner's environment — is seen.
#
# Usage:
#   exact-tag-probe.sh BINARY...
#   exact-tag-probe.sh --before-lipo REAL_LIPO SLICES_FILE -- LIPO_ARGS...
#
# A binary passes only when `go version -m` reads its buildinfo, the build
# settings name its GOOS, and its -tags setting does not contain
# iterion_exact. Everything else is refused, fail-closed: a path that is not
# a regular file, a binary with no readable buildinfo (not Go, corrupted, a
# toolchain too old to read it), a build without recorded settings.
#
# A universal (fat) Mach-O is refused: `go version -m` reads only its first
# architecture slice, so a tagged second slice would pass unseen. Probe each
# slice before lipo merges them — the --before-lipo form does that. Installed
# as `lipo` ahead of the real one on PATH, it probes every input of a
# `lipo -create`, appends their paths to SLICES_FILE, then runs REAL_LIPO with
# the unchanged arguments. It refuses `lipo -replace`, which adds a slice it
# does not probe; any other lipo invocation passes straight through.
#
# Callers: .github/workflows/release.yml, .github/workflows/desktop-release.yml
# and Dockerfile, which runs a byte-identical copy of this file from a heredoc
# (the image's build context excludes scripts/). internal/ciguard
# exact_release_probe_test.go runs this file over binaries it builds, and
# exact_release_source_test.go pins every caller and the Dockerfile copy.
#
# Exit: 0 every binary passes; 1 a binary is refused; 2 usage error.
set -eu

forbidden_tag=iterion_exact

refuse() {
	printf 'exact-tag-probe: %s: refused — %s\n' "$1" "$2" >&2
}

# probe_one BINARY: 0 when BINARY passes, 1 (after a refusal line) otherwise.
probe_one() {
	bin=$1
	if [ ! -f "$bin" ]; then
		refuse "$bin" "not a regular file"
		return 1
	fi
	magic=$(od -An -tx1 -N4 "$bin" | tr -d ' \n')
	case $magic in
	cafebabe | cafebabf | bebafeca | bfbafeca)
		refuse "$bin" "universal (fat) Mach-O: go version -m reads only its first slice; probe each architecture slice before lipo"
		return 1
		;;
	esac
	if ! info=$(go version -m "$bin" 2>&1); then
		refuse "$bin" "no readable Go buildinfo (go version -m: ${info:-no output})"
		return 1
	fi
	settings=$(printf '%s\n' "$info" | awk -F '\t' '$2 == "build" { print $3 }')
	if ! printf '%s\n' "$settings" | grep -q '^GOOS='; then
		refuse "$bin" "buildinfo records no build settings, so its build tags are unknown"
		return 1
	fi
	tags=$(printf '%s\n' "$settings" | sed -n 's/^-tags=//p' | tr -d '"')
	case $tags in
	*"$forbidden_tag"*)
		refuse "$bin" "built with -tags=$tags, which contains $forbidden_tag"
		return 1
		;;
	esac
	printf 'exact-tag-probe: %s: %s, -tags=%s — no %s\n' "$bin" \
		"$(printf '%s\n' "$info" | sed -n '1s/^.*: //p')" "${tags:-none}" "$forbidden_tag"
}

if [ "${1-}" = "--before-lipo" ]; then
	if [ $# -lt 4 ] || [ "$4" != "--" ]; then
		echo "usage: exact-tag-probe.sh --before-lipo REAL_LIPO SLICES_FILE -- LIPO_ARGS..." >&2
		exit 2
	fi
	real_lipo=$2
	slices_file=$3
	shift 4
	create=false
	for arg in "$@"; do
		case $arg in
		-create) create=true ;;
		-replace)
			echo "exact-tag-probe: lipo -replace adds a slice this hook does not probe, refusing" >&2
			exit 1
			;;
		esac
	done
	if [ "$create" = false ]; then
		exec "$real_lipo" "$@"
	fi
	inputs=
	skip=false
	for arg in "$@"; do
		if [ "$skip" = true ]; then
			skip=false
			continue
		fi
		case $arg in
		-create) ;;
		-output | -arch) skip=true ;;
		-*)
			echo "exact-tag-probe: lipo -create with $arg: cannot tell its slices apart, refusing" >&2
			exit 1
			;;
		*) inputs="$inputs
$arg" ;;
		esac
	done
	if [ -z "$inputs" ]; then
		echo "exact-tag-probe: lipo -create names no input slice, refusing" >&2
		exit 1
	fi
	status=0
	old_ifs=$IFS
	set -f
	IFS='
'
	for slice in $inputs; do
		IFS=$old_ifs
		probe_one "$slice" || status=1
	done
	IFS=$old_ifs
	set +f
	if [ "$status" -ne 0 ]; then
		exit 1
	fi
	printf '%s\n' "$inputs" | sed '/^$/d' | while IFS= read -r slice; do
		case $slice in
		/*) printf '%s\n' "$slice" ;;
		*) printf '%s/%s\n' "$(pwd)" "$slice" ;;
		esac
	done >>"$slices_file"
	exec "$real_lipo" "$@"
fi

if [ $# -eq 0 ]; then
	echo "usage: exact-tag-probe.sh BINARY..." >&2
	exit 2
fi
status=0
for bin in "$@"; do
	probe_one "$bin" || status=1
done
exit "$status"
