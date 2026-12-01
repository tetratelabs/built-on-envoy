# Copyright Built On Envoy
# SPDX-License-Identifier: Apache-2.0
# The full text of the Apache license is available in the LICENSE file at
# the root of the repo.

ARG GO_VERSION

FROM golang:${GO_VERSION} AS builder

# Install necessary tools for cgo
RUN apt-get update
RUN apt-get install -y --no-install-recommends \
    ca-certificates wget git ssh netcat-openbsd gcc build-essential binutils binutils-gold

WORKDIR /workspace
COPY . .

RUN go mod download all
ARG BUILD_TAG=""
# Output library name: libcomposer.so for the full build, libcomposer-lite.so for the lite build.
ARG LIB_NAME=libcomposer.so
# Build go shared library
RUN CGO_ENABLED=1 go build -trimpath -buildmode=c-shared ${BUILD_TAG} -o ${LIB_NAME} ./main

# Collect all sub-extension manifest.yaml and config.schema.json files preserving their directory structure.
# Keep in sync with collect_metadata in extensions/oci.mk.
RUN mkdir -p /metadatas; find . -mindepth 2 \( -path './out/*' -o -path './target/*' \) -prune -o \( -name 'manifest.yaml' -o -name 'config.schema.json' \) \
    -exec sh -c 'mkdir -p "$2/$(dirname "$1")" && cp "$1" "$2/$1"' _ {} /metadatas \;

FROM scratch AS final

# Only the library: the cgo-generated header is not part of the artifact.
COPY --from=builder /workspace/libcomposer*.so /
COPY --from=builder /workspace/manifest.yaml /
COPY --from=builder /metadatas/ /metadatas/
# Use a wildcard to copy config.schema.json if it exists, since COPY will fail if the file does not exist and we want to
# allow for optional presence of this file.
COPY --from=builder /workspace/config.schema.json* /
