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
# it. A PATH that does not exist ships nothing and is noted; an empty PATH is
# a usage error. Every file is read by its leading bytes, not by its name:
#   - an executable (ELF, Mach-O, PE) is held to the BINARY rules below;
#   - a package is opened and every file in it is read by these same rules,
#     a package inside a package included: zip (unzip), tar (tar), Debian
#     package (ar, tar), AppImage (its squashfs, with unsquashfs), NSIS
#     installer (7z), and a gzip, xz, zstd or bzip2 stream (decompressed with
#     its tool, then read as the file it holds);
#   - a text file (no NUL byte anywhere in it) passes: signatures,
#     checksums, SBOMs, manifests;
#   - a file the probe cannot read, and any other file, is refused: the
#     probe cannot see what it holds.
# Inside a package the rules for what is no package differ in two ways. An
# executable that holds no Go runtime is foreign native code (a bundled
# library, a WebKit helper, the NSIS uninstaller) and passes, unless UPX
# packed it, which hides any program from the probe; a file of no known
# format passes too (an icon, a font), unless it holds a Go runtime (a Go
# WebAssembly module), which holds it to the BINARY rules.
#
# BINARY: a file passes only when `go version -m` reads its buildinfo, its
# build settings name its GOOS, and its -tags setting does not contain
# iterion_exact. Everything else is refused, fail-closed: a path that is not a
# regular file, a file with no readable buildinfo (not Go, damaged, from a
# toolchain too old to read it, a WebAssembly module), a build without
# recorded settings. A universal (fat) Mach-O is split and each of its slices
# is held to these rules, since `go version -m` reads only the first one.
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
foreign=0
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

# probe_executable FILE LABEL WHERE: an executable WHERE (shipped or member)
# is. A shipped executable, and one that holds a Go runtime, is held to the
# BINARY rules; inside a package, one UPX packed is refused and any other is
# foreign native code and passes.
probe_executable() {
	if [ "$3" = shipped ] || go_runtime "$1"; then
		probe_binary "$1" "$2"
	elif LC_ALL=C grep -q -F 'UPX!' "$1"; then
		refuse "$2" "an executable packed by UPX, which hides the program it unpacks from the probe"
	else
		foreign=$((foreign + 1))
	fi
}

# nsis_installer FILE: whether FILE, a PE, is an NSIS installer. Its first
# header (flags, 0xDEADBEEF, "NullsoftInst") is found by the signature; the
# uninstaller an installer writes carries one too, with the uninstall flag
# (bit 0 of flags) set, and holds no file it installs.
nsis_installer() {
	ni_at=$(LC_ALL=C grep -a -b -o -F 'NullsoftInst' "$1" | sed -n '1s/:.*//p')
	[ -n "$ni_at" ] || return 1
	if [ "$ni_at" -ge 8 ] && [ "$(hexbytes "$1" $((ni_at - 4)) 4)" = efbeadde ] &&
		[ $(($(uint "$1" $((ni_at - 8)) 4 le) % 2)) -eq 1 ]; then
		return 1
	fi
	return 0
}

# walk_package DIR LABEL KIND: probe every regular file below DIR, the
# opened contents of the package LABEL names, as a member. A member that is
# itself a package is opened in turn, so this runs nested: its state lives in
# its positional parameters, which every call keeps apart.
walk_package() {
	if ! chmod -R u+rX "$1" >"$work/out.$serial" 2>&1; then
		refuse "$2" "its opened contents cannot be made readable: $(cat "$work/out.$serial")"
		return 0
	fi
	if [ -n "$(find "$1" -name '*
*' -print)" ]; then
		refuse "$2" "a file name inside holds a newline, which the probe cannot walk"
		return 0
	fi
	set -- "$1" "$2" "$3" "$work/list.$serial" "$probed" "$foreign"
	find "$1" -type f -print >"$4"
	while IFS= read -r wp_entry; do
		probe_file "$wp_entry" "$2!${wp_entry#"$1"/}" member
	done <"$4"
	printf 'exact-tag-probe: %s: %s opened, %s Go binaries probed, %s executables with no Go runtime\n' \
		"$2" "$3" $((probed - $5)) $((foreign - $6))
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
	if ! unzip -qq -o "$1" -d "$oz_dir" </dev/null >"$work/out" 2>&1; then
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
	if ! tar -xf "$1" -C "$ot_dir" </dev/null >"$work/out" 2>&1; then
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
	if ! ar t "$1" </dev/null >"$work/members" 2>"$work/out"; then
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
			if ! ar p "$1" "$od_member" </dev/null >"$work/member" 2>"$work/out" ||
				! tar -xf "$work/member" -C "$od_dir/$od_member" </dev/null >"$work/out" 2>&1; then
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
	if ! unsquashfs -no-progress -no-xattrs -d "$oa_dir" -o "$oa_offset" "$1" </dev/null >"$work/out" 2>&1; then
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
	if ! 7z x -y -bd -o"$on_dir" "$1" </dev/null >"$work/out" 2>&1; then
		refuse "$2" "7z cannot open it: $(cat "$work/out")"
		return 0
	fi
	walk_package "$on_dir" "$2" "NSIS installer"
}

# open_stream FILE LABEL WHERE TOOL: a compressed stream, decompressed with
# TOOL and read, WHERE it is, as the file it holds: a tarball is a tar archive
# once decompressed.
open_stream() {
	need "$4" "$2" "$4 stream" || return 0
	scratch
	set -- "$1" "$2" "$3" "$4" "$work/stream.$serial"
	if ! "$4" -dc <"$1" >"$5" 2>"$work/out.$serial"; then
		refuse "$2" "$4 cannot decompress it: $(cat "$work/out.$serial")"
		return 0
	fi
	probe_file "$5" "$2" "$3"
	rm -f "$5"
}

# is_ustar FILE: a tar archive, by the ustar magic its first header carries
# at offset 257.
is_ustar() {
	[ "$(wc -c <"$1" | tr -d ' ')" -ge 262 ] && [ "$(hexbytes "$1" 257 5)" = 7573746172 ]
}

# is_text FILE: no NUL byte anywhere in FILE.
is_text() {
	! od -An -tx1 -v "$1" | grep -q ' 00'
}

# probe_file FILE LABEL WHERE: hold one file to the --payload rules, WHERE
# it is: shipped (a path a shipping step names, or a file below one) or
# member (a file inside an opened package).
probe_file() {
	if [ ! -f "$1" ]; then
		refuse "$2" "not a regular file"
		return 0
	fi
	if [ ! -r "$1" ]; then
		refuse "$2" "not readable, so the probe cannot see what it holds"
		return 0
	fi
	case $(magic "$1") in
	7f454c46)
		if [ "$(hexbytes "$1" 8 3)" = 414902 ]; then
			open_appimage "$1" "$2"
		else
			probe_executable "$1" "$2" "$3"
		fi
		;;
	4d5a*)
		if ! go_runtime "$1" && nsis_installer "$1"; then
			open_nsis "$1" "$2"
		else
			probe_executable "$1" "$2" "$3"
		fi
		;;
	feedface | cefaedfe | feedfacf | cffaedfe | cafebabe | cafebabf | bebafeca | bfbafeca)
		probe_executable "$1" "$2" "$3"
		;;
	504b0304 | 504b0506)
		open_zip "$1" "$2"
		;;
	213c6172)
		if [ "$(hexbytes "$1" 0 8)" = 213c617263683e0a ]; then
			open_deb "$1" "$2"
		else
			refuse "$2" "a binary file of no format the probe opens: it cannot see what the file holds"
		fi
		;;
	1f8b*) open_stream "$1" "$2" "$3" gzip ;;
	fd377a58) open_stream "$1" "$2" "$3" xz ;;
	28b52ffd) open_stream "$1" "$2" "$3" zstd ;;
	425a68*) open_stream "$1" "$2" "$3" bzip2 ;;
	*)
		if is_ustar "$1"; then
			open_tar "$1" "$2"
		elif [ "$3" = member ]; then
			if go_runtime "$1" && ! is_text "$1"; then
				probe_binary "$1" "$2"
			fi
		elif is_text "$1"; then
			printf 'exact-tag-probe: %s: text, no executable\n' "$2"
		else
			refuse "$2" "a binary file of no format the probe opens: it cannot see what the file holds"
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
		probe_file "$pp_path" "$pp_path" shipped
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
		probe_file "$pp_entry" "$pp_entry" shipped
	done <"$pp_list"
}

if [ "${1-}" = "--payload" ]; then
	shift
	if [ $# -eq 0 ]; then
		echo "usage: exact-tag-probe.sh --payload PATH..." >&2
		exit 2
	fi
	for path in "$@"; do
		if [ -z "$path" ]; then
			echo "exact-tag-probe: an empty PATH names nothing (an unset variable in the step?)" >&2
			exit 2
		fi
	done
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
