# Copyright Built On Envoy
# SPDX-License-Identifier: Apache-2.0
# The full text of the Apache license is available in the LICENSE file at
# the root of the repo.

# Composer build and lint commands share the tag settings in Makefile.common.
ROOT       := $(shell git rev-parse --show-toplevel)
GO_VERSION := $(shell sed -ne 's/^go //gp' $(ROOT)/extensions/composer/go.mod)
GO_TOOL    := go tool -modfile="$(ROOT)/tools/go.mod"
FFI_LINTER_DIR := $(ROOT)/tools/deadcode-lint-plugin

GO_TEST_ARGS ?=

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

# Labels for this plugin image.
ORIGIN_NAME      := $(shell $(GO_TOOL) yq '.name' manifest.yaml)
# NAME is the published identity of the built artifact: the OCI image title, the shared library
# name (lib$(NAME).so), the image repository and the local cache directory. It is the origin name
# (composer) for the full build, and is overridden to composer-lite in the COMPOSER_LITE block
# below so that composer-lite is an independent artifact.
NAME             := $(ORIGIN_NAME)
VERSION          := $(shell $(GO_TOOL) yq '.version' manifest.yaml)
DESCRIPTION      := $(shell $(GO_TOOL) yq '.description' manifest.yaml)
TIMESTAMP        := $(shell date -u +"%Y-%m-%dT%H:%M:%SZ")
COMMIT_SHA       := $(shell git rev-parse HEAD 2>/dev/null || echo "unknown")
AUTHOR           := $(shell $(GO_TOOL) yq '.author' manifest.yaml)
COMPOSER_VERSION := $(VERSION)
LICENSE          := Apache-2.0

HUB        := $(or $(BOE_REGISTRY),$(OCI_REGISTRY)/built-on-envoy)
SOURCE     := https://$(subst ghcr.io,github.com,$(HUB))

comma := ,

# Shared variables used by both this Makefile and the main Makefile.
include Makefile.common
include $(ROOT)/extensions/oci.mk
LINT_BUILD_TAGS := $(BUILD_TAGS)
# Option to build lite version of the loader. Overriding NAME to composer-lite makes the image
# repository, OCI title, library name and cache directory all follow automatically.
ifeq ($(strip $(COMPOSER_LITE)),true)
	NAME := $(ORIGIN_NAME)-lite
	DESCRIPTION := Go plugin loader.
	BUILD_TAGS := $(if $(BUILD_TAGS),$(BUILD_TAGS)$(comma))lite
endif
COMPOSER_BUILD_TAG := $(if $(BUILD_TAGS),-tags $(BUILD_TAGS))

# Defined after the COMPOSER_LITE block so they pick up the final NAME (composer or composer-lite).
IMAGE_REPO := $(HUB)/$(NAME)
IMAGE      := $(IMAGE_REPO):$(VERSION)$(IMAGE_NONCE)

OS := linux
ARCH := $(shell uname -m)
ifeq ($(ARCH),x86_64)
  ARCH := amd64
else ifeq ($(ARCH),aarch64)
  ARCH := arm64
endif

# Use the host OS for normal local builds; targets may override this when the
# output must run somewhere else.
host_uname_s := $(shell uname -s)
host_os := $(if $(findstring Linux,$(host_uname_s)),linux,\
           $(if $(findstring Darwin,$(host_uname_s)),darwin,\
           $(host_uname_s)))
force_target_os ?= $(host_os)

# Some IDEs like Goland place `.go` files in the `.idea` directory when using code templates. Using a
# git command to find the files ensures that only relevant files are formatted and that git-ignored
# files do not get in the way
GO_FILES=$(wildcard $(shell git ls-files --cached --others --exclude-standard -- '*.go'))
.PHONY: format
format:
	@echo "format => *.go"
	@$(GO_TOOL) golangci-lint fmt $(GO_FILES)
	@echo "licenses => **"
	@$(GO_TOOL) license-eye -c $(ROOT)/.licenserc.yaml header fix

.PHONY: lint
lint: check-validation-buildtags
	@$(MAKE) -C "$(FFI_LINTER_DIR)" check
	@echo "golangci-lint => ./..."
	@go_flags="$$(go env GOFLAGS)" || exit $$?; \
		GOFLAGS="$${go_flags:+$$go_flags }-tags=$(LINT_BUILD_TAGS)" \
		$(GO_TOOL) golangci-lint run --enable=ffideadcode --build-tags="$(LINT_BUILD_TAGS)" ./...

.PHONY: test
test: test-validation-buildtags
	@echo "Running tests..."
	@go test $(COMPOSER_BUILD_TAG) $(GO_TEST_ARGS) ./...

.PHONY: test-coverage
test-coverage:
	@mkdir -p ./out
	@$(MAKE) test GO_TEST_ARGS="-coverprofile=./out/go-test-coverage.out \
		-covermode=atomic \
		-coverpkg=github.com/tetratelabs/built-on-envoy/extensions/composer/... \
		-count=1 \
		$(GO_TEST_ARGS)"
	@$(GO_TOOL) go-test-coverage --config=.testcoverage.yml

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
	--annotation "io.tetratelabs.built-on-envoy.extension.type=composer" \
	--annotation "io.tetratelabs.built-on-envoy.extension.composer_version=$(COMPOSER_VERSION)"

# Artifact type annotations
BINARY_ARTIFACT  := --annotation "io.tetratelabs.built-on-envoy.extension.artifact=binary"
SOURCE_ARTIFACT  := --annotation "io.tetratelabs.built-on-envoy.extension.artifact=source"
CSHARED_ARTIFACT := --annotation "io.tetratelabs.built-on-envoy.extension.cshared=true"

# Annotations of the published binary artifact, set on each platform manifest and on the index.
PUSH_ANNOTATIONS := $(BASE_OCI_ANNOTATIONS) $(BINARY_ARTIFACT) $(CSHARED_ARTIFACT)

BUILDER_NAME := boe-builder
.PHONY: create_builder
create_builder:
	@docker buildx inspect $(BUILDER_NAME) || \
		docker buildx create --name $(BUILDER_NAME) \
			--driver docker-container --driver-opt network=host \
			--buildkitd-flags '--allow-insecure-entitlement network.host' --use

# Cross-build through Docker only when a target overrides force_target_os.
build_cmd_native = CGO_ENABLED=1 go build -trimpath -buildmode=c-shared $(COMPOSER_BUILD_TAG) -o lib$(NAME).so ./main
build_cmd_cross  = docker buildx build --platform=$(force_target_os)/$(ARCH) --output type=local,dest=. --build-arg GO_VERSION="$(GO_VERSION)" --build-arg BUILD_TAG="$(COMPOSER_BUILD_TAG)" --build-arg LIB_NAME="lib$(NAME).so" -f ./Dockerfile .

.PHONY: build
build:
	$(if $(filter $(force_target_os),$(host_os)),$(build_cmd_native),$(build_cmd_cross))

.PHONY: install
install: build
	@echo "Installing $(NAME)..."
	mkdir -p $(BOE_DATA_HOME)/extensions/dym/$(NAME)/$(VERSION); \
	mv lib$(NAME).so $(BOE_DATA_HOME)/extensions/dym/$(NAME)/$(VERSION)/lib$(NAME).so;
	cp manifest.yaml $(BOE_DATA_HOME)/extensions/dym/$(NAME)/$(VERSION)/manifest.yaml;
	if [ -f config.schema.json ]; then cp config.schema.json $(BOE_DATA_HOME)/extensions/dym/$(NAME)/$(VERSION)/config.schema.json; fi;
	$(call collect_metadata,.,$(BOE_DATA_HOME)/extensions/dym/$(NAME)/$(VERSION)/metadatas)
	@echo "Installed to $(BOE_DATA_HOME)/extensions/dym/$(NAME)"

# For single local platform build, we will add the OS and ARCH to the image tag to avoid confusion.
# And we will not push it to the registry by default.
.PHONY: build_image
build_image:
	docker buildx build \
		--output type=docker,oci-mediatypes=true \
		--provenance=false \
		$(BASE_OCI_ANNOTATIONS) \
		$(CSHARED_ARTIFACT) \
		$(BINARY_ARTIFACT) \
		--build-arg BUILD_TAG="$(COMPOSER_BUILD_TAG)" \
		--build-arg LIB_NAME="lib$(NAME).so" \
		--build-arg GO_VERSION="$(GO_VERSION)" \
		-t $(IMAGE)-$(OS)-$(ARCH) \
		-f ./Dockerfile .

# Native build for the host platform, with the exact file layout of the published image.
# See extensions/oci.mk for the dist/push_platform/push_index flow.
DIST_OUT := $(DIST_DIR)/$(NAME)
.PHONY: dist
dist:  ## Build the library for the host platform into $(DIST_OUT)
	@echo "Building $(NAME) for $(DIST_OS)/$(DIST_ARCH) into $(DIST_OUT)..."
	rm -rf "$(DIST_OUT)" $(call digest_file,$(NAME))
# Linux builds inside the Dockerfile rather than with the host toolchain: cgo links against the
# glibc of the build machine, so building on the (recent) CI runner would raise the glibc the
# library needs to load. The Debian bookworm based image keeps the published glibc baseline, and
# the Dockerfile stays the single definition of the Linux artifact. Docker cannot produce Mach-O
# binaries, so darwin builds natively; MACOSX_DEPLOYMENT_TARGET (oci.mk) sets its minimum macOS.
ifeq ($(DIST_OS),linux)
	docker buildx build --platform=linux/$(DIST_ARCH) \
		--output type=local,dest="$(DIST_OUT)" \
		--provenance=false \
		$(DIST_BUILDX_FLAGS) \
		--build-arg BUILD_TAG="$(COMPOSER_BUILD_TAG)" \
		--build-arg LIB_NAME="lib$(NAME).so" \
		--build-arg GO_VERSION="$(GO_VERSION)" \
		-f ./Dockerfile .
else
	mkdir -p "$(DIST_OUT)"
	$(DARWIN_CGO_ENV) CGO_ENABLED=1 go build -trimpath -buildmode=c-shared $(COMPOSER_BUILD_TAG) -o "$(DIST_OUT)/lib$(NAME).so" ./main
	rm -f "$(DIST_OUT)/lib$(NAME).h"
	@$(call check_darwin_libs,$(DIST_OUT)/lib$(NAME).so)
	cp manifest.yaml "$(DIST_OUT)/"
	if [ -f config.schema.json ]; then cp config.schema.json "$(DIST_OUT)/"; fi
	$(call collect_metadata,.,$(DIST_OUT)/metadatas)
endif

.PHONY: push_platform
push_platform:  ## Push the output of dist as a single-platform image, by digest
	$(OCI_PUSH) platform "$(DIST_OUT)" $(DIST_OS) $(DIST_ARCH) $(IMAGE_REPO) $(call digest_file,$(NAME)) \
		$(PUSH_ANNOTATIONS)

.PHONY: push_index
push_index:  ## Merge the pushed platform images into the tagged multi-platform index
	$(OCI_PUSH) index $(IMAGE_REPO) $(INDEX_TAGS) $(call index_digests,$(NAME)) \
		$(PUSH_ANNOTATIONS)

# Package source code into an image and push it to the registry.
CODE_IMAGE := $(HUB)/$(NAME)-src:$(VERSION)$(IMAGE_NONCE)
.PHONY: push_code
push_code: create_builder  ## Build and push source code image
	@echo "Building and pushing source code image..."
	docker buildx build \
		--builder $(BUILDER_NAME) \
		--output type=registry,oci-mediatypes=true$(registry_output) \
		--provenance=false \
		$(BASE_OCI_ANNOTATIONS) \
		$(SOURCE_ARTIFACT) \
		--tag $(CODE_IMAGE) \
		-f ./Dockerfile.code .

# The goplugin-loader is the built-in loader that hosts standalone Go plugins. It is always
# compiled into composer/composer-lite and, being the loader itself, can never be built as an
# independent Go plugin, so it is excluded from the standalone plugin build/install/release targets.
# Its manifest.yaml exists only for catalog/metadata purposes.
BUILTIN_PLUGIN_DIRS := goplugin-loader

# Find all sub-directories containing a manifest.yaml file and get their names.
# Ignore current directory and the always-built-in loader.
PLUGIN_DIRS := $(shell find . -mindepth 2 -maxdepth 2 -type f -name 'manifest.yaml' -exec dirname {} \; | sort)
PLUGIN_CLEAN_DIRS := $(filter-out $(BUILTIN_PLUGIN_DIRS),$(notdir $(PLUGIN_DIRS)))

.PHONY: dist_plugins push_platform_plugins push_index_plugins
dist_plugins: ## Build all plugins for the host platform
	@for dir in $(PLUGIN_CLEAN_DIRS); do \
		$(MAKE) -f Makefile.plugin dist EXTENSION_PATH=$$dir || exit $$?; \
	done

push_platform_plugins: ## Push the dist output of all plugins as single-platform images
	@for dir in $(PLUGIN_CLEAN_DIRS); do \
		$(MAKE) -f Makefile.plugin push_platform EXTENSION_PATH=$$dir || exit $$?; \
	done

push_index_plugins: ## Merge the pushed platform images of all plugins into their multi-platform indexes
	@for dir in $(PLUGIN_CLEAN_DIRS); do \
		$(MAKE) -f Makefile.plugin push_index EXTENSION_PATH=$$dir || exit $$?; \
	done

build_plugins: ## Build all plugins locally
	@for dir in $(PLUGIN_CLEAN_DIRS); do \
		$(MAKE) -f Makefile.plugin build EXTENSION_PATH=$$dir; \
	done

install_plugins: ## Install all plugins locally
	@for dir in $(PLUGIN_CLEAN_DIRS); do \
		$(MAKE) -f Makefile.plugin install EXTENSION_PATH=$$dir; \
	done

# Generate and verify standalone validation build constraints.
.PHONY: generate-validation-buildtags check-validation-buildtags test-validation-buildtags
generate-validation-buildtags:
	go generate ./waf/coraza

check-validation-buildtags:
	cd waf/coraza && go run ./internal/genbuildtags -check

# The normal test target exercises the correctly tagged build.
# Exercise missing tags separately without running unrelated runtime tests.
test-validation-buildtags:
	@set -e; \
	required=$$($(MAKE) -s --no-print-directory -f waf/coraza/internal/genbuildtags/Makefile print-build-tags); \
	test -n "$$required"; \
	GOFLAGS="" BOE_VALIDATION_TEST_MODE=missing go test -count=1 ./waf -run '^TestValidationBuildTags$$' -v; \
	tags=$$(printf '%s\n' "$$required" | tr ',' ' '); \
	for omitted in $$tags; do \
		remaining=""; \
		for tag in $$tags; do \
			if [ "$$tag" != "$$omitted" ]; then remaining="$${remaining:+$$remaining,}$$tag"; fi; \
		done; \
		echo "Testing without $$omitted"; \
		GOFLAGS="" BOE_VALIDATION_TEST_MODE=missing go test -count=1 -tags "$$remaining" ./waf -run '^TestValidationBuildTags$$' -v; \
	done
