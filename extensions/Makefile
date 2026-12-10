# Copyright Built On Envoy
# SPDX-License-Identifier: Apache-2.0
# The full text of the Apache license is available in the LICENSE file at
# the root of the repo.

# This IMAGE_NONCE will be appended to the final image tag if set.
# It is intended to be used in CI environments to ensure that each image
# built gets a unique tag.
IMAGE_NONCE  ?=
OCI_REGISTRY ?= ghcr.io/tetratelabs

registry_output :=
ifeq ($(BOE_REGISTRY_INSECURE),true)
  registry_output := ",registry.insecure=true"
endif

# Default data home layout for boe
BOE_DATA_HOME ?= $(HOME)/.local/share/boe

EXTENSION_PATH ?=
# Try to automatically detect EXTENSION_PATH from PWD when it was not supplied.
ifeq ($(strip $(EXTENSION_PATH)),)
ifneq ($(PWD),)
	MAKEFILE_DIR := $(realpath $(dir $(firstword $(MAKEFILE_LIST))))
	CWD          := $(realpath $(PWD))
	ifneq ($(CWD),$(MAKEFILE_DIR)) # check that we are in a subdirectory and not the extension directory itself
	ifneq ($(filter $(MAKEFILE_DIR)/%,$(CWD)),)
	ifneq ($(wildcard $(CWD)/manifest.yaml),) # Check whether manifest.yaml exists by resolves to a file which yields the path or empty string
		EXTENSION_PATH := $(patsubst $(MAKEFILE_DIR)/%,%,$(CWD))
	endif
	endif
	endif
endif
endif

# Ensure the EXTENSION_PATH always be set
ifeq ($(strip $(EXTENSION_PATH)),)
  $(error "EXTENSION_PATH is not set. Please set it to the path of the extension.")
endif

ROOT       := $(shell git rev-parse --show-toplevel)
GO_TOOL    := go -C $(EXTENSION_PATH) tool -modfile=$(ROOT)/tools/go.mod
RUST_VERSION = $(shell $(GO_TOOL) yq -e -p toml -oy '.toolchain.channel' "$(ROOT)/rust-toolchain.toml")

# Labels for this lua extension image.
NAME             := $(shell $(GO_TOOL) yq '.name' manifest.yaml)
VERSION          := $(shell $(GO_TOOL) yq '.version' manifest.yaml)
TYPE             := $(shell $(GO_TOOL) yq '.type' manifest.yaml)
FILTER_TYPE      := $(shell $(GO_TOOL) yq '(.filterType // []) | join(",")' manifest.yaml)
DESCRIPTION      := $(shell $(GO_TOOL) yq '.description' manifest.yaml)
TIMESTAMP        := $(shell date -u +"%Y-%m-%dT%H:%M:%SZ")
COMMIT_SHA       := $(shell git rev-parse HEAD 2>/dev/null || echo "unknown")
AUTHOR           := $(shell $(GO_TOOL) yq '.author' manifest.yaml)
LICENSE          := Apache-2.0
HAS_GOLANG       := $(if $(strip $(shell find "$(EXTENSION_PATH)" -type f -name '*.go' -print -quit 2>/dev/null)),true,false)
HAS_RUST         := $(if $(strip $(shell find "$(EXTENSION_PATH)" -type f -name '*.rs' -print -quit 2>/dev/null)),true,false)

HUB        := $(or $(BOE_REGISTRY),$(OCI_REGISTRY)/built-on-envoy)
IMAGE_REPO := $(HUB)/extension-$(NAME)
IMAGE      := $(IMAGE_REPO):$(VERSION)$(IMAGE_NONCE)
SOURCE     := https://$(subst ghcr.io,github.com,$(HUB))

# If the version of the image is a development one (ends with '-dev'), we will
# add an additional 'dev' tag (without the version number) to make it easier to reference the
# last development version.
# We still keep the versioned development tag because the `boe run` command relies on those when
# using the `--dev` flag.
# Strip the trailing ':<version>' tag from IMAGE (not every colon, so registry host:port is kept).
DEV_LATEST := $(patsubst %:$(VERSION)$(IMAGE_NONCE),%,$(IMAGE)):dev
DEV_TAG    := $(if $(filter %-dev,$(VERSION)),--tag $(DEV_LATEST))

# Base OCI image annotations (shared by all image types)
BASE_OCI_ANNOTATIONS := \
	--annotation "org.opencontainers.image.source=$(SOURCE)" \
	--annotation "org.opencontainers.image.licenses=$(LICENSE)" \
	--annotation "org.opencontainers.image.title=$(NAME)" \
	--annotation "org.opencontainers.image.version=$(VERSION)" \
	--annotation "org.opencontainers.image.description=$(DESCRIPTION)" \
	--annotation "org.opencontainers.image.created=$(TIMESTAMP)" \
	--annotation "org.opencontainers.image.revision=$(COMMIT_SHA)" \
	--annotation "org.opencontainers.image.authors=$(AUTHOR)" \
	--annotation "io.tetratelabs.built-on-envoy.extension.type=$(TYPE)" \
	--annotation "io.tetratelabs.built-on-envoy.extension.filter_type=$(FILTER_TYPE)" \
	--annotation "io.tetratelabs.built-on-envoy.extension.version=$(VERSION)"

# Artifact type annotations
BINARY_ARTIFACT := --annotation "io.tetratelabs.built-on-envoy.extension.artifact=binary"
SOURCE_ARTIFACT := --annotation "io.tetratelabs.built-on-envoy.extension.artifact=source"

include $(ROOT)/extensions/oci.mk

# Multi-platform OCI annotations (with index,manifest prefix, for binary artifacts)
comma := ,
MULTI_OCI_ANNOTATIONS := \
	$(subst --annotation ",--annotation "index$(comma)manifest:,$(BASE_OCI_ANNOTATIONS)) \
	$(subst --annotation ",--annotation "index$(comma)manifest:,$(BINARY_ARTIFACT))


.PHONY: build-extproc
build-extproc:
	@CGO_ENABLED=0 go -C $(EXTENSION_PATH) build -a -ldflags="-s -w" -o ./out/ext_proc-server .

# TODO(wbpcode): support to detect the language of the extension and build it accordingly.
# For now, we only support Go extensions.
.PHONY: build-wasm
build-wasm:
	@GOOS=wasip1 GOARCH=wasm CGO_ENABLED=0 go -C $(EXTENSION_PATH) build -buildmode=c-shared -o ./out/plugin.wasm .

.PHONY: check
check: format lint test-coverage
	# In addition to checking the extension code also generate the datasource files for the portal
	# to ensure that the manifest.yaml is filled in "correctly".
	$(MAKE) -C ../cli check

FORMAT_TARGETS := $(strip \
	$(if $(filter true,$(HAS_GOLANG)),format-go) \
	$(if $(filter true,$(HAS_RUST)),format-rust))
LINT_TARGETS := $(strip \
	$(if $(filter true,$(HAS_GOLANG)),lint-go) \
	$(if $(filter true,$(HAS_RUST)),lint-rust))
TEST_TARGETS := $(strip \
	$(if $(filter true,$(HAS_GOLANG)),test-go) \
	$(if $(filter true,$(HAS_RUST)),test-rust))
TEST_COVERAGE_TARGETS := $(strip \
	$(if $(filter true,$(HAS_GOLANG)),test-go-coverage) \
	$(if $(filter true,$(HAS_RUST)),test-rust-coverage))

.PHONY: format
format: $(FORMAT_TARGETS)
ifeq ($(FORMAT_TARGETS),)
	@echo "Unable to detect Go or Rust sources under $(EXTENSION_PATH). Use 'make format-go' or 'make format-rust' explicitly."
	@exit 1
endif

.PHONY: lint
lint: $(LINT_TARGETS)
ifeq ($(LINT_TARGETS),)
	@echo "Unable to detect Go or Rust sources under $(EXTENSION_PATH). Use 'make lint-go' or 'make lint-rust' explicitly."
	@exit 1
endif

.PHONY: test
test: $(TEST_TARGETS)
ifeq ($(TEST_TARGETS),)
	@echo "Unable to detect Go or Rust sources under $(EXTENSION_PATH). Use 'make test-go' or 'make test-rust' explicitly."
	@exit 1
endif

.PHONY: test-coverage
test-coverage: $(TEST_COVERAGE_TARGETS)
ifeq ($(TEST_COVERAGE_TARGETS),)
	@echo "Unable to detect Go or Rust sources under $(EXTENSION_PATH). Use 'make test-go-coverage' or 'make test-rust-coverage' explicitly."
	@exit 1
endif

.PHONY: format-go
format-go:
	@echo "format => ./$(EXTENSION_PATH)/..."
	@$(GO_TOOL) golangci-lint fmt
	@echo "licenses => ./$(EXTENSION_PATH)/**"
	@$(GO_TOOL) license-eye -c $(ROOT)/.licenserc.yaml header fix

.PHONY: lint-go
lint-go:
	@$(MAKE) -C "$(ROOT)/tools/deadcode-lint-plugin" build
	@echo "golangci-lint => ./$(EXTENSION_PATH)/..."
	@$(GO_TOOL) golangci-lint run

GO_TEST_ARGS ?=
.PHONY: test-go
test-go:
	@go test -C $(EXTENSION_PATH) $(GO_TEST_ARGS) ./...

.PHONY: test-go-coverage
test-go-coverage:
	@mkdir -p ./$(EXTENSION_PATH)/out
	@$(MAKE) test-go EXTENSION_PATH="$(EXTENSION_PATH)" GO_TEST_ARGS="-coverprofile=./out/go-test-coverage.out \
		-covermode=atomic \
		-coverpkg=github.com/tetratelabs/built-on-envoy/extensions/$(EXTENSION_PATH)/... \
		-count=1 \
		$(GO_TEST_ARGS)"
# TODO: Increase these thresholds as we add more tests.
	@$(GO_TOOL) go-test-coverage \
		--config ../.testcoverage.yml \
		--profile ./out/go-test-coverage.out

.PHONY: format-rust
format-rust:
	@cd "$(EXTENSION_PATH)" && cargo fmt --check

.PHONY: lint-rust
lint-rust:
	@cd "$(EXTENSION_PATH)" && cargo clippy --locked -- -D warnings

.PHONY: build-rust
build-rust:
	@cd "$(EXTENSION_PATH)" && cargo build --release --locked

.PHONY: test-rust
test-rust:
	@cd "$(EXTENSION_PATH)" && cargo test --locked

.PHONY: test-rust-coverage
test-rust-coverage:
	@cd "$(EXTENSION_PATH)" || exit $$?; \
		cargo llvm-cov --locked --lcov --output-path lcov.info --fail-under-lines 80; \
		status=$$?; \
		cargo llvm-cov report --summary-only; \
		exit $$status

BUILDER_NAME := boe-builder
.PHONY: create_builder
create_builder:
	@docker buildx inspect $(BUILDER_NAME) || \
		docker buildx create --name $(BUILDER_NAME) \
			--driver docker-container --driver-opt network=host \
			--buildkitd-flags '--allow-insecure-entitlement network.host' --use

.PHONY: push_lua
push_lua: create_builder
	@echo "Building and pushing Lua extension image: $(IMAGE)"
	@docker buildx build \
		--builder $(BUILDER_NAME) \
		--output type=registry,oci-mediatypes=true$(registry_output) \
		--provenance=false \
		$(BASE_OCI_ANNOTATIONS) \
		$(SOURCE_ARTIFACT) \
		--tag $(IMAGE) $(DEV_TAG) \
		--file Dockerfile.code ./$(EXTENSION_PATH)

PLATFORMS ?= linux/arm64,linux/amd64
# index,manifest: annotations are only valid for multi-platform (OCI index) exports.
ifneq (,$(findstring $(comma),$(PLATFORMS)))
  PUSH_ANNOTATIONS := $(MULTI_OCI_ANNOTATIONS)
else
  PUSH_ANNOTATIONS := $(BASE_OCI_ANNOTATIONS) $(BINARY_ARTIFACT)
endif

# Native build of a Rust dynamic module for the host platform, with the exact file layout of the
# published image. See oci.mk for the dist/push_platform/push_index flow.
RUST_LIB_NAME := $(subst -,_,$(NAME))
RUST_DIST_OUT := $(DIST_DIR)/extension-$(NAME)
.PHONY: dist_rust
dist_rust:
	@test -n "$(RUST_VERSION)"
	@echo "Building Rust extension $(NAME) for $(DIST_OS)/$(DIST_ARCH) into $(RUST_DIST_OUT)..."
	rm -rf "$(RUST_DIST_OUT)" $(call digest_file,extension-$(NAME))
# Linux builds inside Dockerfile.rust rather than with the host toolchain: the library links
# against the glibc of the build machine, so building on the (recent) CI runner would raise the
# glibc it needs to load. The Debian bookworm based image keeps the published glibc baseline, and
# the Dockerfile also bundles libgcc_s for distroless Envoy images. Docker cannot produce Mach-O
# binaries, so darwin builds natively; MACOSX_DEPLOYMENT_TARGET (oci.mk) sets its minimum macOS.
ifeq ($(DIST_OS),linux)
	docker buildx build --platform=linux/$(DIST_ARCH) \
		--output type=local,dest="$(RUST_DIST_OUT)" \
		--provenance=false \
		$(DIST_BUILDX_FLAGS) \
		--build-arg RUST_VERSION="$(RUST_VERSION)" \
		--build-arg EXTENSION_PATH="$(EXTENSION_PATH)" \
		--file "$(ROOT)/extensions/Dockerfile.rust" "$(ROOT)"
else
	mkdir -p "$(RUST_DIST_OUT)"
# The linker records the build path as the library's own install name; set it to the file name, as
# Go does for composer, so the binary doesn't depend on the machine it was built on. `cargo rustc`
# passes the flag to the final library only, so dependencies are built as with `cargo build`.
# Panic messages embed the source paths of the dependencies and the standard library, which live
# under the cargo home and the toolchain of the build machine; remap them to fixed paths. They are
# set per target with --config rather than RUSTFLAGS, since RUSTFLAGS would replace the extension's
# own .cargo/config.toml rustflags instead of adding to them (as Dockerfile.rust does for Linux).
	cd "$(EXTENSION_PATH)" && cargo rustc --release --locked --lib --target-dir ./target \
		--config "target.$$(rustc -vV | sed -n 's/^host: //p').rustflags=[\"--remap-path-prefix=$${CARGO_HOME:-$$HOME/.cargo}=/cargo\", \"--remap-path-prefix=$$(rustc --print sysroot)=/rustc\"]" \
		-- -C link-arg=-Wl,-install_name,lib$(NAME).so
	cp "$(EXTENSION_PATH)/target/release/lib$(RUST_LIB_NAME).dylib" "$(RUST_DIST_OUT)/lib$(NAME).so"
	@$(call check_darwin_libs,$(RUST_DIST_OUT)/lib$(NAME).so)
	cp "$(EXTENSION_PATH)/manifest.yaml" "$(RUST_DIST_OUT)/"
	if [ -f "$(EXTENSION_PATH)/config.schema.json" ]; then cp "$(EXTENSION_PATH)/config.schema.json" "$(RUST_DIST_OUT)/"; fi
	$(call collect_metadata,$(EXTENSION_PATH),$(RUST_DIST_OUT)/metadatas)
endif

RUST_PUSH_ANNOTATIONS := $(BASE_OCI_ANNOTATIONS) $(BINARY_ARTIFACT)

.PHONY: push_platform_rust
push_platform_rust:
	$(OCI_PUSH) platform "$(RUST_DIST_OUT)" $(DIST_OS) $(DIST_ARCH) $(IMAGE_REPO) $(call digest_file,extension-$(NAME)) \
		$(RUST_PUSH_ANNOTATIONS)

.PHONY: push_index_rust
push_index_rust:
	$(OCI_PUSH) index $(IMAGE_REPO) $(INDEX_TAGS) $(call index_digests,extension-$(NAME)) \
		$(RUST_PUSH_ANNOTATIONS)

.PHONY: push_extproc
push_extproc: create_builder
	@echo "Building and pushing ExtProc extension image for multiple architectures: $(IMAGE)"
	@GO_VERSION=$$(sed -ne 's/^go //gp' $(EXTENSION_PATH)/go.mod); \
	docker buildx build \
		--builder $(BUILDER_NAME) \
		--platform=$(PLATFORMS) \
		--output type=registry,oci-mediatypes=true$(registry_output) \
		--provenance=false \
		--build-arg GO_VERSION="$$GO_VERSION" \
		$(PUSH_ANNOTATIONS) \
		--tag $(IMAGE) $(DEV_TAG) \
		--file Dockerfile.extproc ./$(EXTENSION_PATH)

.PHONY: push_wasm
push_wasm: create_builder
	@echo "Building and pushing Wasm extension image (architecture-independent): $(IMAGE)"
# Wasm modules are architecture-independent, so we push a single manifest (no multi-arch index)
# that any platform can pull. The builder cross-compiles to wasip1/wasm regardless of host arch.
	@GO_VERSION=$$(sed -ne 's/^go //gp' $(EXTENSION_PATH)/go.mod); \
	docker buildx build \
		--builder $(BUILDER_NAME) \
		--output type=registry,oci-mediatypes=true$(registry_output) \
		--provenance=false \
		--build-arg GO_VERSION="$$GO_VERSION" \
		$(BASE_OCI_ANNOTATIONS) \
		$(BINARY_ARTIFACT) \
		--tag $(IMAGE) $(DEV_TAG) \
		--file Dockerfile.wasm ./$(EXTENSION_PATH)

CODE_IMAGE := $(HUB)/extension-src-$(NAME):$(VERSION)$(IMAGE_NONCE)
.PHONY: push_code
push_code: create_builder
	@echo "Building and pushing extension image (source code only): $(CODE_IMAGE)"
# Make sure we don't include git-ignored build artifacts in the source images
	@rm -rf ./${EXTENSION_PATH}/target
	@rm -rf ./${EXTENSION_PATH}/out
	@docker buildx build \
		--builder $(BUILDER_NAME) \
		--output type=registry,oci-mediatypes=true$(registry_output) \
		--provenance=false \
		$(BASE_OCI_ANNOTATIONS) \
		$(SOURCE_ARTIFACT) \
		--tag $(CODE_IMAGE) \
		--file Dockerfile.code ./$(EXTENSION_PATH)
