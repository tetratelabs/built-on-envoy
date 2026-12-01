# Copyright Built On Envoy
# SPDX-License-Identifier: Apache-2.0
# The full text of the Apache license is available in the LICENSE file at
# the root of the repo.

# Shared settings to build and publish native extension artifacts (dynamic modules and Go plugins).
# Included by extensions/Makefile, extensions/composer/Makefile and extensions/composer/Makefile.plugin,
# which must define ROOT before including it.
#
# Every platform follows the same flow:
#   1. dist:          build natively for the host platform into $(DIST_DIR)/<name>, with the exact
#                     file layout of the published image.
#   2. push_platform: push that directory as a single-platform image (by digest) and write the digest
#                     to $(DIGEST_DIR)/<name>/<os>-<arch>.
#   3. push_index:    merge the digests in $(DIGEST_DIR)/<name> into the tagged multi-platform index.
# Only the dist step differs by OS. Linux builds inside the extension's Dockerfile: a native build
# on the CI runner would link against the runner's newer glibc and raise the glibc the published
# library requires, while the Debian bookworm based images keep a stable baseline (and Dockerfile.rust
# bundles libgcc_s for distroless Envoy images). Darwin builds with the native toolchain, since
# Docker cannot produce Mach-O binaries; MACOSX_DEPLOYMENT_TARGET pins its minimum macOS instead.

# Platform of the artifacts built by dist: always the host platform, since builds are native.
DIST_OS   := $(shell uname -s | tr '[:upper:]' '[:lower:]')
DIST_ARCH := $(shell uname -m | sed -e 's/^x86_64$$/amd64/' -e 's/^aarch64$$/arm64/')

DIST_DIR   ?= $(ROOT)/out/dist/$(DIST_OS)-$(DIST_ARCH)
DIGEST_DIR ?= $(ROOT)/out/digests

# Oldest macOS release the darwin artifacts support.
export MACOSX_DEPLOYMENT_TARGET ?= 13.0
# The Go toolchain objects target the build host's macOS, so linking for an older deployment
# target prints a harmless "built for newer 'macOS' version" warning per object. Silence them.
DARWIN_GO_LDFLAGS := -ldflags=-extldflags=-Wl,-w

# oras >= 1.3 is required (`oras manifest index create`); it is pinned in tools/go.mod.
# `go tool -n` builds it if needed and prints the binary path, since the script runs it from other
# directories. Recursively expanded so only the push targets resolve it.
OCI_PUSH = ORAS="$(shell go tool -n -modfile=$(ROOT)/tools/go.mod oras)" $(ROOT)/extensions/oci-push.sh

# Tags of the multi-platform index: the version, plus 'dev' for development versions.
# Expects IMAGE_REPO, VERSION and IMAGE_NONCE to be defined by the including Makefile.
INDEX_TAGS = $(VERSION)$(IMAGE_NONCE)$(if $(filter %-dev,$(VERSION)),$(comma)dev)

# Collects every sub-extension manifest.yaml and config.schema.json under a directory into another
# one, preserving the directory structure. Portable replacement for GNU `install -D`.
# Keep in sync with the equivalent RUN step in extensions/composer/Dockerfile and extensions/Dockerfile.rust.
#   $(call collect_metadata,<source dir>,<destination dir>)
collect_metadata = mkdir -p "$(abspath $(2))" && cd "$(1)" && \
	find . -mindepth 2 \( -path './out/*' -o -path './target/*' \) -prune -o \
		\( -name 'manifest.yaml' -o -name 'config.schema.json' \) \
		-exec sh -c 'mkdir -p "$$2/$$(dirname "$$1")" && cp "$$1" "$$2/$$1"' _ {} "$(abspath $(2))" \;
