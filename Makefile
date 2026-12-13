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


# Image and chart registry — Must be set via dev.env or from environment.
# Intentionally empty in this makefile, as we want user to set REGISTRY
# explicitly. Targets that need it depend on `check-registry`, which fails with
# a clear message when it is unset.
# Main official repository is quay.io/kubocd
REGISTRY ?= ""


# Per-developer overrides (git-ignored, optional).
# The leading '-' makes a missing file a silent no-op, so this never breaks.
# If you use the registry set with 'make dev-up', the same values are sourced
# by the hack/ scripts; see dev.env.example.
-include dev.env


# The product VERSIONS below are intentionally NOT overridable from dev.env or from environment.
# They are code-bound and git-controlled (see the ':=' assignment type).

APP_VERSION := v0.5.0
HELM_VERSION := v0.5.0

IMG_REPO := $(REGISTRY)/exec/kubocd

HELM_DOCKER_REPO := $(REGISTRY)/charts

# To authenticate for pushing in quay repo (img) (Use encrypted password):
# docker login quay.io

# To authenticate for pushing in quay repo (helm):
# helm registry login quay.io

# To authenticate for pushing in github repo:
# echo $GITHUB_TOKEN | docker login ghcr.io -u $USER_NAME --password-stdin


BUILD_TS ?= $(shell date -u +%Y%m%d.%H%M%S)
# Get the currently used golang install path (in GOPATH/bin, unless GOBIN is set)
ifeq (,$(shell go env GOBIN))
GOBIN=$(shell go env GOPATH)/bin
else
GOBIN=$(shell go env GOBIN)
endif

# CONTAINER_TOOL defines the container tool to be used for building images.
# Be aware that the target commands are only tested with Docker which is
# scaffolded by default. However, you might want to replace it to use other
# tools. (i.e. podman)
CONTAINER_TOOL ?= docker

# Setting SHELL to bash allows bash commands to be executed by recipes.
# Options are set to exit when a recipe line exits non-zero or a piped command fails.
#SHELL = /usr/bin/env bash -o pipefail
#.SHELLFLAGS = -ec

#.PHONY: all
#all: build

##@ General

# The help target prints out all targets with their descriptions organized
# beneath their categories. The categories are represented by '##@' and the
# target descriptions by '##'. The awk command is responsible for reading the
# entire set of makefiles included in this invocation, looking for lines of the
# file as xyz: ## something, and then pretty-format the target and help. Then,
# if there's a line with ##@ something, that gets pretty-printed as a category.
# More info on the usage of ANSI control characters for terminal formatting:
# https://en.wikipedia.org/wiki/ANSI_escape_code#SGR_parameters
# More info on the awk command:
# http://linuxcommand.org/lc3_adv_awk.php

.PHONY: help
help: ## Display this help.
	@awk 'BEGIN {FS = ":.*##"; printf "\nUsage:\n  make \033[36m<target>\033[0m\n"} /^[a-zA-Z_0-9-]+:.*?##/ { printf "  \033[36m%-15s\033[0m %s\n", $$1, $$2 } /^##@/ { printf "\n\033[1m%s\033[0m\n", substr($$0, 5) } ' $(MAKEFILE_LIST)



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
test-only: ## Run tests only — no codegen/fmt/vet prerequisites (CI runs those as dedicated gates).
	@if [ -z "$$KUBEBUILDER_ASSETS" ]; then \
		$(MAKE) setup-envtest; \
		KUBEBUILDER_ASSETS="$$($(ENVTEST) use $(ENVTEST_K8S_VERSION) --bin-dir $(LOCALBIN) -p path)" go test ./... -coverprofile cover.out; \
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
	$(KUSTOMIZE) build config/crd | $(KUBECTL) apply -f -

.PHONY: uninstall
uninstall: manifests ## Uninstall CRDs from the K8s cluster specified in ~/.kube/config. Call with ignore-not-found=true to ignore resource not found errors during deletion.
	$(KUSTOMIZE) build config/crd | $(KUBECTL) delete --ignore-not-found=$(ignore-not-found) -f -

HELM_REPO_ADV_ADDR ?= localhost:9090

.PHONY: run
run: manifests generate fmt vet ## Run a controller from your host.
	# Note: ENABLE_WEBHOOKS=false is required in local out-of-cluster mode because
	# the API server cannot reach webhooks hosted on the developer machine without tunnels.
	# We also pass default local values for MY_POD_NAMESPACE and helmRepoAdvAddr.
	export ENABLE_WEBHOOKS=false; export MY_POD_NAMESPACE=default; go run ./cmd/kubocd/main.go controller --helmRepoAdvAddr=$(HELM_REPO_ADV_ADDR)

.PHONY: dev-up
dev-up: ## Bring up local Kind cluster with OCI registry and bootstrap Flux
	@bash ./hack/kind-with-registry.sh

.PHONY: dev-down
dev-down: ## Tear down local Kind cluster and OCI registry
	@kind delete cluster --name kubocd || true
	@docker rm -f -v kubocd-registry || true

##@ Build

.PHONY: build
build:  display manifests generate fmt vet build-kubocd ## Build kubocd binaries with dependencies

.PHONY: build-kubocd
build-kubocd: ## Build kubocd binary.
	CGO_ENABLED=0 go build -ldflags '-X kubocd/internal/global.Version=$(APP_VERSION) -X kubocd/internal/global.BuildTs=$(BUILD_TS)' -o bin/kubocd cmd/kubocd/main.go


.PHONY: cli-release
cli-release: display  ## Upload a release of kubocd cli client
	export APP_VERSION=$(APP_VERSION); export BUILD_TS=$(BUILD_TS); goreleaser release --clean

.PHONY: cli-build
cli-build:	display ## Build locally a release of kubocd cli client
	export APP_VERSION=$(APP_VERSION); export BUILD_TS=$(BUILD_TS); goreleaser build --clean --skip validate


.PHONY: docker
docker: display docker-build docker-push  ## Build controller docker image and push

# If you wish to build the manager image targeting other platforms you can use the --platform flag.
# (i.e. docker build --platform linux/arm64). However, you must enable docker buildKit for it.
# More info: https://docs.docker.com/develop/develop-images/build_enhancements/
.PHONY: docker-build
docker-build: check-registry ## Build docker image with the manager.
	$(CONTAINER_TOOL) build --build-arg VERSION=$(APP_VERSION) --build-arg BUILD_TS=$(BUILD_TS) -t  $(IMG_REPO):$(APP_VERSION) .

.PHONY: docker-push
docker-push: check-registry ## Push docker image with the manager.
	$(CONTAINER_TOOL) push  $(IMG_REPO):$(APP_VERSION)

# PLATFORMS defines the target platforms for the manager image be built to provide support to multiple
# architectures. (i.e. make docker-buildx IMG=myregistry/mypoperator:0.0.1). To use this option you need to:
# - be able to use docker buildx. More info: https://docs.docker.com/build/buildx/
# - have enabled BuildKit. More info: https://docs.docker.com/develop/develop-images/build_enhancements/
# - be able to push the image to your registry
# Note: Cross-platform buildx pushing does not natively support the local HTTP registry (localhost:5001)
# because the buildx container driver runs on an isolated network and requires TLS/trusted registry configs.
# Use standard docker-build (which runs on the host network daemon) for local development testing.
PLATFORMS ?= linux/arm64,linux/amd64
BUILDKIT_IMAGE ?= moby/buildkit:buildx-stable-1@sha256:806a47f64ca083ba5729962932a9a5221cce2caf09948e20e671161835091f0c
.PHONY: docker-buildx
docker-buildx: check-registry display  ## Build and push docker image with cross-platform support
	- $(CONTAINER_TOOL) buildx create --name kubocd-builder --driver=docker-container --driver-opt image=$(BUILDKIT_IMAGE)
	$(CONTAINER_TOOL) buildx build --builder kubocd-builder --push --platform=$(PLATFORMS) --build-arg VERSION=$(APP_VERSION) --build-arg BUILD_TS=$(BUILD_TS) --tag $(IMG_REPO):$(APP_VERSION) -f Dockerfile .; \
	status=$$?; $(CONTAINER_TOOL) buildx rm kubocd-builder; exit $$status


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

.PHONY: chart-ctrl
chart-ctrl: chart-ctrl-yaml ## Build and push controller helm chart
	cd ./helm && helm package -d ./../tmp kubocd-ctrl && helm push ./../tmp/kubocd-ctrl-${HELM_VERSION}.tgz oci://${HELM_DOCKER_REPO}


define CHART_WH_YAML
# File generated by Makefile
apiVersion: v2
name: kubocd-wh
version: $(HELM_VERSION)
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
chart-wh: chart-wh-yaml ## Build and push webhook helm chart
	cd ./helm && helm package -d ./../tmp kubocd-wh && helm push ./../tmp/kubocd-wh-${HELM_VERSION}.tgz oci://${HELM_DOCKER_REPO}

.PHONY: charts
charts: display chart-ctrl chart-wh ## Build and push both charts

.PHONY: verify-charts
verify-charts: ## Lint charts in a temporary directory and verify controller and webhook RBAC, strategy, and SA token rules
	@set -eu; \
	tmpdir="$$(mktemp -d)"; \
	trap 'rm -rf "$$tmpdir"' EXIT; \
	cp -R helm/kubocd-ctrl helm/kubocd-wh "$$tmpdir/"; \
	for chart in kubocd-ctrl kubocd-wh; do \
		kube_ver=""; \
		if [ "$$chart" = "kubocd-ctrl" ]; then kube_ver='kubeVersion: ">= 1.30.0-0"\n'; fi; \
		printf "# Generated for local verification\napiVersion: v2\nname: %s\nversion: %s\n$${kube_ver}sources:\n  - https://github.com/kubocd/kubocd\nappVersion: %s\nannotations:\n  kubotal_image_repository: registry.local/exec/kubocd\n" \
			"$$chart" "$(HELM_VERSION)" "$(APP_VERSION)" > "$$tmpdir/$$chart/Chart.yaml"; \
	done; \
	helm lint "$$tmpdir/kubocd-ctrl" "$$tmpdir/kubocd-wh"; \
	printf 'controller:\n  featureGates:\n    connections: null\n' > "$$tmpdir/null-connections.yaml"; \
	for extra in "" "-f $$tmpdir/null-connections.yaml" "--set-string controller.featureGates.connections=0" "--set controller.featureGates.replications=false" "--set controller.featureGates.connections=true"; do \
		rendered="$$(helm template test "$$tmpdir/kubocd-ctrl" $$extra)"; \
		cr_docs="$$(printf '%s\n' "$$rendered" | awk '/^---/{in_cr=0; next} /^kind:[[:space:]]*ClusterRole[[:space:]]*$$/{in_cr=1} in_cr{print}')"; \
		role_docs="$$(printf '%s\n' "$$rendered" | awk '/^---/{in_r=0; next} /^kind:[[:space:]]*Role[[:space:]]*$$/{in_r=1} in_r{print}')"; \
		if ! printf '%s\n' "$$cr_docs" | grep -Eq '^[[:space:]]*-[[:space:]]*releases[[:space:]]*$$'; then \
			echo "ERROR: Expected ClusterRole releases rule missing in kubocd-ctrl (args: $$extra)" >&2; \
			exit 1; \
		fi; \
		if printf '%s\n' "$$cr_docs" | grep -Eq '^[[:space:]]*-[[:space:]]*["'"'"']?(secrets|configmaps|configs(/.*)?|replications(/.*)?|clusterconnections(/.*)?|pods|namespaces|endpoints|endpointslices|\*)["'"'"']?[[:space:]]*$$'; then \
			echo "ERROR: Forbidden ClusterRole resource found in kubocd-ctrl (args: $$extra)" >&2; \
			exit 1; \
		fi; \
		if printf '%s\n' "$$role_docs" | grep -Eq '^[[:space:]]*-[[:space:]]*["'"'"']?(secrets|configmaps|replications(/.*)?|clusterconnections(/.*)?|pods|namespaces|endpoints|endpointslices|\*)["'"'"']?[[:space:]]*$$'; then \
			echo "ERROR: Forbidden namespaced Role resource found in kubocd-ctrl (args: $$extra)" >&2; \
			exit 1; \
		fi; \
		for ns_res in leases configs; do \
			if ! printf '%s\n' "$$role_docs" | grep -Eq "^[[:space:]]*-[[:space:]]*$${ns_res}[[:space:]]*$$"; then \
				echo "ERROR: Expected namespaced Role resource $$ns_res missing in kubocd-ctrl (args: $$extra)" >&2; \
				exit 1; \
			fi; \
		done; \
		if [ "$$extra" = "--set controller.featureGates.connections=true" ]; then \
			for conn_res in connections claims contracts clustercontracts; do \
				if ! printf '%s\n' "$$cr_docs" | grep -Eq "^[[:space:]]*-[[:space:]]*$${conn_res}[[:space:]]*$$"; then \
					echo "ERROR: Expected connections-gated resource $$conn_res missing when connections=true" >&2; \
					exit 1; \
				fi; \
			done; \
		else \
			if printf '%s\n' "$$cr_docs" | grep -Eq '^[[:space:]]*-[[:space:]]*["'"'"']?(connections(/.*)?|claims(/.*)?|contracts(/.*)?|clustercontracts(/.*)?)["'"'"']?[[:space:]]*$$'; then \
				echo "ERROR: connections-gated resource present in ClusterRole when connections is disabled (args: $$extra)" >&2; \
				exit 1; \
			fi; \
			if ! printf '%s\n' "$$rendered" | grep -q -- '--featureGates=connections=false'; then \
				echo "ERROR: Expected normalized --featureGates=connections=false when connections is disabled (args: $$extra)" >&2; \
				exit 1; \
			fi; \
		fi; \
		if printf '%s\n' "$$rendered" | grep -q 'replications='; then \
			echo "ERROR: Removed replications feature gate emitted in kubocd-ctrl args (args: $$extra)" >&2; \
			exit 1; \
		fi; \
		if printf '%s\n' "$$rendered" | grep -q 'connections=<nil>'; then \
			echo "ERROR: Null connections feature gate rendered as <nil> (args: $$extra)" >&2; \
			exit 1; \
		fi; \
	done; \
	default_ctrl="$$(helm template test "$$tmpdir/kubocd-ctrl")"; \
	if ! printf '%s\n' "$$default_ctrl" | grep -Eq '^[[:space:]]*replicas:[[:space:]]*1[[:space:]]*$$'; then \
		echo "ERROR: kubocd-ctrl default replicaCount must be 1" >&2; \
		exit 1; \
	fi; \
	if ! printf '%s\n' "$$default_ctrl" | grep -Eq '^[[:space:]]*type:[[:space:]]*Recreate[[:space:]]*$$' || ! printf '%s\n' "$$default_ctrl" | grep -Eq '^[[:space:]]*rollingUpdate:[[:space:]]*null[[:space:]]*$$'; then \
		echo "ERROR: kubocd-ctrl Deployment strategy must set type: Recreate and rollingUpdate: null" >&2; \
		exit 1; \
	fi; \
	if ! printf '%s\n' "$$default_ctrl" | grep -q -- '--leaderElect=false'; then \
		echo "ERROR: kubocd-ctrl default Deployment must pass --leaderElect=false" >&2; \
		exit 1; \
	fi; \
	zero_ctrl="$$(helm template test "$$tmpdir/kubocd-ctrl" --set controller.replicaCount=0)"; \
	if ! printf '%s\n' "$$zero_ctrl" | grep -Eq '^[[:space:]]*replicas:[[:space:]]*0[[:space:]]*$$' || ! printf '%s\n' "$$zero_ctrl" | grep -q -- '--leaderElect=false'; then \
		echo "ERROR: kubocd-ctrl replicaCount=0 must render replicas: 0 with --leaderElect=false" >&2; \
		exit 1; \
	fi; \
	for bad_repl in 2 -1; do \
		if repl_err="$$(helm template test "$$tmpdir/kubocd-ctrl" --set controller.replicaCount=$$bad_repl 2>&1)"; then \
			echo "ERROR: controller.replicaCount=$$bad_repl must fail chart rendering" >&2; \
			exit 1; \
		elif ! printf '%s\n' "$$repl_err" | grep -q 'controller.replicaCount must be 0 or 1'; then \
			echo "ERROR: controller.replicaCount=$$bad_repl failed with unexpected error: $$repl_err" >&2; \
			exit 1; \
		fi; \
	done; \
	if bogus_err="$$(helm template test "$$tmpdir/kubocd-ctrl" --set-string controller.featureGates.connections=bogus 2>&1)"; then \
		echo "ERROR: controller.featureGates.connections=bogus must fail chart rendering" >&2; \
		exit 1; \
	elif ! printf '%s\n' "$$bogus_err" | grep -q 'invalid value "bogus" for controller.featureGates.connections'; then \
		echo "ERROR: controller.featureGates.connections=bogus failed with unexpected error: $$bogus_err" >&2; \
		exit 1; \
	fi; \
	if printf '%s\n' "$$default_ctrl" | grep -q -- '--restrictPackageSources'; then \
		echo "ERROR: kubocd-ctrl default Deployment must not pass --restrictPackageSources" >&2; \
		exit 1; \
	fi; \
	if ! printf '%s\n' "$$default_ctrl" | grep -q -- '--maxServerPublishedBytes=125829120'; then \
		echo "ERROR: kubocd-ctrl default Deployment (works=200Mi) must derive --maxServerPublishedBytes=125829120" >&2; \
		exit 1; \
	fi; \
	derived_ctrl="$$(helm template test "$$tmpdir/kubocd-ctrl" --set controller.volumeSize.works=300Mi)"; \
	if ! printf '%s\n' "$$derived_ctrl" | grep -q -- '--maxServerPublishedBytes=230686720'; then \
		echo "ERROR: kubocd-ctrl works=300Mi must derive --maxServerPublishedBytes=230686720 (220 MiB)" >&2; \
		exit 1; \
	fi; \
	sec_ctrl="$$(helm template test "$$tmpdir/kubocd-ctrl" --set controller.security.restrictPackageSources=true --set controller.volumeSize.works=300Mi --set controller.maxServerPublishedBytes=209715200)"; \
	if ! printf '%s\n' "$$sec_ctrl" | grep -q -- '--restrictPackageSources=true' || ! printf '%s\n' "$$sec_ctrl" | grep -q -- '--maxServerPublishedBytes=209715200'; then \
		echo "ERROR: kubocd-ctrl must pass --restrictPackageSources=true and --maxServerPublishedBytes=209715200 when configured within works-80Mi" >&2; \
		exit 1; \
	fi; \
	if helm template test "$$tmpdir/kubocd-ctrl" --set-string controller.security.restrictPackageSources=0 | grep -q -- '--restrictPackageSources'; then \
		echo "ERROR: controller.security.restrictPackageSources=0 must not pass --restrictPackageSources" >&2; \
		exit 1; \
	fi; \
	for bad_val in "controller.security.restrictPackageSources=yes" "controller.maxServerPublishedBytes=0" "controller.maxServerPublishedBytes=12MiB" "controller.maxServerPublishedBytes=125829121" "controller.volumeSize.works=80Mi"; do \
		if val_err="$$(helm template test "$$tmpdir/kubocd-ctrl" --set-string "$$bad_val" 2>&1)"; then \
			echo "ERROR: $$bad_val must fail chart rendering" >&2; \
			exit 1; \
		elif ! printf '%s\n' "$$val_err" | grep -q "$${bad_val%%=*}"; then \
			echo "ERROR: $$bad_val failed with unexpected error: $$val_err" >&2; \
			exit 1; \
		fi; \
	done; \
	if rep_err="$$(helm template test "$$tmpdir/kubocd-ctrl" --set controller.featureGates.replications=true 2>&1)"; then \
		echo "ERROR: controller.featureGates.replications=true must fail chart rendering" >&2; \
		exit 1; \
	elif ! printf '%s\n' "$$rep_err" | grep -q 'controller.featureGates.replications was removed'; then \
		echo "ERROR: controller.featureGates.replications=true failed with unexpected error: $$rep_err" >&2; \
		exit 1; \
	fi; \
	ctx_rendered="$$(helm template test "$$tmpdir/kubocd-ctrl" --set 'contexts[0].name=shared' --set 'contexts[0].namespace=contexts' --set 'contexts[0].allowedNamespaces[0]=team-a' --set 'contexts[0].context.env=dev')"; \
	if ! printf '%s\n' "$$ctx_rendered" | grep -Eq '^[[:space:]]*allowedNamespaces:[[:space:]]*$$'; then \
		echo "ERROR: kubocd-ctrl contexts.yaml must render allowedNamespaces" >&2; \
		exit 1; \
	fi; \
	wh_rendered="$$(helm template test "$$tmpdir/kubocd-wh" --set webhook.certificateName=custom-cert --set webhook.secretName=custom-secret)"; \
	if ! printf '%s\n' "$$wh_rendered" | grep -q 'cert-manager.io/inject-ca-from: default/custom-cert'; then \
		echo "ERROR: kubocd-wh inject-ca-from annotation must reference certificateName" >&2; \
		exit 1; \
	fi; \
	printf 'webhook:\n  metrics:\n    enabled: null\n' > "$$tmpdir/null-wh-metrics.yaml"; \
	for wh_extra in "" "--set webhook.metrics.enabled=true --set webhook.metrics.secured=false" "-f $$tmpdir/null-wh-metrics.yaml"; do \
		wh_doc="$$(helm template test "$$tmpdir/kubocd-wh" $$wh_extra)"; \
		false_cnt="$$(printf '%s\n' "$$wh_doc" | grep -Ec '^[[:space:]]*automountServiceAccountToken:[[:space:]]*false[[:space:]]*$$')"; \
		if [ "$$false_cnt" -ne 2 ] || printf '%s\n' "$$wh_doc" | grep -Eq 'automountServiceAccountToken:[[:space:]]*true|<no value>'; then \
			echo "ERROR: kubocd-wh must set automountServiceAccountToken: false on ServiceAccount and Deployment (args: $$wh_extra)" >&2; \
			exit 1; \
		fi; \
	done; \
	wh_sec="$$(helm template test "$$tmpdir/kubocd-wh" --set webhook.metrics.enabled=true --set webhook.metrics.secured=true)"; \
	true_cnt="$$(printf '%s\n' "$$wh_sec" | grep -Ec '^[[:space:]]*automountServiceAccountToken:[[:space:]]*true[[:space:]]*$$')"; \
	if [ "$$true_cnt" -ne 2 ] || printf '%s\n' "$$wh_sec" | grep -Eq 'automountServiceAccountToken:[[:space:]]*false'; then \
		echo "ERROR: kubocd-wh must set automountServiceAccountToken: true on ServiceAccount and Deployment when secured metrics are enabled" >&2; \
		exit 1; \
	fi; \
	echo "verify-charts passed: helm lint, helm template, RBAC, strategy, and SA token checks succeeded."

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
# directive in go.mod and invoked through `go tool ...` — no separate version
# variables are needed here. Kustomize is the one of the PATH.
#
# setup-envtest is installed in $(LOCALBIN) on demand, at the pinned release tag
# below (ENVTEST_VERSION, kept in sync with .devcontainer/Dockerfile), and
# pre-cached in the Devcontainer.
#
# govulncheck is the other exception: it runs through `go run` at the version
# below, outside of go.mod, so that its dependencies stay out of the module
# graph of KuboCD.
GOVULNCHECK_VERSION ?= v1.9.0
#
# ENVTEST_VERSION pins the exact setup-envtest release tag (no floating branch).
ENVTEST_VERSION ?= v0.25.2
#ENVTEST_K8S_VERSION is the version of Kubernetes to use for setting up ENVTEST binaries (i.e. 1.31)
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

# Note: Golangci-lint is managed natively via the tool directive of go.mod.
# No local bin install rules needed.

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
