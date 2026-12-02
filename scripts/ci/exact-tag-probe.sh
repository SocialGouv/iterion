#!/bin/sh
# Refuse a shipped Go binary built with the iterion_exact build tag. Exact
# births compile only under that tag and no v7.x artifact may carry it
# (ADR-181 D1). The probe reads what each binary records, its Go buildinfo,
# so it holds whatever route brought the tag into the build.
#
# Usage:
#   exact-tag-probe.sh --payload PATH...
#   exact-tag-probe.sh BINARY...
#
# --payload probes what one shipping step ships (a signature, an upload, a
# release): each PATH is a file or a directory walked whole, as the step names
# it. A PATH that does not exist ships nothing and is noted. Every file is
# read by its leading bytes, not by its name:
#   - an executable (ELF, Mach-O, PE) is held to the BINARY rules below;
#   - a package the release workflows build is opened and every Go binary in
#     it is held to the BINARY rules: zip (unzip), tar under any compression
#     tar reads (tar), Debian package (ar, tar), AppImage (its squashfs, with
#     unsquashfs) and NSIS installer (7z). Inside a package, an executable
#     that holds no Go runtime is foreign native code (a bundled library, a
#     WebKit helper) and passes;
#   - a text file (no NUL byte in its first 8000 bytes) passes: signatures,
#     checksums, SBOMs, manifests;
#   - any other file is refused: the probe cannot see what it holds.
#
# BINARY: a file passes only when `go version -m` reads its buildinfo, its
# build settings name its GOOS, and its -tags setting does not contain
# iterion_exact. Everything else is refused, fail-closed: a path that is not a
# regular file, a file with no readable buildinfo (not Go, damaged, from a
# toolchain too old to read it), a build without recorded settings. A
# universal (fat) Mach-O is split and each of its slices is held to these
# rules, since `go version -m` reads only the first one.
#
# A Go runtime is recognised by the strings every Go binary carries: the
# runtime.goexit function name of its symbol table and the buildinfo magic.
#
# Callers: .github/workflows/release.yml and desktop-release.yml run one probe
# step immediately before every step that signs, uploads or releases, over the
# paths that step ships; internal/ciguard exact_release_source_test.go pins
# those steps. Images are probed by the exact-tag-probe stage of each
# Dockerfile, not by this script.
#
# Exit: 0 everything passes; 1 something is refused; 2 usage error.
set -eu

forbidden_tag=iterion_exact
status=0
probed=0
work=
serial=0

refuse() {
	printf 'exact-tag-probe: %s: refused — %s\n' "$1" "$2" >&2
	status=1
}

cleanup() {
	case $work in
	*/exact-tag-probe.*)
		chmod -R u+rwx "$work" 2>/dev/null || true
		rm -rf "$work"
		;;
	esac
}

# scratch makes the probe's own temporary directory, once; every file the
# probe writes lives below it and goes with it at exit.
scratch() {
	if [ -z "$work" ]; then
		work=$(mktemp -d "${TMPDIR:-/tmp}/exact-tag-probe.XXXXXX")
		trap cleanup EXIT
		trap 'exit 1' HUP INT TERM
	fi
	serial=$((serial + 1))
}

# hexbytes FILE OFFSET COUNT: the bytes at OFFSET, as lowercase hex.
hexbytes() {
	od -An -tx1 -v -j "$2" -N "$3" "$1" | tr -d ' \n'
}

magic() {
	hexbytes "$1" 0 4
}

# uint FILE OFFSET SIZE be|le: the unsigned integer stored at OFFSET.
uint() {
	od -An -tu1 -v -j "$2" -N "$3" "$1" | awk -v order="$4" '
		{ for (i = 1; i <= NF; i++) b[n++] = $i }
		END {
			v = 0
			if (order == "be") { for (i = 0; i < n; i++) v = v * 256 + b[i] }
			else { for (i = n - 1; i >= 0; i--) v = v * 256 + b[i] }
			printf "%.0f\n", v
		}'
}

go_runtime() {
	LC_ALL=C grep -q -F -e 'runtime.goexit' -e ' Go buildinf:' "$1"
}

# probe_binary FILE LABEL: hold FILE to the BINARY rules; LABEL names it in
# what the probe prints.
probe_binary() {
	pb_file=$1
	pb_label=$2
	if [ ! -f "$pb_file" ]; then
		refuse "$pb_label" "not a regular file"
		return 0
	fi
	case $(magic "$pb_file") in
	cafebabe | cafebabf)
		probe_fat "$pb_file" "$pb_label"
		return 0
		;;
	bebafeca | bfbafeca)
		refuse "$pb_label" "universal (fat) Mach-O with a little-endian header, which the probe does not split"
		return 0
		;;
	esac
	if ! pb_info=$(GOTOOLCHAIN=local go version -m "$pb_file" 2>&1); then
		refuse "$pb_label" "no readable Go buildinfo (go version -m: ${pb_info:-no output})"
		return 0
	fi
	pb_settings=$(printf '%s\n' "$pb_info" | awk -F '\t' '$2 == "build" { print $3 }')
	if ! printf '%s\n' "$pb_settings" | grep -q '^GOOS='; then
		refuse "$pb_label" "buildinfo records no build settings, so its build tags are unknown"
		return 0
	fi
	pb_tags=$(printf '%s\n' "$pb_settings" | sed -n 's/^-tags=//p' | tr -d '"')
	case $pb_tags in
	*"$forbidden_tag"*)
		refuse "$pb_label" "built with -tags=$pb_tags, which contains $forbidden_tag"
		return 0
		;;
	esac
	probed=$((probed + 1))
	printf 'exact-tag-probe: %s: %s, -tags=%s — no %s\n' "$pb_label" \
		"$(printf '%s\n' "$pb_info" | sed -n '1s/^.*: //p')" "${pb_tags:-none}" "$forbidden_tag"
}

# probe_fat FILE LABEL: split a universal Mach-O (fat_arch or fat_arch_64
# entries, big-endian, as lipo writes them) and hold every slice to the
# BINARY rules.
probe_fat() {
	pf_file=$1
	pf_label=$2
	case $(magic "$pf_file") in
	cafebabe) pf_entry=20 pf_word=4 ;;
	*) pf_entry=32 pf_word=8 ;;
	esac
	pf_size=$(wc -c <"$pf_file" | tr -d ' ')
	pf_count=$(uint "$pf_file" 4 4 be)
	if [ "$pf_count" -lt 1 ] || [ "$pf_count" -gt 64 ] || [ $((8 + pf_count * pf_entry)) -gt "$pf_size" ]; then
		refuse "$pf_label" "universal (fat) Mach-O header lists $pf_count slices, which the file cannot hold"
		return 0
	fi
	scratch
	pf_i=0
	while [ "$pf_i" -lt "$pf_count" ]; do
		pf_at=$((8 + pf_i * pf_entry))
		pf_cpu=$(hexbytes "$pf_file" "$pf_at" 4)
		pf_off=$(uint "$pf_file" $((pf_at + 8)) "$pf_word" be)
		pf_len=$(uint "$pf_file" $((pf_at + 8 + pf_word)) "$pf_word" be)
		pf_i=$((pf_i + 1))
		pf_name="$pf_label (slice $pf_i of $pf_count, cputype 0x$pf_cpu)"
		if [ "$pf_len" -lt 1 ] || [ $((pf_off + pf_len)) -gt "$pf_size" ]; then
			refuse "$pf_name" "the slice ($pf_len bytes at offset $pf_off) lies outside the file"
			continue
		fi
		pf_slice="$work/slice.$serial.$pf_i"
		tail -c +$((pf_off + 1)) "$pf_file" | head -c "$pf_len" >"$pf_slice"
		case $(magic "$pf_slice") in
		feedface | cefaedfe | feedfacf | cffaedfe) probe_binary "$pf_slice" "$pf_name" ;;
		*) refuse "$pf_name" "not a thin Mach-O" ;;
		esac
		rm -f "$pf_slice"
	done
}

# probe_member FILE LABEL: a file inside an opened package. An executable
# that holds a Go runtime is held to the BINARY rules; anything else is not
# Go and passes.
probe_member() {
	case $(magic "$1") in
	7f454c46 | feedface | cefaedfe | feedfacf | cffaedfe | cafebabe | cafebabf | bebafeca | bfbafeca | 4d5a*)
		if go_runtime "$1"; then
			probe_binary "$1" "$2"
		else
			foreign=$((foreign + 1))
		fi
		;;
	esac
}

# walk_package DIR LABEL KIND: probe every regular file below DIR, the
# opened contents of the package LABEL names.
walk_package() {
	wp_dir=$1
	wp_label=$2
	if [ -n "$(find "$wp_dir" -name '*
*' -print)" ]; then
		refuse "$wp_label" "a file name inside holds a newline, which the probe cannot walk"
		return 0
	fi
	wp_list="$work/list.$serial"
	find "$wp_dir" -type f -print >"$wp_list"
	wp_before=$probed
	foreign=0
	while IFS= read -r wp_entry; do
		probe_member "$wp_entry" "$wp_label!${wp_entry#"$wp_dir"/}"
	done <"$wp_list"
	printf 'exact-tag-probe: %s: %s opened, %s Go binaries probed, %s executables with no Go runtime\n' \
		"$wp_label" "$3" $((probed - wp_before)) "$foreign"
}

# need TOOL LABEL KIND: whether TOOL is on PATH; refuses LABEL when not.
need() {
	if command -v "$1" >/dev/null 2>&1; then
		return 0
	fi
	refuse "$2" "a $3 the probe opens with $1, which is not on PATH"
	return 1
}

open_zip() {
	need unzip "$2" zip || return 0
	scratch
	oz_dir="$work/zip.$serial"
	mkdir "$oz_dir"
	if ! unzip -qq -o "$1" -d "$oz_dir" >"$work/out" 2>&1; then
		refuse "$2" "unzip cannot open it: $(cat "$work/out")"
		return 0
	fi
	walk_package "$oz_dir" "$2" zip
}

open_tar() {
	need tar "$2" "tar archive" || return 0
	scratch
	ot_dir="$work/tar.$serial"
	mkdir "$ot_dir"
	if ! tar -xf "$1" -C "$ot_dir" >"$work/out" 2>&1; then
		refuse "$2" "tar cannot open it as an archive: $(cat "$work/out")"
		return 0
	fi
	walk_package "$ot_dir" "$2" "tar archive"
}

open_deb() {
	need ar "$2" "Debian package" || return 0
	need tar "$2" "Debian package" || return 0
	scratch
	od_dir="$work/deb.$serial"
	mkdir "$od_dir"
	if ! ar t "$1" >"$work/members" 2>"$work/out"; then
		refuse "$2" "ar cannot list it: $(cat "$work/out")"
		return 0
	fi
	od_data=0
	while IFS= read -r od_member; do
		od_member=${od_member%/}
		case $od_member in
		debian-binary) ;;
		control.tar | control.tar.* | data.tar | data.tar.*)
			case $od_member in data.*) od_data=$((od_data + 1)) ;; esac
			mkdir "$od_dir/$od_member"
			if ! ar p "$1" "$od_member" >"$work/member" 2>"$work/out" ||
				! tar -xf "$work/member" -C "$od_dir/$od_member" >"$work/out" 2>&1; then
				refuse "$2" "cannot extract its $od_member: $(cat "$work/out")"
				return 0
			fi
			;;
		*)
			refuse "$2" "an ar archive with member $od_member, which is not a Debian package's"
			return 0
			;;
		esac
	done <"$work/members"
	if [ "$od_data" -ne 1 ]; then
		refuse "$2" "an ar archive with $od_data data.tar members, not a Debian package"
		return 0
	fi
	walk_package "$od_dir" "$2" "Debian package"
}

# open_appimage FILE LABEL: an AppImage is an ELF runtime with a squashfs
# appended where the runtime's section headers end.
open_appimage() {
	case $(hexbytes "$1" 5 1) in
	01) oa_order=le ;;
	02) oa_order=be ;;
	*)
		refuse "$2" "an AppImage whose ELF header names no byte order"
		return 0
		;;
	esac
	case $(hexbytes "$1" 4 1) in
	02)
		oa_shoff=$(uint "$1" 40 8 "$oa_order")
		oa_shentsize=$(uint "$1" 58 2 "$oa_order")
		oa_shnum=$(uint "$1" 60 2 "$oa_order")
		;;
	01)
		oa_shoff=$(uint "$1" 32 4 "$oa_order")
		oa_shentsize=$(uint "$1" 46 2 "$oa_order")
		oa_shnum=$(uint "$1" 48 2 "$oa_order")
		;;
	*)
		refuse "$2" "an AppImage whose ELF header names no class"
		return 0
		;;
	esac
	oa_offset=$((oa_shoff + oa_shentsize * oa_shnum))
	if [ "$(hexbytes "$1" "$oa_offset" 4)" != 68737173 ]; then
		refuse "$2" "an AppImage with no squashfs where its runtime ends (offset $oa_offset)"
		return 0
	fi
	need unsquashfs "$2" AppImage || return 0
	scratch
	oa_dir="$work/appimage.$serial"
	if ! unsquashfs -no-progress -no-xattrs -d "$oa_dir" -o "$oa_offset" "$1" >"$work/out" 2>&1; then
		refuse "$2" "unsquashfs cannot open its squashfs at offset $oa_offset: $(cat "$work/out")"
		return 0
	fi
	walk_package "$oa_dir" "$2" AppImage
}

open_nsis() {
	need 7z "$2" "NSIS installer" || return 0
	scratch
	on_dir="$work/nsis.$serial"
	mkdir "$on_dir"
	if ! 7z x -y -bd -o"$on_dir" "$1" >"$work/out" 2>&1; then
		refuse "$2" "7z cannot open it: $(cat "$work/out")"
		return 0
	fi
	walk_package "$on_dir" "$2" "NSIS installer"
}

is_text() {
	! head -c 8000 "$1" | od -An -tx1 -v | grep -q ' 00'
}

# probe_shipped FILE LABEL: hold one shipped file to the --payload rules.
probe_shipped() {
	ps_file=$1
	ps_label=$2
	if [ ! -f "$ps_file" ]; then
		refuse "$ps_label" "not a regular file"
		return 0
	fi
	ps_magic=$(magic "$ps_file")
	case $ps_magic in
	7f454c46)
		if [ "$(hexbytes "$ps_file" 8 3)" = 414902 ]; then
			open_appimage "$ps_file" "$ps_label"
		else
			probe_binary "$ps_file" "$ps_label"
		fi
		;;
	4d5a*)
		if ! go_runtime "$ps_file" && LC_ALL=C grep -q -F 'NullsoftInst' "$ps_file"; then
			open_nsis "$ps_file" "$ps_label"
		else
			probe_binary "$ps_file" "$ps_label"
		fi
		;;
	feedface | cefaedfe | feedfacf | cffaedfe | cafebabe | cafebabf | bebafeca | bfbafeca)
		probe_binary "$ps_file" "$ps_label"
		;;
	504b0304 | 504b0506)
		open_zip "$ps_file" "$ps_label"
		;;
	213c6172)
		if [ "$(hexbytes "$ps_file" 0 8)" = 213c617263683e0a ]; then
			open_deb "$ps_file" "$ps_label"
		else
			refuse "$ps_label" "a binary file of no format the probe opens: it cannot see what the file holds"
		fi
		;;
	1f8b* | fd377a58 | 28b52ffd | 425a68*)
		open_tar "$ps_file" "$ps_label"
		;;
	*)
		if [ "$(hexbytes "$ps_file" 257 5)" = 7573746172 ]; then
			open_tar "$ps_file" "$ps_label"
		elif is_text "$ps_file"; then
			printf 'exact-tag-probe: %s: text, no executable\n' "$ps_label"
		else
			refuse "$ps_label" "a binary file of no format the probe opens: it cannot see what the file holds"
		fi
		;;
	esac
}

# probe_payload PATH: one path a shipping step names, a file or a directory.
probe_payload() {
	pp_path=$1
	if [ ! -e "$pp_path" ] && [ ! -L "$pp_path" ]; then
		printf 'exact-tag-probe: %s: not present, so the step ships nothing from it\n' "$pp_path"
		return 0
	fi
	if [ -L "$pp_path" ] || [ ! -d "$pp_path" ]; then
		probe_shipped "$pp_path" "$pp_path"
		return 0
	fi
	if [ -n "$(find "$pp_path" -name '*
*' -print)" ]; then
		refuse "$pp_path" "a file name below holds a newline, which the probe cannot walk"
		return 0
	fi
	scratch
	pp_list="$work/payload.$serial"
	find "$pp_path" ! -type d -print >"$pp_list"
	if [ ! -s "$pp_list" ]; then
		printf 'exact-tag-probe: %s: an empty directory, so the step ships nothing from it\n' "$pp_path"
		return 0
	fi
	while IFS= read -r pp_entry; do
		probe_shipped "$pp_entry" "$pp_entry"
	done <"$pp_list"
}

if [ "${1-}" = "--payload" ]; then
	shift
	if [ $# -eq 0 ]; then
		echo "usage: exact-tag-probe.sh --payload PATH..." >&2
		exit 2
	fi
	for path in "$@"; do
		probe_payload "$path"
	done
else
	if [ $# -eq 0 ]; then
		echo "usage: exact-tag-probe.sh --payload PATH... | exact-tag-probe.sh BINARY..." >&2
		exit 2
	fi
	for bin in "$@"; do
		probe_binary "$bin" "$bin"
	done
fi
if [ "$status" -ne 0 ]; then
	exit 1
fi
printf 'exact-tag-probe: %s Go binaries probed, none built with %s\n' "$probed" "$forbidden_tag"
