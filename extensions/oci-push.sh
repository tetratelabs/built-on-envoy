#!/usr/bin/env bash
# Copyright Built On Envoy
# SPDX-License-Identifier: Apache-2.0
# The full text of the Apache license is available in the LICENSE file at
# the root of the repo.

# Publishes native extension artifacts (dynamic modules and Go plugins) as multi-platform OCI images.
#
# Every platform is published the same way: a native build writes the artifact's file layout to a
# dist directory, which is pushed by digest as an image-shaped single-platform manifest ("platform").
# Once every platform has been pushed, the digests are merged into the tagged multi-platform index
# ("index"). The resulting images are equivalent to the ones `docker buildx` produces from a
# `FROM scratch` Dockerfile, so they can still be used in `COPY --from` and pulled with docker.
#
# Usage:
#   oci-push.sh platform <dist-dir> <os> <arch> <repo> <digest-file> [oras push flags...]
#   oci-push.sh index <repo> <tag[,tag...]> <digest-file>... [oras manifest index create flags...]
#
# The extra flags are passed to oras unchanged, and are typically `--annotation "key=value"` pairs.
#
# Environment:
#   ORAS                   oras command to run (default: oras). Requires oras >= 1.3.
#   BOE_REGISTRY_INSECURE  when "true", talk to the registry over plain HTTP.
#
# Keep this script compatible with bash 3.2 and BSD userland: it also runs on macOS.

set -euo pipefail

usage() {
	sed -n '/^# Usage:/,/^# Keep/p' "$0" | sed -e '$d' -e 's/^# \{0,1\}//' >&2
	exit 2
}

# shellcheck disable=SC2206 # Word splitting is intended: ORAS may be a command with arguments.
ORAS_CMD=(${ORAS:-oras})
PLAIN_HTTP=()
if [ "${BOE_REGISTRY_INSECURE:-}" = "true" ]; then
	PLAIN_HTTP=(--plain-http)
fi

sha256() {
	if command -v sha256sum >/dev/null 2>&1; then
		sha256sum "$1" | cut -d' ' -f1
	else
		shasum -a 256 "$1" | cut -d' ' -f1
	fi
}

# make_layer <dist-dir> <out-tar> <work-dir>: writes a reproducible tar of the dist directory
# contents: entries at the root (no leading ./, like buildx layers) in a stable order, owned by
# root, with a fixed mtime (SOURCE_DATE_EPOCH, or 0) and without host-specific metadata. The same
# dist contents always produce the same layer digest.
make_layer() {
	local dist=$1 out=$2 work=$3
	local root=$work/root list=$work/entries

	[ -n "$(cd "$dist" && ls -A)" ] || { echo "error: $dist is empty" >&2; exit 1; }
	# Normalize mtimes on a copy, since bsdtar (macOS) has no option to override them.
	mkdir -p "$root"
	cp -R "$dist"/. "$root"/
	local stamp
	stamp=$(TZ=UTC date -u -r "${SOURCE_DATE_EPOCH:-0}" +%Y%m%d%H%M.%S 2>/dev/null ||
		TZ=UTC date -u -d "@${SOURCE_DATE_EPOCH:-0}" +%Y%m%d%H%M.%S)
	find "$root" -exec env TZ=UTC touch -h -t "$stamp" {} +
	(cd "$root" && find . -mindepth 1 | sed 's#^\./##' | LC_ALL=C sort) >"$list"

	if tar --version 2>/dev/null | grep -q 'GNU tar'; then
		(cd "$root" && tar --owner=0 --group=0 --numeric-owner --no-recursion -T "$list" -cf "$out")
	else
		# bsdtar (macOS): skip extended attributes and AppleDouble files.
		(cd "$root" && COPYFILE_DISABLE=1 tar --uid 0 --gid 0 --uname '' --gname '' \
			--no-xattrs --no-mac-metadata --no-recursion -T "$list" -cf "$out")
	fi
}

cmd_platform() {
	[ $# -ge 5 ] || usage
	local dist=$1 os=$2 arch=$3 repo=$4 digest_file=$5
	shift 5

	[ -d "$dist" ] || { echo "error: dist directory $dist does not exist" >&2; exit 1; }
	dist=$(cd "$dist" && pwd)
	mkdir -p "$(dirname "$digest_file")"
	digest_file=$(cd "$(dirname "$digest_file")" && pwd)/$(basename "$digest_file")

	local work
	work=$(mktemp -d)
	# shellcheck disable=SC2064 # Expand now: work is local to this function.
	trap "rm -rf '$work'" EXIT

	make_layer "$dist" "$work/layer.tar" "$work"
	local diff_id
	diff_id="sha256:$(sha256 "$work/layer.tar")"
	gzip -n -c "$work/layer.tar" >"$work/layer.tar.gz"

	# Image config: the platform comes from os/architecture, which is what
	# `oras manifest index create` reads to fill in the index platforms.
	cat >"$work/config.json" <<EOF
{"architecture":"$arch","os":"$os","config":{"Env":["PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"],"WorkingDir":"/"},"rootfs":{"type":"layers","diff_ids":["$diff_id"]}}
EOF

	echo "Pushing $os/$arch image from $dist to $repo" >&2
	# --image-spec v1.0 produces a plain image manifest (no artifactType), like docker does.
	(cd "$work" && "${ORAS_CMD[@]}" push ${PLAIN_HTTP[@]+"${PLAIN_HTTP[@]}"} \
		--image-spec v1.0 \
		--disable-path-validation \
		--format go-template='{{.digest}}' \
		--config config.json:application/vnd.oci.image.config.v1+json \
		"$@" \
		"$repo" \
		layer.tar.gz:application/vnd.oci.image.layer.v1.tar+gzip) >"$work/digest"

	local digest
	digest=$(tr -d '[:space:]' <"$work/digest")
	case "$digest" in
	sha256:*) ;;
	*) echo "error: unexpected digest from oras push: $digest" >&2; exit 1 ;;
	esac
	echo "$digest" >"$digest_file"
	echo "Pushed $repo@$digest ($os/$arch)" >&2
}

cmd_index() {
	[ $# -ge 3 ] || usage
	local repo=$1 tags=$2
	shift 2

	local manifests=()
	while [ $# -gt 0 ] && [ "${1#-}" = "$1" ]; do
		[ -f "$1" ] || { echo "error: digest file $1 does not exist" >&2; exit 1; }
		manifests+=("$repo@$(tr -d '[:space:]' <"$1")")
		shift
	done
	[ ${#manifests[@]} -gt 0 ] || { echo "error: no digest files given" >&2; exit 1; }

	echo "Creating index $repo:$tags from ${manifests[*]}" >&2
	"${ORAS_CMD[@]}" manifest index create ${PLAIN_HTTP[@]+"${PLAIN_HTTP[@]}"} \
		"$@" \
		"$repo:$tags" \
		"${manifests[@]}"
}

[ $# -ge 1 ] || usage
command=$1
shift
case "$command" in
platform) cmd_platform "$@" ;;
index) cmd_index "$@" ;;
*) usage ;;
esac
