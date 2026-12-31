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


SHELL := /usr/bin/env bash

# Image and chart registry. Must be set via dev.env or from environment.
# Intentionally empty in this makefile, as we want user to set REGISTRY
# explicitly. Targets that need it depend on `check-registry`, which fails with
# a clear message when it is unset.
# Main official repository is quay.io/kubocd
REGISTRY ?= ""


# Per-developer overrides (git-ignored, optional).
# The leading '-' makes a missing file a silent no-op, so this never breaks.
# If you use the registry set with 'make dev-up', the same values are sourced
# by the hack/ scripts (see dev.env.example).
-include dev.env


# The product VERSIONS below are intentionally NOT overridable from dev.env or from environment.
# They are code-bound and git-controlled (see the ':=' assignment type).

APP_VERSION := v0.6.0
HELM_VERSION := v0.6.0

IMG_REPO := $(REGISTRY)/exec/kubocd

HELM_DOCKER_REPO := $(REGISTRY)/charts

# To authenticate for pushing in quay repo (img) (Use encrypted password):
# docker login quay.io

# To authenticate for pushing in quay repo (helm):
# helm registry login quay.io

# To authenticate for pushing in github repo:
# echo $GITHUB_TOKEN | docker login ghcr.io -u $USER_NAME --password-stdin


# Deterministic UTC timestamp from HEAD commit (falls back to current UTC clock outside git).
BUILD_TS ?= $(shell TZ=UTC git show -s --format=%cd --date=format-local:%Y%m%d.%H%M%S HEAD 2>/dev/null || date -u +%Y%m%d.%H%M%S)
LDFLAGS := -s -w -X kubocd/internal/global.Version=$(APP_VERSION) -X kubocd/internal/global.BuildTs=$(BUILD_TS)

# Get the currently used golang install path (in GOPATH/bin, unless GOBIN is set)
ifeq (,$(shell go env GOBIN))
GOBIN=$(shell go env GOPATH)/bin
else
GOBIN=$(shell go env GOBIN)
endif

# CONTAINER_TOOL defines the container tool to be used for building images.
# BUILDX auto-selects `docker buildx` (Linux CI / Docker Desktop) or standalone `docker-buildx` (Homebrew macOS).
CONTAINER_TOOL ?= docker
BUILDX ?= $(shell if $(CONTAINER_TOOL) buildx version >/dev/null 2>&1; then echo "$(CONTAINER_TOOL) buildx"; else echo "docker-buildx"; fi)

BUILDX_PROVENANCE ?= false

##@ General

.PHONY: help
help: ## Display this help.
	@awk 'BEGIN {FS = ":.*##"; printf "\nUsage:\n  make \033[36m<target>\033[0m\n"} /^[a-zA-Z_0-9-]+:.*?##/ { printf "  \033[36m%-20s\033[0m %s\n", $$1, $$2 } /^##@/ { printf "\n\033[1m%s\033[0m\n", substr($$0, 5) } ' $(MAKEFILE_LIST)


##@ Build

.PHONY: check-registry
check-registry: ## Fail with a clear message if REGISTRY is not set
	@if [ -z "$(strip $(REGISTRY))" ]; then \
		echo "ERROR: REGISTRY is not set."; \
		echo "Set it in dev.env, export it in your environment, or pass it on the command line, e.g.:"; \
		echo "    make $(or $(MAKECMDGOALS),<target>) REGISTRY=quay.io/my-organization"; \
		exit 1; \
	fi

.PHONY: display
display:  ## Display current config values
	@echo "---------"
	@echo "REGISTRY: $(REGISTRY)"
	@echo "APP_VERSION: $(APP_VERSION)"
	@echo "HELM_VERSION: $(HELM_VERSION)"
	@echo "BUILD_TS: $(BUILD_TS)"
	@echo "---------"


##@ Development

.PHONY: manifests
manifests: ## Generate WebhookConfiguration, ClusterRole and CustomResourceDefinition objects.
	$(CONTROLLER_GEN) rbac:roleName=manager-role crd webhook paths="./..." output:crd:artifacts:config=config/crd/bases

.PHONY: generate
generate: ## Generate code containing DeepCopy, DeepCopyInto, and DeepCopyObject method implementations.
	$(CONTROLLER_GEN) object:headerFile="hack/boilerplate.go.txt" paths="./..."

.PHONY: fmt
fmt: ## Run go fmt against code.
	go fmt ./...

.PHONY: vet
vet: ## Run go vet against code.
	go vet ./...

.PHONY: verify-tool-versions
verify-tool-versions: ## Verify that .tool-versions and go.mod are in sync (MAJOR.MINOR comparison).
	@ENVTEST_K8S_VERSION=$(ENVTEST_K8S_VERSION) bash hack/verify-tool-versions.sh

.PHONY: verify-envtest-version
verify-envtest-version: verify-tool-versions ## Verify active envtest assets match the expected Kubernetes version.
	@ENVTEST_K8S_VERSION=$(ENVTEST_K8S_VERSION) bash hack/verify-envtest-version.sh

.PHONY: check-tools
check-tools: ## Check if local tools match .tool-versions requirements.
	@bash hack/check-tools.sh

.PHONY: test
test: manifests generate fmt vet verify-envtest-version test-only ## Run tests (with codegen/fmt/vet prerequisites).

.PHONY: test-only
test-only: ## Run tests only without codegen/fmt/vet prerequisites (CI runs those as dedicated gates).
	@set -euo pipefail; \
	if [ -z "$${KUBEBUILDER_ASSETS:-}" ]; then \
		$(MAKE) setup-envtest; \
		assets="$$($(ENVTEST) use $(ENVTEST_K8S_VERSION) --bin-dir $(LOCALBIN) -p path)"; \
		[ -n "$$assets" ] || { echo "setup-envtest returned empty KUBEBUILDER_ASSETS" >&2; exit 1; }; \
		KUBEBUILDER_ASSETS="$$assets" go test ./... -coverprofile cover.out; \
	else \
		KUBEBUILDER_ASSETS="$$KUBEBUILDER_ASSETS" go test ./... -coverprofile cover.out; \
	fi

.PHONY: lint
lint: ## Run golangci-lint linter
	$(GOLANGCI_LINT) run

.PHONY: lint-fix
lint-fix: ## Run golangci-lint linter and perform fixes
	$(GOLANGCI_LINT) run --fix

.PHONY: lint-config
lint-config: ## Verify golangci-lint linter configuration
	$(GOLANGCI_LINT) config verify

.PHONY: vulncheck
vulncheck: ## Report the known vulnerabilities that the code calls (govulncheck)
	go run golang.org/x/vuln/cmd/govulncheck@$(GOVULNCHECK_VERSION) ./...

ifndef ignore-not-found
  ignore-not-found = false
endif

.PHONY: install
install: manifests ## Install CRDs into the K8s cluster specified in ~/.kube/config.
	@set -o pipefail; $(KUSTOMIZE) build config/crd | $(KUBECTL) apply -f -

.PHONY: uninstall
uninstall: manifests ## Uninstall CRDs from the K8s cluster specified in ~/.kube/config. Call with ignore-not-found=true to ignore resource not found errors during deletion.
	@set -o pipefail; $(KUSTOMIZE) build config/crd | $(KUBECTL) delete --ignore-not-found=$(ignore-not-found) -f -

HELM_REPO_ADV_ADDR ?= localhost:9090

.PHONY: run
run: manifests generate fmt vet ## Run a controller from your host.
	# Note: ENABLE_WEBHOOKS=false is required in local out-of-cluster mode because
	# the API server cannot reach webhooks hosted on the developer machine without tunnels.
	# We also pass default local values for MY_POD_NAMESPACE and helmRepoAdvAddr.
	export ENABLE_WEBHOOKS=false; export MY_POD_NAMESPACE=default; go run ./cmd/kubocd-controller --helmRepoAdvAddr=$(HELM_REPO_ADV_ADDR)

.PHONY: dev-up
dev-up: ## Bring up local Kind cluster with OCI registry and bootstrap Flux
	@bash ./hack/kind-with-registry.sh

.PHONY: dev-down
dev-down: ## Tear down local Kind cluster and OCI registry
	@kind delete cluster --name kubocd || true
	@docker rm -f -v kubocd-registry || true

##@ Build Binaries & Containers

.PHONY: build
build: display manifests generate fmt vet build-binaries ## Build all KuboCD binaries with codegen/vet prerequisites

.PHONY: build-binaries
build-binaries: build-kubocd build-controller build-webhook ## Compile kubocd CLI, kubocd-controller, and kubocd-webhook

.PHONY: build-kubocd
build-kubocd: ## Build kubocd CLI binary.
	CGO_ENABLED=0 go build -trimpath -ldflags '$(LDFLAGS)' -o bin/kubocd ./cmd/kubocd

.PHONY: build-controller
build-controller: ## Build kubocd-controller server binary.
	CGO_ENABLED=0 go build -trimpath -ldflags '$(LDFLAGS)' -o bin/kubocd-controller ./cmd/kubocd-controller

.PHONY: build-webhook
build-webhook: ## Build kubocd-webhook server binary.
	CGO_ENABLED=0 go build -trimpath -ldflags '$(LDFLAGS)' -o bin/kubocd-webhook ./cmd/kubocd-webhook


.PHONY: cli-release
cli-release: display  ## Upload a release of kubocd cli client (always uses pinned SYFT_IMAGE shim unless USE_HOST_SYFT=true)
	@set -eu; \
	shimdir=""; \
	if [ "$${USE_HOST_SYFT:-false}" != "true" ]; then \
		shimdir="$$(mktemp -d)"; \
		trap 'rm -rf "$$shimdir"' EXIT; \
		printf '#!/usr/bin/env bash\nexec %s run --rm --network=none --tmpfs /tmp:rw,mode=1777 --user "$$(id -u):$$(id -g)" -e HOME=/tmp -e SYFT_CHECK_FOR_APP_UPDATE=false -v "$$PWD:/work" -w /work %s "$$@"\n' "$(CONTAINER_TOOL)" "$(SYFT_IMAGE)" > "$$shimdir/syft"; \
		chmod +x "$$shimdir/syft"; \
		export PATH="$$shimdir:$$PATH"; \
	fi; \
	export APP_VERSION="$(APP_VERSION)"; export BUILD_TS="$(BUILD_TS)"; goreleaser release --clean

.PHONY: cli-build
cli-build: display ## Build locally a release of kubocd cli client
	export APP_VERSION=$(APP_VERSION); export BUILD_TS=$(BUILD_TS); goreleaser build --clean --skip validate


.PHONY: docker
docker: display docker-build docker-push  ## Build server docker image and push

.PHONY: docker-build
docker-build: check-registry ## Build docker image containing /kubocd-controller and /kubocd-webhook.
	$(BUILDX) build --load --build-arg VERSION=$(APP_VERSION) --build-arg BUILD_TS=$(BUILD_TS) -t $(IMG_REPO):$(APP_VERSION) .

.PHONY: docker-push
docker-push: check-registry ## Push docker image.
	$(CONTAINER_TOOL) push $(IMG_REPO):$(APP_VERSION)

# PLATFORMS defines the target platforms for multi-arch server image builds.
PLATFORMS ?= linux/arm64,linux/amd64
BUILDKIT_IMAGE ?= moby/buildkit:buildx-stable-1@sha256:806a47f64ca083ba5729962932a9a5221cce2caf09948e20e671161835091f0c
TRIVY_IMAGE ?= ghcr.io/aquasecurity/trivy:0.77.0@sha256:6c905f47039ccead7e05e9c452b9a880e02d5a410d7eb6b70fa71fd9f7f54a36
KUBESCAPE_IMAGE ?= quay.io/kubescape/kubescape-cli:v4.0.21@sha256:d10c4ead8317bba10834e42cbbb40d1939c55359846eafc95d0bc2cb1ca7fb2e
SCORECARD_IMAGE ?= ghcr.io/ossf/scorecard:v5.7.0@sha256:70b14bcf41b0a1dda48742257a95bf284f81a6dca866e5c96e3f533bb102666f
SYFT_IMAGE ?= ghcr.io/anchore/syft:v1.57.2@sha256:e97e20b6e6d1699c60296b66ab337941724f9bd06ac279d893eda89601fc4b2a
COSIGN_IMAGE ?= ghcr.io/sigstore/cosign/cosign:v3.1.6@sha256:7d08ec40d6f6fd9ced81a498c367ee6d4dd90d73218f58a791f78661bdbef769
REGISTRY_IMAGE ?= docker.io/library/registry:2.8.3@sha256:a3d8aaa63ed8681a604f1dea0aa03f100d5895b6a58ace528858a7b332415373

.PHONY: docker-buildx
docker-buildx: check-registry display  ## Build and push multi-arch server image (records digest in tmp/image.digest)
	@set -euo pipefail; \
	mkdir -p tmp; \
	rm -f tmp/buildx-metadata.json tmp/image.digest tmp/image.digest.meta; \
	$(BUILDX) create --name kubocd-builder --driver=docker-container --driver-opt image=$(BUILDKIT_IMAGE) || true; \
	status=0; \
	$(BUILDX) build --builder kubocd-builder --push --platform=$(PLATFORMS) --provenance=$(BUILDX_PROVENANCE) --metadata-file tmp/buildx-metadata.json --build-arg VERSION=$(APP_VERSION) --build-arg BUILD_TS=$(BUILD_TS) --tag $(IMG_REPO):$(APP_VERSION) -f Dockerfile . || status=$$?; \
	$(BUILDX) rm kubocd-builder || true; \
	[ "$$status" -eq 0 ] || exit "$$status"; \
	sed -nE 's/.*"containerimage\.digest"[[:space:]]*:[[:space:]]*"(sha256:[0-9a-f]{64})".*/\1/p' tmp/buildx-metadata.json > tmp/image.digest; \
	[ "$$(grep -c '' tmp/image.digest)" -eq 1 ]; \
	grep -Eq '^sha256:[0-9a-f]{64}$$' tmp/image.digest; \
	git_sha="$$(git rev-parse HEAD 2>/dev/null || echo unknown)"; \
	printf 'IMG_REPO=%s\nAPP_VERSION=%s\nGIT_SHA=%s\nDIGEST=%s\n' "$(IMG_REPO)" "$(APP_VERSION)" "$$git_sha" "$$(cat tmp/image.digest)" > tmp/image.digest.meta


##@ Helm

.PHONY: crds
crds: manifests ## Generate crds file into helm chart
	$(KUSTOMIZE) build config/crd -o helm/kubocd-ctrl/crds/crds.yaml

define CHART_CTRL_YAML
# File generated by Makefile
apiVersion: v2
name: kubocd-ctrl
version: $(HELM_VERSION)
kubeVersion: ">= 1.30.0-0"
sources:
  - https://github.com/kubocd/kubocd
appVersion: $(APP_VERSION)
annotations:
  kubotal_image_repository: $(IMG_REPO)
endef
export CHART_CTRL_YAML

.PHONY: chart-ctrl-yaml
chart-ctrl-yaml: check-registry ## Generate the helm/kubocd-ctrl/Chart.yaml
	echo "$$CHART_CTRL_YAML" >./helm/kubocd-ctrl/Chart.yaml

REQUIRE_IMAGE_DIGEST ?= false

define inject-chart-image-digest
	if [ "$(REQUIRE_IMAGE_DIGEST)" = "true" ] || [ -e tmp/image.digest ] || [ -e tmp/image.digest.meta ]; then \
		if [ ! -f tmp/image.digest ] || [ ! -f tmp/image.digest.meta ]; then \
			echo "ERROR: both tmp/image.digest and tmp/image.digest.meta are required for image digest pinning" >&2; \
			exit 1; \
		fi; \
		if [ "$$(grep -c '' tmp/image.digest)" -ne 1 ] || ! grep -Eq '^sha256:[0-9a-f]{64}$$' tmp/image.digest; then \
			echo "ERROR: tmp/image.digest must contain a single sha256:<64 hex> digest" >&2; \
			exit 1; \
		fi; \
		img_digest="$$(cat tmp/image.digest)"; \
		git_sha="$$(git rev-parse HEAD 2>/dev/null || echo unknown)"; \
		want_meta="$$(printf 'IMG_REPO=%s\nAPP_VERSION=%s\nGIT_SHA=%s\nDIGEST=%s\n' "$(IMG_REPO)" "$(APP_VERSION)" "$$git_sha" "$$img_digest")"; \
		got_meta="$$(cat tmp/image.digest.meta)"; \
		if [ "$$got_meta" != "$$want_meta" ]; then \
			echo "ERROR: tmp/image.digest.meta does not match current build metadata (IMG_REPO=$(IMG_REPO), APP_VERSION=$(APP_VERSION), GIT_SHA=$$git_sha)" >&2; \
			exit 1; \
		fi; \
		if [ ! -f "$(1)/values.yaml" ]; then \
			echo "ERROR: $(1)/values.yaml not found for image digest pinning" >&2; \
			exit 1; \
		fi; \
		awk -v d="$$img_digest" ' \
			/^image:[[:space:]]*$$/ { in_image=1; print; next } \
			in_image && /^[^[:space:]#]/ { in_image=0 } \
			in_image && /^[[:space:]]+digest:[[:space:]]*""[[:space:]]*$$/ { sub("\"\"", "\"" d "\""); replaced++ } \
			{ print } \
			END { if (replaced != 1) { print "ERROR: expected exactly one image.digest placeholder, replaced " (replaced+0) > "/dev/stderr"; exit 1 } } \
		' "$(1)/values.yaml" > "$(1)/values.yaml.tmp"; \
		mv "$(1)/values.yaml.tmp" "$(1)/values.yaml"; \
	fi
endef

.PHONY: chart-ctrl
chart-ctrl: chart-ctrl-yaml ## Build and push controller helm chart (records digest in tmp/chart-ctrl.digest)
	@set -euo pipefail; \
	mkdir -p tmp; \
	rm -f tmp/chart-ctrl.digest; \
	out_tmp="$$(pwd)/tmp"; \
	tmpdir="$$(mktemp -d)"; \
	trap 'rm -rf "$$tmpdir"' EXIT; \
	cp -R helm/kubocd-ctrl "$$tmpdir/"; \
	$(call inject-chart-image-digest,$$tmpdir/kubocd-ctrl); \
	(cd "$$tmpdir"; helm package -d "$$out_tmp" kubocd-ctrl; helm push "$$out_tmp/kubocd-ctrl-${HELM_VERSION}.tgz" oci://${HELM_DOCKER_REPO}) 2>&1 | tee tmp/chart-ctrl-push.log; \
	awk '/^Digest:[[:space:]]*sha256:/ {print $$2}' tmp/chart-ctrl-push.log > tmp/chart-ctrl.digest; \
	grep -Eq '^sha256:[0-9a-f]{64}$$' tmp/chart-ctrl.digest


define CHART_WH_YAML
# File generated by Makefile
apiVersion: v2
name: kubocd-wh
version: $(HELM_VERSION)
kubeVersion: ">= 1.30.0-0"
sources:
  - https://github.com/kubocd/kubocd
appVersion: $(APP_VERSION)
annotations:
  kubotal_image_repository: $(IMG_REPO)
endef
export CHART_WH_YAML

.PHONY: chart-wh-yaml
chart-wh-yaml: check-registry ## Generate the helm/kubocd-wh/Chart.yaml
	echo "$$CHART_WH_YAML" >./helm/kubocd-wh/Chart.yaml

.PHONY: chart-wh
chart-wh: chart-wh-yaml ## Build and push webhook helm chart (records digest in tmp/chart-wh.digest)
	@set -euo pipefail; \
	mkdir -p tmp; \
	rm -f tmp/chart-wh.digest; \
	out_tmp="$$(pwd)/tmp"; \
	tmpdir="$$(mktemp -d)"; \
	trap 'rm -rf "$$tmpdir"' EXIT; \
	cp -R helm/kubocd-wh "$$tmpdir/"; \
	$(call inject-chart-image-digest,$$tmpdir/kubocd-wh); \
	(cd "$$tmpdir"; helm package -d "$$out_tmp" kubocd-wh; helm push "$$out_tmp/kubocd-wh-${HELM_VERSION}.tgz" oci://${HELM_DOCKER_REPO}) 2>&1 | tee tmp/chart-wh-push.log; \
	awk '/^Digest:[[:space:]]*sha256:/ {print $$2}' tmp/chart-wh-push.log > tmp/chart-wh.digest; \
	grep -Eq '^sha256:[0-9a-f]{64}$$' tmp/chart-wh.digest

.PHONY: charts
charts: display chart-ctrl chart-wh ## Build and push both charts

.PHONY: verify-charts
verify-charts: ## Lint charts in a temporary directory and run typed Go RBAC and entrypoint checks
	@set -euo pipefail; \
	tmpdir="$$(mktemp -d)"; \
	trap 'rm -rf "$$tmpdir"' EXIT; \
	cp -R helm/kubocd-ctrl helm/kubocd-wh "$$tmpdir/"; \
	for chart in kubocd-ctrl kubocd-wh; do \
		printf "# Generated for local verification\napiVersion: v2\nname: %s\nversion: %s\nkubeVersion: \">= 1.30.0-0\"\nsources:\n  - https://github.com/kubocd/kubocd\nappVersion: %s\nannotations:\n  kubotal_image_repository: registry.local/exec/kubocd\n" \
			"$$chart" "$(HELM_VERSION)" "$(APP_VERSION)" > "$$tmpdir/$$chart/Chart.yaml"; \
	done; \
	helm lint "$$tmpdir/kubocd-ctrl" "$$tmpdir/kubocd-wh"; \
	go test -count=1 ./cmd/kubocd-controller -run '^Test(GeneratedControllerRBACMatchesChart|ControllerChartExactRBAC|WebhookChartCertificateAnnotationAndEmptyRBAC|ChartsBinaryEntrypointsAndImageDigest|MakefileInjectChartImageDigestGuards|ChartsLongReleaseNamesStayUnder63CharsAndNilHelmRepository|ControllerChartSingleReplicaGuard|ControllerChartAutomountServiceAccountToken|WebhookChartAutomountServiceAccountToken|WebhookChartTwoStateNetworkPolicy|TheChartLetsOnlySourceControllerReachTheChartServer|ChartCRDsMatchConfigCRDBases|ChartsStrictBooleanSecurityToggles)$$'

##@ Security & Supply-Chain Gates

.PHONY: verify-trivy
verify-trivy: ## Scan multi-arch server images (docker save tarballs, zero docker.sock mount) and Helm charts with Trivy
	@set -eu; \
	mkdir -p "$(CURDIR)/tmp" "$(LOCALBIN)/.cache/trivy"; \
	tmpdir="$$(mktemp -d "$(CURDIR)/tmp/trivy.XXXXXX")"; \
	trap '$(CONTAINER_TOOL) rmi -f kubocd-trivy-amd64:local kubocd-trivy-arm64:local >/dev/null 2>&1 || true; rm -rf "$$tmpdir"' EXIT; \
	mkdir -p "$$tmpdir/charts"; \
	cp -R helm/kubocd-ctrl helm/kubocd-wh "$$tmpdir/charts/"; \
	for chart in kubocd-ctrl kubocd-wh; do \
		printf "apiVersion: v2\nname: %s\nversion: 0.6.0\nkubeVersion: \">= 1.30.0-0\"\nsources:\n  - https://github.com/kubocd/kubocd\nappVersion: %s\nannotations:\n  kubotal_image_repository: quay.io/kubocd/exec/kubocd\n" \
			"$$chart" "$(APP_VERSION)" > "$$tmpdir/charts/$$chart/Chart.yaml"; \
	done; \
	for arch in amd64 arm64; do \
		$(BUILDX) build --load --platform "linux/$$arch" --build-arg VERSION="$(APP_VERSION)" --build-arg BUILD_TS="$(BUILD_TS)" -t "kubocd-trivy-$$arch:local" -f Dockerfile .; \
		$(CONTAINER_TOOL) save -o "$$tmpdir/kubocd-$$arch.tar" "kubocd-trivy-$$arch:local"; \
		$(CONTAINER_TOOL) run --rm \
			-v "$(LOCALBIN)/.cache/trivy:/root/.cache/trivy" \
			-v "$$tmpdir:/scan:ro" \
			$(TRIVY_IMAGE) image --input "/scan/kubocd-$$arch.tar" --scanners vuln --severity HIGH,CRITICAL --ignore-unfixed --exit-code 1; \
	done; \
	$(CONTAINER_TOOL) run --rm \
		-v "$(LOCALBIN)/.cache/trivy:/root/.cache/trivy" \
		-v "$$tmpdir/charts:/charts:ro" \
		$(TRIVY_IMAGE) config /charts --severity HIGH,CRITICAL --exit-code 1; \
	$(CONTAINER_TOOL) run --rm \
		-v "$(LOCALBIN)/.cache/trivy:/root/.cache/trivy" \
		-v "$$tmpdir/charts:/charts:ro" \
		$(TRIVY_IMAGE) config /charts/kubocd-ctrl --helm-set controller.featureGates.connections=true --helm-set controller.metrics.enabled=true --severity HIGH,CRITICAL --exit-code 1; \
	$(CONTAINER_TOOL) run --rm \
		-v "$(LOCALBIN)/.cache/trivy:/root/.cache/trivy" \
		-v "$$tmpdir/charts:/charts:ro" \
		$(TRIVY_IMAGE) config /charts/kubocd-wh --helm-set webhook.metrics.enabled=true --severity HIGH,CRITICAL --exit-code 1; \
	echo "verify-trivy passed: 0 High/Critical vulnerabilities on linux/amd64 and linux/arm64 server images and 0 High/Critical Helm misconfigurations."

.PHONY: verify-kubescape
# CIS threshold 79% accounts for C-0034 (automountServiceAccountToken required when secured metrics are enabled).
verify-kubescape: ## Scan rendered Helm charts against Kubescape NSA/CISA (offline deterministic) and CIS v1.12.0 frameworks
	@set -eu; \
	mkdir -p "$(CURDIR)/tmp"; \
	tmpdir="$$(mktemp -d "$(CURDIR)/tmp/kubescape.XXXXXX")"; \
	trap 'rm -rf "$$tmpdir"' EXIT; \
	mkdir -p "$$tmpdir/charts" "$$tmpdir/default" "$$tmpdir/metrics"; \
	cp -R helm/kubocd-ctrl helm/kubocd-wh "$$tmpdir/charts/"; \
	for chart in kubocd-ctrl kubocd-wh; do \
		printf "apiVersion: v2\nname: %s\nversion: 0.6.0\nkubeVersion: \">= 1.30.0-0\"\nsources:\n  - https://github.com/kubocd/kubocd\nappVersion: %s\nannotations:\n  kubotal_image_repository: quay.io/kubocd/exec/kubocd\n" \
			"$$chart" "$(APP_VERSION)" > "$$tmpdir/charts/$$chart/Chart.yaml"; \
	done; \
	helm template kubocd-ctrl "$$tmpdir/charts/kubocd-ctrl" --namespace kubocd > "$$tmpdir/default/kubocd-ctrl.yaml"; \
	helm template kubocd-wh "$$tmpdir/charts/kubocd-wh" --namespace kubocd > "$$tmpdir/default/kubocd-wh.yaml"; \
	helm template kubocd-ctrl "$$tmpdir/charts/kubocd-ctrl" --namespace kubocd --set controller.featureGates.connections=true --set controller.metrics.enabled=true > "$$tmpdir/metrics/kubocd-ctrl.yaml"; \
	helm template kubocd-wh "$$tmpdir/charts/kubocd-wh" --namespace kubocd --set webhook.metrics.enabled=true > "$$tmpdir/metrics/kubocd-wh.yaml"; \
	for variant in default metrics; do \
		echo "=== Kubescape NSA/CISA offline scan ($$variant) ==="; \
		$(CONTAINER_TOOL) run --rm --network=none -v "$$tmpdir/$$variant:/manifests:ro" $(KUBESCAPE_IMAGE) scan framework nsa /manifests --compliance-threshold 90; \
		echo "=== Kubescape CIS v1.12.0 scan ($$variant) ==="; \
		$(CONTAINER_TOOL) run --rm -v "$$tmpdir/$$variant:/manifests:ro" $(KUBESCAPE_IMAGE) scan framework cis-v1.12.0 /manifests --compliance-threshold 79; \
	done; \
	echo "verify-kubescape passed: NSA/CISA (>= 90%) and CIS v1.12.0 (>= 79%) manifest compliance verified."

.PHONY: verify-scorecard
verify-scorecard: ## Run local static OpenSSF Scorecard assessment on git-tracked working tree files
	@set -euo pipefail; \
	mkdir -p "$(CURDIR)/tmp"; \
	tmpdir="$$(mktemp -d "$(CURDIR)/tmp/scorecard.XXXXXX")"; \
	trap 'rm -rf "$$tmpdir"' EXIT; \
	mkdir -p "$$tmpdir/repo"; \
	git ls-files -co --exclude-standard -z | while IFS= read -r -d '' f; do if [ -e "$$f" ]; then printf '%s\0' "$$f"; fi; done | tar --null -T - -cf - | tar -xf - -C "$$tmpdir/repo"; \
	$(CONTAINER_TOOL) run --rm -v "$$tmpdir/repo:/workspace:ro" $(SCORECARD_IMAGE) --local /workspace --show-details

.PHONY: verify-supplychain
verify-supplychain: build-kubocd ## End-to-end offline supply-chain test (SPDX SBOM, Cosign sign/attest/verify + negative checks against ephemeral registry)
	@set -euo pipefail; \
	mkdir -p "$(CURDIR)/tmp"; \
	tmpdir="$$(mktemp -d "$(CURDIR)/tmp/supplychain.XXXXXX")"; \
	reg_name="kubocd-sc-reg-$$$$"; \
	port="$$(python3 -c 'import socket; s=socket.socket(); s.bind(("127.0.0.1",0)); print(s.getsockname()[1]); s.close()')"; \
	trap '$(CONTAINER_TOOL) rm -f "$$reg_name" >/dev/null 2>&1 || true; $(CONTAINER_TOOL) rmi -f "127.0.0.1:$$port/exec/kubocd:v0.6.0-sc" >/dev/null 2>&1 || true; rm -rf "$$tmpdir"' EXIT; \
	$(CONTAINER_TOOL) run -d --rm -p "127.0.0.1:$$port:$$port" -e "REGISTRY_HTTP_ADDR=:$$port" --name "$$reg_name" $(REGISTRY_IMAGE) >/dev/null; \
	for _ in $$(seq 1 30); do \
		if curl -fsS "http://127.0.0.1:$$port/v2/" >/dev/null 2>&1; then break; fi; \
		sleep 0.5; \
	done; \
	curl -fsS "http://127.0.0.1:$$port/v2/" >/dev/null; \
	img_ref="127.0.0.1:$$port/exec/kubocd"; \
	$(BUILDX) build --load --build-arg VERSION=v0.6.0-sc --build-arg BUILD_TS="$(BUILD_TS)" -t "$$img_ref:v0.6.0-sc" -f Dockerfile .; \
	$(CONTAINER_TOOL) push "$$img_ref:v0.6.0-sc" >/dev/null; \
	img_digest="$$($(CONTAINER_TOOL) inspect --format='{{index .RepoDigests 0}}' "$$img_ref:v0.6.0-sc" | awk -F@ '{print $$2}')"; \
	$(CONTAINER_TOOL) save -o "$$tmpdir/image.tar" "$$img_ref:v0.6.0-sc"; \
	$(CONTAINER_TOOL) run --rm --network=none --tmpfs /tmp:rw,mode=1777 --user "$$(id -u):$$(id -g)" -e HOME=/tmp -e SYFT_CHECK_FOR_APP_UPDATE=false -v "$$tmpdir:/work" -w /work $(SYFT_IMAGE) "docker-archive:/work/image.tar" --output "spdx-json=/work/kubocd-image.sbom.spdx.json"; \
	cp bin/kubocd "$$tmpdir/kubocd"; \
	$(CONTAINER_TOOL) run --rm --network=none --tmpfs /tmp:rw,mode=1777 --user "$$(id -u):$$(id -g)" -e HOME=/tmp -e SYFT_CHECK_FOR_APP_UPDATE=false -v "$$tmpdir:/work" -w /work $(SYFT_IMAGE) "/work/kubocd" --output "spdx-json=/work/kubocd_cli.sbom.spdx.json"; \
	(cd "$$tmpdir" && if command -v sha256sum >/dev/null 2>&1; then sha256sum kubocd kubocd_cli.sbom.spdx.json; else shasum -a 256 kubocd kubocd_cli.sbom.spdx.json; fi > checksums.txt); \
	cp -R helm/kubocd-ctrl helm/kubocd-wh "$$tmpdir/"; \
	for chart in kubocd-ctrl kubocd-wh; do \
		printf "apiVersion: v2\nname: %s\nversion: 0.6.0\nkubeVersion: \">= 1.30.0-0\"\nsources:\n  - https://github.com/kubocd/kubocd\nappVersion: v0.6.0\nannotations:\n  kubotal_image_repository: %s\n" \
			"$$chart" "$$img_ref" > "$$tmpdir/$$chart/Chart.yaml"; \
		helm package -d "$$tmpdir" "$$tmpdir/$$chart" >/dev/null; \
		helm push --plain-http "$$tmpdir/$$chart-0.6.0.tgz" "oci://127.0.0.1:$$port/charts" 2>&1 | tee "$$tmpdir/$$chart-push.log" >/dev/null; \
		awk '/^Digest:[[:space:]]*sha256:/ {print $$2}' "$$tmpdir/$$chart-push.log" > "$$tmpdir/$$chart.digest"; \
	done; \
	ctrl_chart_digest="$$(cat "$$tmpdir/kubocd-ctrl.digest")"; \
	wh_chart_digest="$$(cat "$$tmpdir/kubocd-wh.digest")"; \
	mkdir -p "$$tmpdir/keys1" "$$tmpdir/keys2" "$$tmpdir/bin"; \
	$(CONTAINER_TOOL) run --rm --network=none --user "$$(id -u):$$(id -g)" -e COSIGN_PASSWORD="" -v "$$tmpdir/keys1:/keys" -w /keys $(COSIGN_IMAGE) generate-key-pair; \
	$(CONTAINER_TOOL) run --rm --network=none --user "$$(id -u):$$(id -g)" -e COSIGN_PASSWORD="" -v "$$tmpdir/keys2:/keys" -w /keys $(COSIGN_IMAGE) generate-key-pair; \
	printf '#!/usr/bin/env bash\nexec %s run --rm --network=container:%s --user "$$(id -u):$$(id -g)" -e HOME=/tmp -e COSIGN_PASSWORD -e COSIGN_PRIVATE_KEY -v "%s:%s" -w "%s" %s "$$@"\n' \
		"$(CONTAINER_TOOL)" "$$reg_name" "$$tmpdir" "$$tmpdir" "$$tmpdir" "$(COSIGN_IMAGE)" > "$$tmpdir/bin/cosign"; \
	chmod +x "$$tmpdir/bin/cosign"; \
	PATH="$$tmpdir/bin:$$PATH" \
	MODE=private \
	COSIGN_PRIVATE_KEY="$$(cat "$$tmpdir/keys1/cosign.key")" \
	COSIGN_PASSWORD="" \
	COSIGN_OCI_FLAGS="--allow-insecure-registry" \
	IMG_REPO="$$img_ref" \
	IMG_DIGEST="$$img_digest" \
	CTRL_CHART_REPO="127.0.0.1:$$port/charts/kubocd-ctrl" \
	CTRL_CHART_DIGEST="$$ctrl_chart_digest" \
	WH_CHART_REPO="127.0.0.1:$$port/charts/kubocd-wh" \
	WH_CHART_DIGEST="$$wh_chart_digest" \
	ARCH_SBOMS="$$img_digest=$$tmpdir/kubocd-image.sbom.spdx.json" \
	CHECKSUMS_FILE="$$tmpdir/checksums.txt" \
	CHECKSUMS_BUNDLE="$$tmpdir/checksums.txt.sigstore.json" \
	PUBLIC_KEY_OUT="$$tmpdir/cosign.pub" \
		bash hack/sign-artifacts.sh; \
	if PATH="$$tmpdir/bin:$$PATH" MODE=private COSIGN_PRIVATE_KEY="$$(cat "$$tmpdir/keys1/cosign.key")" COSIGN_PASSWORD="" \
		COSIGN_PUBLIC_KEY="$$tmpdir/keys2/cosign.pub" COSIGN_OCI_FLAGS="--allow-insecure-registry" \
		IMG_REPO="$$img_ref" IMG_DIGEST="$$img_digest" \
		CTRL_CHART_REPO="127.0.0.1:$$port/charts/kubocd-ctrl" CTRL_CHART_DIGEST="$$ctrl_chart_digest" \
		WH_CHART_REPO="127.0.0.1:$$port/charts/kubocd-wh" WH_CHART_DIGEST="$$wh_chart_digest" \
		ARCH_SBOMS="$$img_digest=$$tmpdir/kubocd-image.sbom.spdx.json" \
		CHECKSUMS_FILE="$$tmpdir/checksums.txt" CHECKSUMS_BUNDLE="$$tmpdir/checksums.txt.sigstore.json" \
		PUBLIC_KEY_OUT="$$tmpdir/cosign-mismatch.pub" bash hack/sign-artifacts.sh >/dev/null 2>&1; then \
		echo "ERROR: sign-artifacts.sh unexpectedly accepted mismatched COSIGN_PUBLIC_KEY" >&2; exit 1; \
	fi; \
	if "$$tmpdir/bin/cosign" verify-attestation --insecure-ignore-tlog=true --allow-insecure-registry --type spdxjson --key "$$tmpdir/keys2/cosign.pub" "$$img_ref@$$img_digest" >/dev/null 2>&1; then \
		echo "ERROR: cosign verify-attestation unexpectedly accepted wrong public key" >&2; exit 1; \
	fi; \
	printf 'tampered\n' >> "$$tmpdir/checksums.txt"; \
	if "$$tmpdir/bin/cosign" verify-blob --insecure-ignore-tlog=true --new-bundle-format=false --key "$$tmpdir/cosign.pub" --bundle "$$tmpdir/checksums.txt.sigstore.json" "$$tmpdir/checksums.txt" >/dev/null 2>&1; then \
		echo "ERROR: cosign verify-blob unexpectedly accepted tampered checksums.txt" >&2; exit 1; \
	fi; \
	echo "verify-supplychain passed: SPDX SBOMs, Cosign OCI signatures, SPDX attestations, checksum bundle, and negative tamper/key checks succeeded offline."


##@ Dependencies

## Location to install dependencies to
LOCALBIN ?= $(shell pwd)/bin
$(LOCALBIN):
	mkdir -p $(LOCALBIN)

## Tool Binaries
KUBECTL ?= kubectl
KUSTOMIZE ?= kustomize
CONTROLLER_GEN ?= go tool controller-gen
ENVTEST ?= $(LOCALBIN)/setup-envtest
GOLANGCI_LINT ?= go tool golangci-lint

## Tool Versions
# Note: Controller-gen and Golangci-lint versions are pinned via the `tool`
# directive in go.mod and invoked through `go tool ...`. Kustomize is the one of the PATH.
#
# setup-envtest is installed in $(LOCALBIN) on demand, at the pinned release tag
# below (ENVTEST_VERSION, kept in sync with .devcontainer/Dockerfile), and
# pre-cached in the Devcontainer.
#
# govulncheck runs through `go run` at the pinned version below, outside of
# go.mod, so that its dependencies stay out of the module graph of KuboCD.
GOVULNCHECK_VERSION ?= v1.9.0
#
# ENVTEST_VERSION pins the exact setup-envtest release tag (no floating branch).
ENVTEST_VERSION ?= v0.25.2
# ENVTEST_K8S_VERSION is the version of Kubernetes to use for setting up ENVTEST binaries.
ENVTEST_K8S_VERSION ?= $(shell go list -m -f "{{ .Version }}" k8s.io/api | awk -F'[v.]' '{printf "1.%d", $$3}')


.PHONY: setup-envtest
setup-envtest: envtest ## Download the binaries required for ENVTEST in the local bin directory.
	@echo "Setting up envtest binaries for Kubernetes version $(ENVTEST_K8S_VERSION)..."
	@$(ENVTEST) use $(ENVTEST_K8S_VERSION) --bin-dir $(LOCALBIN) -p path || { \
		echo "Error: Failed to set up envtest binaries for version $(ENVTEST_K8S_VERSION)."; \
		exit 1; \
	}

.PHONY: envtest
envtest: $(ENVTEST) ## Download setup-envtest locally if necessary.
$(ENVTEST): $(LOCALBIN)
	$(call go-install-tool,$(ENVTEST),sigs.k8s.io/controller-runtime/tools/setup-envtest,$(ENVTEST_VERSION))

# go-install-tool will 'go install' any package with custom target and name of binary, if it doesn't exist
# $1 - target path with name of binary
# $2 - package url which can be installed
# $3 - specific version of package
define go-install-tool
@[ -f "$(1)-$(3)" ] || { \
set -e; \
package=$(2)@$(3) ;\
echo "Downloading $${package}" ;\
rm -f $(1) || true ;\
GOBIN=$(LOCALBIN) go install $${package} ;\
mv $(1) $(1)-$(3) ;\
} ;\
ln -sf $(1)-$(3) $(1)
endef
