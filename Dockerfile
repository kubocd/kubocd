#    Copyright 2025 Kubotal
#
#    Licensed under the Apache License, Version 2.0 (the "License");
#    you may not use this file except in compliance with the License.
#    You may obtain a copy of the License at
#
#    http://www.apache.org/licenses/LICENSE-2.0
#
#    Unless required by applicable law or agreed to in writing, software
#    distributed under the License is distributed on an "AS IS" BASIS,
#    WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
#    See the License for the specific language governing permissions and
#    limitations under the License.

# Build the controller and webhook server binaries (the kubocd CLI is excluded).
# Pin the builder to the *build* platform so the toolchain runs natively and Go
# cross-compiles via GOARCH below (fast). Without this, buildx runs the builder
# under QEMU emulation for the non-native arch, which is much slower.
FROM --platform=$BUILDPLATFORM docker.io/golang:1.27.5@sha256:69a66737734b5ce5a8fd0d5f4a6f2cfa052d4c5771d9617947b0603680551deb AS builder
ARG TARGETOS
ARG TARGETARCH
ARG VERSION=dev
ARG BUILD_TS=

WORKDIR /workspace
# Copy the Go Modules manifests
COPY go.mod go.mod
COPY go.sum go.sum
# Cache dependencies before copying source so source edits do not invalidate module downloads.
RUN go mod download

# Copy server entrypoints and internal packages only (cmd/kubocd CLI is intentionally excluded).
COPY cmd/kubocd-controller/ cmd/kubocd-controller/
COPY cmd/kubocd-webhook/ cmd/kubocd-webhook/
COPY api/ api/
COPY internal/ internal/

# Compile minimal stripped static binaries with reproducible trimmed paths while preserving .go.buildinfo.
RUN CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} go build -trimpath \
    -ldflags "-s -w -X kubocd/internal/global.Version=${VERSION} -X kubocd/internal/global.BuildTs=${BUILD_TS}" \
    -o kubocd-controller ./cmd/kubocd-controller && \
  CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} go build -trimpath \
    -ldflags "-s -w -X kubocd/internal/global.Version=${VERSION} -X kubocd/internal/global.BuildTs=${BUILD_TS}" \
    -o kubocd-webhook ./cmd/kubocd-webhook

# Package both server binaries in a single minimal distroless image (Option B: preserves exec/kubocd repository).
FROM gcr.io/distroless/static:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5
WORKDIR /
COPY --from=builder /workspace/kubocd-controller /kubocd-controller
COPY --from=builder /workspace/kubocd-webhook /kubocd-webhook
USER 65532:65532

ENTRYPOINT ["/kubocd-controller"]
