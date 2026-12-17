# ANSSI Container and Kubernetes Hardening Traceability Matrix (`v0.6.0`)

## 1. Reference Baselines and Scope

This matrix does not rely on a Kubernetes-specific ANSSI benchmark. It maps the KuboCD `v0.6.0` control plane
(`kubocd-ctrl`, `kubocd-wh`, `kubocd` CLI, and official Helm charts) against ANSSI's official container runtime and
system hardening publications ([cyber.gouv.fr](https://cyber.gouv.fr/)), paired with the Kubernetes-specific frameworks
enforced in CI:

1. **ANSSI _Recommandations de sécurité relatives au déploiement de conteneurs Docker_**
   ([official ANSSI guide](https://messervices.cyber.gouv.fr/guides/recommandations-de-securite-relatives-au-deploiement-de-conteneurs-docker))
   for Linux container runtime isolation: non-root execution, dropping all Linux capabilities, `no_new_privs`
   (`allowPrivilegeEscalation: false`), `seccomp` system call filtering, read-only root filesystems, cgroup
   CPU/memory/storage limits, and absence of privileged containers or container-runtime socket mounts.
2. **ANSSI _Guide d'hygiène informatique_**
   ([official ANSSI guide](https://messervices.cyber.gouv.fr/guides/guide-dhygiene-informatique)) for least-privilege
   access control, network segmentation, cryptographic verification of software origin and integrity, minimal attack
   surface, patch/vulnerability management, and credential/log hygiene.
3. **NSA/CISA Kubernetes Hardening Guide** (`nsa` framework in Kubescape) and **CIS Kubernetes Benchmark**
   (`cis-v1.12.0` framework in Kubescape) for Kubernetes-specific RBAC scoping, `ServiceAccount` token mounting,
   distroless/minimal workload images, image digest pinning, multi-tenant namespace/admission boundaries, and
   `NetworkPolicy` enforcement, evaluated automatically by `make verify-kubescape` alongside `make verify-trivy`,
   `make vulncheck`, and `make verify-scorecard`.

**Scope disclaimer**: This matrix documents technical alignment of the KuboCD software and Helm charts. It does not
constitute an ANSSI qualification or certification, and manifest-level chart scans do not establish compliance of the
underlying Kubernetes control plane, worker nodes, etcd storage, or CNI plugin, which remain platform-operator
responsibilities (see [Multi-Tenant Trust Model](trust-model.md) Section 3).

---

## 2. Architectural Qualifications and Explicit Exceptions

1. **Zero Application-API `Secret` and `ConfigMap` RBAC vs TLS Volume Mounts**: Neither `kubocd-ctrl` nor `kubocd-wh`
   holds any Kubernetes API RBAC permission (`get`, `list`, `watch`, `create`, `update`, `patch`, `delete`) on `secrets`
   or `configmaps`, and neither binary contains code that queries `Secret` or `ConfigMap` objects over the Kubernetes
   API (see [RBAC Matrix](rbac-matrix.md)). Kubelet still mounts dedicated TLS certificate `Secret`s as read-only pod
   volumes (`webhook-certs` on `kubocd-wh`, and `metrics-certs` when `metrics.enabled: true`) so the webhook and metrics
   HTTPS listeners can serve TLS 1.2+ certificates rotated by `certwatcher`.
2. **ServiceAccount Token Mounting**:
   - `kubocd-wh` sets `automountServiceAccountToken: false` on both its `ServiceAccount` and `Deployment` by default.
   - `kubocd-ctrl` sets `automountServiceAccountToken: false` on its `ServiceAccount` (preventing implicit token
     inheritance by other pods) and explicitly sets `automountServiceAccountToken: true` on the controller `Deployment`
     PodSpec because the operator must authenticate to `kube-apiserver`.
3. **Optional Secured Metrics Exception (`metrics.enabled: true` and `metrics.secured: true`)**: Metrics are disabled by
   default (`metrics.enabled: false`). Enabling secured metrics on `kubocd-wh` mounts the webhook ServiceAccount token,
   binds `<role>-metrics-auth` (`tokenreviews` and `subjectaccessreviews` `create`), opens ingress TCP `8443`, and omits
   the `Egress` policy type on the webhook `NetworkPolicy` so the pod can reach `kube-apiserver` for Bearer token
   verification.
4. **OpenShift and Operator `podSecurityContext` Compatibility**: Both charts enforce `runAsNonRoot: true`,
   `seccompProfile.type: RuntimeDefault`, `readOnlyRootFilesystem: true`, `allowPrivilegeEscalation: false`, and
   `capabilities.drop: ["ALL"]` without hardcoding `runAsUser`, `runAsGroup`, `fsGroup`, or `seLinuxOptions` in YAML.
   The distroless image defaults to UID/GID `65532:65532` while remaining compatible with OpenShift `restricted-v2`
   random UID/SELinux assignment and operator `podSecurityContext` overrides.
5. **Internal HTTP Chart Server Residual Risk (Until Stage 2 `K14`)**: `kubocd-ctrl` serves verified chart archives and
   locally rebuilt `index.yaml` over cluster-internal plaintext HTTP on port `9090`, isolated by `NetworkPolicy` to Flux
   `source-controller` (when an enforcing CNI is active). Chart contents are not confidential between teams sharing a
   cluster (see [Multi-Tenant Trust Model](trust-model.md) Section 4.1).
6. **Private vs Public Supply-Chain Signing Mode**: While repository visibility is non-public, releases disable BuildKit
   provenance metadata (`--provenance=false` so private Git repository URLs are never embedded into pushed OCI
   manifests) and sign OCI image/chart digests and `checksums.txt` with `COSIGN_PRIVATE_KEY` and `--tlog-upload=false`
   (attaching `cosign.pub` to the release or verifying against a pinned `COSIGN_PUBLIC_KEY` variable, with zero
   disclosure to public Rekor). When `repository.visibility == 'public'`, releases enable `--provenance=mode=max`,
   keyless Sigstore OIDC signing, public Rekor transparency logging, and GitHub SLSA build provenance attestations
   (`actions/attest-build-provenance`).

---

## 3. Control Traceability Table

| Reference Baseline and Thematic Domain                                                                                                     | Control Objective                                                                              | Responsibility                          | KuboCD `v0.6.0` Implementation and Verification                                                                                                                                                                                                                                                                                                                                                                                                                                                                        |
| ------------------------------------------------------------------------------------------------------------------------------------------ | ---------------------------------------------------------------------------------------------- | --------------------------------------- | ---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| **ANSSI _Guide d'hygiène informatique_** (Least-privilege access control) + **NSA/CISA** & **CIS Kubernetes** (RBAC scoping, no wildcards) | Eliminate wildcard grants, cluster-admin bindings, and unused cross-namespace permissions      | **KuboCD Native**                       | `kubocd-ctrl` defaults to 30 `ClusterRole` tuples (48 when `connections: true`) plus 6 installation-namespace `Role` tuples (`leases`, `configs`). `kubocd-wh` has `rules: []` (0 permissions). Zero `*`, `secrets`, `configmaps`, `pods`, `namespaces`, `bind`, `escalate`, or `impersonate` grants. Verified by `make verify-charts` and [RBAC Matrix](rbac-matrix.md).                                                                                                                                              |
| **NSA/CISA Kubernetes Hardening Guide** & **CIS Kubernetes** (`ServiceAccount` token mounting)                                             | Mount `ServiceAccount` tokens only in pods that call `kube-apiserver`                          | **KuboCD Native**                       | `ServiceAccount` objects in both charts set `automountServiceAccountToken: false`. `kubocd-wh` PodSpec defaults to `false` (unless secured metrics are enabled), while `kubocd-ctrl` PodSpec explicitly opts in (`true`). Verified by `make verify-charts` and `make verify-kubescape`.                                                                                                                                                                                                                                |
| **ANSSI _Guide d'hygiène informatique_** (Environment separation) + **NSA/CISA** (Multi-tenant namespace boundaries & admission)           | Confine tenant deployments and cross-namespace references to authorized namespaces             | **Shared (KuboCD + Operator)**          | `Replication`, `ClusterConnection`, `Package.conditions`, and multi-namespace packages removed. `Connection`, `Context`, `Release.spec.outputAllowedNamespaces`, `Claim`, and `RoleStore` are private/same-namespace by default, and `PopulateHelmRelease` locks chart source and `targetNamespace`. Operators must enable Flux `--no-cross-namespace-refs=true`, `--default-service-account`, per-namespace deployer `RoleBinding`s, and optional `ValidatingAdmissionPolicy` ([Trust Model](trust-model.md) Sec. 3). |
| **ANSSI Docker Guide** (Non-root user, drop all Linux capabilities, `no_new_privs`, read-only rootfs, no runtime socket) + **NSA/CISA**    | Harden container Linux execution context against container breakout and privilege escalation   | **KuboCD Native**                       | Distroless `static:nonroot` (`USER 65532:65532`, no shell or package manager), `runAsNonRoot: true`, `allowPrivilegeEscalation: false`, `readOnlyRootFilesystem: true`, `capabilities.drop: ["ALL"]`, and zero host/socket mounts. Compatible with Kubernetes PSA `restricted` (`extraNamespaces[].labels` supported). Verified by `make verify-trivy` and `make verify-kubescape`.                                                                                                                                    |
| **ANSSI Docker Guide** (Kernel syscall filtering via `seccomp`) + **CIS Kubernetes** (`RuntimeDefault` seccomp profile)                    | Restrict container system calls using `RuntimeDefault` seccomp profile                         | **KuboCD Native**                       | `podSecurityContext.seccompProfile.type: RuntimeDefault` enabled by default on both `kubocd-ctrl` and `kubocd-wh`. Verified by `make verify-kubescape`.                                                                                                                                                                                                                                                                                                                                                                |
| **ANSSI Docker Guide** (Cgroup CPU, memory, and storage quotas) + **NSA/CISA** (Pod resource requests and limits)                          | Prevent node exhaustion and pod eviction from unbounded CPU, memory, or ephemeral disk usage   | **KuboCD Native**                       | Explicit CPU/memory requests and limits on both deployments, bounded `emptyDir` `sizeLimit` (`works: 200Mi` paired with derived `--maxServerPublishedBytes = works - 80 MiB`, `tmp: 100Mi`), zero writable volumes on `kubocd-wh`, bounded 2-tier template rendering, and closed `kuboschema` compilation.                                                                                                                                                                                                             |
| **ANSSI Docker Guide** (Host isolation of sensitive workloads) + **NSA/CISA** (Control-plane node separation)                              | Isolate administrative controllers from untrusted tenant worker nodes                          | **Shared (KuboCD + Operator)**          | Both charts default to `deployInControlPlane: true` (control-plane `nodeSelector` and `NoSchedule` toleration). Operators must taint/isolate control-plane or system nodes from tenant pods.                                                                                                                                                                                                                                                                                                                           |
| **ANSSI _Guide d'hygiène informatique_** & **ANSSI Docker Guide** (Network segmentation) + **NSA/CISA** & **CIS** (`NetworkPolicy`)        | Restrict pod ingress and egress paths on an enforcing CNI                                      | **Shared (KuboCD + Operator)**          | `kubocd-ctrl` restricts chart-server ingress (`9090`) to Flux `source-controller` (operator egress sample in [Trust Model](trust-model.md) Sec. 3.5). `kubocd-wh` restricts ingress to TCP `9443` (plus `8443` when metrics enabled) and sets `egress: []` by default when secured metrics are off. Operators must run a `NetworkPolicy`-enforcing CNI.                                                                                                                                                                |
| **ANSSI _Guide d'hygiène informatique_** (Cryptographic protection of administration flows) + **NSA/CISA** (Control-plane TLS)             | Authenticate and encrypt admission and observability traffic                                   | **KuboCD Native (Stage 2 for `:9090`)** | `kubocd-wh` serves TLS 1.2+ (`:9443`) with `certwatcher` rotation and `DELETE`-only rules. Optional metrics (`:8443`) default to HTTPS + `TokenReview`/`SubjectAccessReview`. Internal HTTP chart serving (`:9090`) remains a documented non-confidential residual risk until Stage 2 OCI chart artifacts (`K14`).                                                                                                                                                                                                     |
| **ANSSI _Guide d'hygiène informatique_** (Software origin verification, minimal surface, patching) + **NSA/CISA** & **CIS**                | Minimize runtime attack surface, pin build dependencies, sign artifacts, and scan continuously | **Shared (KuboCD + Operator)**          | Split Go binaries (`kubocd` CLI excluded from `exec/kubocd` server image, and pure-Go `index.yaml` drops Helm/ORAS/Git/WASM from `/kubocd-controller`), `@sha256:`-pinned build/scanner images and 40-char Action SHAs (`hack/check-build-pins.sh`), optional Helm `image.digest` pinning, atomic draft-to-publish immutable releases (`F19`) that refuse to sign or SLSA-attest pre-existing unbuilt remote OCI tags, SPDX SBOMs + Cosign signatures (`make verify-supplychain`), `--restrictPackageSources` allowlist, `make vulncheck`, and `make verify-trivy`. Repository admins must enforce a GitHub Tag Protection Ruleset locking `refs/tags/v*` to admins alongside protected `environment: release`. |
| **ANSSI _Guide d'hygiène informatique_** (Log hygiene and credential protection) + **NSA/CISA** (Audit and secret protection)              | Prevent credential leakage in Kubernetes status, events, and CLI logs                          | **KuboCD Native**                       | `Release.spec.debug.dumpContext`/`dumpParameters` disabled by default (`--allowDebugDumps=false`, scrubbing stale status dumps), sanitized static wait/Flux/schema diagnostics, URL credential stripping/redaction in `kubocd package`, and `0600` `helm-error.log` isolation in `kubocd render`.                                                                                                                                                                                                                      |
