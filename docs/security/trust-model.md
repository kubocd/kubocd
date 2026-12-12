# KuboCD Multi-Tenant Trust Model

This document defines the security boundaries enforced by KuboCD `v0.6.0`, the mandatory Kubernetes and Flux
prerequisites required on a shared multi-tenant cluster, and the explicit non-goals and residual risks operators must
account for.

## 1. Core Architecture and Separation of Responsibilities

KuboCD does not deploy Kubernetes workloads directly. It renders KuboCD packages into GitOps deployment resources
(`OCIRepository`, `HelmRepository`, and `HelmRelease` for Flux) inside the `Release`'s own namespace, and delegates
actual chart installation and upgrade execution to the underlying GitOps controller.

This design rests on a strict separation of responsibilities:

1. **KuboCD locks 100% of its own control-plane surface**: Everything `kubocd-ctrl` reads, validates, stores, or
   generates using its own `ClusterRole` is isolated by namespace and private by default.
2. **KuboCD acts as a clean pass-through to Flux (and future Argo CD drivers)** for Helm deployment targeting and
   execution policy, rather than duplicating a policy engine inside KuboCD.

```text
+-----------------------------------------------------------------------------+
| Platform Control Plane Zone (Platform Administrators Only)                  |
|                                                                             |
|  Namespace: kubocd                    Namespace: flux-system                |
|  - kubocd-ctrl (0 Secrets/ConfigMaps) - source-controller                   |
|  - kubocd-wh   (DELETE-only, 0 RBAC)  - helm-controller                     |
|  - Config      (MY_POD_NAMESPACE)       --no-cross-namespace-refs=true      |
|                                         --default-service-account=<sa>      |
|  Cluster-Scoped (Read-Only for Tenants):                                    |
|  - ClusterContract (platform schema definitions, no secrets)                |
+------------------------------------+----------------------------------------+
                                     |
        KuboCD renders & writes      |      Flux reconciles under
        strictly in Release NS       |      tenant deployer SA
                                     v
+-----------------------------------+ +---------------------------------------+
| Tenant Namespace: team-a          | | Tenant Namespace: team-b              |
| - Release, Context, Contract      | | - Release, Context, Contract          |
| - Connection, Claim               | | - Connection, Claim                   |
| - Owned OCIRepository             | | - Owned OCIRepository                 |
| - Owned HelmRepository            | | - Owned HelmRepository                |
| - Owned HelmRelease               | | - Owned HelmRelease                   |
| - SA: tenant-deployer (Role only) | | - SA: tenant-deployer (Role only)     |
|                                   | |                                       |
| Cross-ns reads ONLY via explicit  | | Denied cross-ns targets return        |
| Connection/Context allowedNamespaces| | uniform NotFound-equivalent status  |
+-----------------------------------+ +---------------------------------------+
```

## 2. Guarantees Enforced by KuboCD (`v0.6.0`)

### 2.1 Zero `Secret` and Zero `ConfigMap` Access

- `Replication` and `Package.conditions` were completely removed in `v0.6.0`.
- Neither `kubocd-ctrl` nor `kubocd-wh` holds any Kubernetes RBAC grant on core `secrets` or `configmaps` (verified
  across both `config/rbac/role.yaml` and `helm/kubocd-ctrl`).
- `kubocd-ctrl` contains zero Go code paths that read, list, watch, create, update, or delete Kubernetes `Secret` or
  `ConfigMap` objects.
- **Scope clarification**: Zero Secrets RBAC means KuboCD controllers hold no direct Kubernetes API access to `Secret`
  or `ConfigMap` resources. It does **not** make inline `Connection.spec.values`, `Release.status`, rendered
  `HelmRelease.spec.values`, or OCI package artifacts confidential. Runtime credentials must be stored in same-namespace
  Kubernetes `Secret`s and referenced by workloads or Flux `valuesFrom` rather than embedded inline.

### 2.2 Private-by-Default `Connection` Isolation (`Connection.spec.allowedNamespaces`)

- `ClusterConnection` was completely removed in `v0.6.0`. Every `Connection` is namespaced.
- When `Connection.spec.allowedNamespaces` is omitted or empty, the `Connection` is strictly private to its own
  namespace.
- `allowedNamespaces` accepts only exact Kubernetes DNS-1123 namespace names (`+listType=set`, maximum 256 entries, zero
  wildcards, zero globs, zero label selectors). Both the CRD OpenAPI schema and `Connection.AllowsNamespace()` enforce
  validation, failing closed if any entry is invalid even under a stale CRD.
- Cross-namespace consumption requires explicit addressing:
  - `schema.parameters` and `schema.context` (`type: connectionRef`) use `<namespace>/<name>`, always authorized against
    **`Release.metadata.namespace`** even when the reference comes from a shared `Context`.
  - `Package.inputs[].connectionRef` uses the structured `{namespace, name}` form only (`/` is rejected in `name`).
  - Cross-namespace `inputs[].releaseRef` and cross-namespace contract-only discovery are rejected.
- **Live `ClusterContract` integrity**: For any cross-namespace `Connection`, after `AllowsNamespace` succeeds, KuboCD
  requires `Connection.IsReady()` (`Phase == READY` and `ObservedGeneration == Generation`), resolves the live contract
  via `findContract` requiring a `ClusterContract` (blocking shadowing by a provider-local `Contract`), and validates
  current `spec.values` against the live `ClusterContract` schema.
- **Uniform denial parity**: `AllowsNamespace` runs before checking `spec.contract`, `ContractKind`, `Phase`, or
  `values`. Unauthorized and nonexistent cross-namespace `Connection` targets produce identical `WAIT_ICNX` phase,
  `Ready: False` condition, `status.message` (`input#<N>: Waiting for connection '<namespace>:<name>'`), and
  deduplicated `MissingConnections` events (and denied optional inputs behave identically to absent optional inputs).
  Note that Kubernetes informer watches can still trigger internal reconciliations when a watched target object mutates,
  so KuboCD guarantees response-content and status parity rather than timing-channel immunity.

### 2.3 Release-Authorized Managed Outputs (`Release.spec.outputAllowedNamespaces`)

- A KuboCD package cannot authorize cross-namespace sharing of its output `Connection`s. Only the `Release` owner can
  grant cross-namespace access through `Release.spec.outputAllowedNamespaces` (default private). Unknown output keys in
  `outputAllowedNamespaces` fail fatally after package rendering.
- Early grant synchronization (`syncOwnedOutputConnectionGrants`) runs before deletion handling, `Suspended`, duration
  validation, and `WAIT_*` checks so shrinking or removing a grant patches owned `Connection`s even when a `Release` is
  terminating (`DELETING`), suspended, or failing. Invalid grant entries (or maps exceeding 64 entries) fail closed by
  resetting the owned `Connection`'s `allowedNamespaces` to `nil` (private). Manual edits to a managed `Connection`'s
  `allowedNamespaces` trigger reconciliation and are reverted.
- Strict ownership checks (`metav1.IsControlledBy`, UID-keyed indexing, and UID preconditions on patches and deletes)
  prevent a `Release` from adopting, overwriting, or deleting a foreign or unowned `Connection` or `Claim`.
- **Untrusted package limit**: `Release.spec.outputAllowedNamespaces` prevents an untrusted OCI package from opening an
  outbound cross-namespace `Connection` grant on its own. It does not make an untrusted package blind to data passed
  into it, because templates receive `.Parameters`, `.Context`, and `.Inputs` during rendering and generated Helm
  manifests execute with the tenant deployer `ServiceAccount`'s permissions.

### 2.4 Private-by-Default `Context` Isolation (`Context.spec.allowedNamespaces`)

- `Context` objects are private to their own namespace unless `Context.spec.allowedNamespaces` explicitly lists the
  consumer namespace.
- Authorization is enforced in both `Release` context merging (`ComputeContext`, which explicitly exempts
  platform-configured `Config.spec.defaultContexts`) and `Context` inheritance (`ContextReconciler` `spec.parents` and
  `parentCycle` traversal), returning uniform `not found or not accessible` errors on unauthorized cross-namespace
  targets.
- **Transitive re-sharing**: A child `Context` writes the merged values of its authorized parents into its own
  `status.context`. Granting `allowedNamespaces` to a consumer namespace therefore lets that namespace copy or re-share
  the merged data through its own child `Context`s or `Release`s.
- **Revocation cleanup**: When a parent `Context` revokes a consumer namespace from `spec.allowedNamespaces`, the child
  `Context` reconciles to `ERROR` and clears `status.context` (`nil`), preventing stale merged parent data from
  remaining in the child's status.

### 2.5 Namespace-Scoped `Claim` and `RoleStore`

- `Claim` objects bind exclusively to ready `Connection`s (`IsReady()`) in the same namespace, with strict RFC 1123
  subdomain validation on `Claim.spec.target.connection` and `Claim.status.connection`.
- `RoleStore` matches `Release` roles strictly within `requester.Namespace` by default. Cross-namespace role
  dependencies are satisfied only by platform-declared `Config.spec.clusterRoles` or Releases in admin-configured
  `Config.spec.trustedRoleNamespaces` (empty by default).

### 2.6 Single-Namespace Packages and Chart Source Integrity Lock

- Multi-namespace packages are rejected: every module in a KuboCD package must render `targetNamespace` equal to the
  Release's effective `targetNamespace` (defaulted to `Release.metadata.namespace`).
- After merging all `specPatch` layers (`Config`, `OnFailureStrategy`, `Package`, and `Release.spec.moduleOverrides`)
  and decoding the concrete `fluxv2.HelmReleaseSpec`, KuboCD enforces:
  - `spec.TargetNamespace` equals the Release's effective `targetNamespace` (or is empty when effective
    `targetNamespace` equals `Release.metadata.namespace`), preventing any `specPatch` from splitting modules across
    namespaces or bypassing Section 3.7's `ValidatingAdmissionPolicy`
  - `spec.ChartRef == nil`
  - `spec.Chart != nil`
  - `spec.Chart.Spec.SourceRef.Kind == "HelmRepository"`
  - `spec.Chart.Spec.SourceRef.Name == "kcd-<release>"`
  - `spec.Chart.Spec.SourceRef.Namespace` is empty or equals `Release.metadata.namespace`
  - `spec.Chart.Spec.SourceRef.APIVersion` is empty or equals `source.toolkit.fluxcd.io/v1`
  - `spec.Chart.Spec.Chart` and `spec.Chart.Spec.Version` match the verified package chart
- Violations fail fatally (`NamespaceBoundary`) without writing the `HelmRelease`.
- **Helm manifest boundary**: `PopulateHelmRelease` locks `HelmRelease.spec.targetNamespace`, whereas Helm chart
  templates and `postRenderers` can still emit Kubernetes manifests with hardcoded `metadata.namespace` values (or
  cluster-scoped resources). Enforcement of applied manifest namespaces relies on the Flux deployer `ServiceAccount`'s
  namespace-scoped Kubernetes RBAC (Section 3.2).

### 2.7 Pass-Through Delegation to Flux and Argo CD

- `Release.spec.targetNamespace` (defaulted to `Release.metadata.namespace`) is passed through to
  `HelmRelease.spec.targetNamespace`.
- Helm deployment fields in `specPatch` (`storageNamespace`, `serviceAccountName`, `dependsOn`, `kubeConfig` including
  `secretRef` and `configMapRef`, `valuesFrom`, `postRenderers`, and `install.createNamespace`) are passed through to
  Flux (or future Argo CD drivers).
- `kubocd-wh` remains a stateless `DELETE`-only validating webhook (protecting `Release` and `Context` deletion without
  blocking `CREATE`/`UPDATE` operations or finalizer cleanup).

## 3. Mandatory Shared-Cluster Prerequisites

On a multi-tenant cluster, namespace isolation during Helm deployment is enforced by Kubernetes and Flux (or Argo CD).
Every prerequisite below is mandatory before granting tenants write access to KuboCD `Release` resources.

### 3.1 Flux Multi-Tenancy Lockdown Flags

Configure Flux `helm-controller` (and `kustomize-controller` if used) with **both** `--no-cross-namespace-refs=true` and
`--default-service-account=<tenant-deployer>`, and enable `--no-cross-namespace-refs=true` on `notification-controller`
and any installed Flux image controllers (note that `source-controller` does not accept `--no-cross-namespace-refs`):

```yaml
apiVersion: apps/v1
kind: Deployment
metadata:
  name: helm-controller
  namespace: flux-system
spec:
  template:
    spec:
      containers:
        - name: manager
          args:
            - --events-addr=http://notification-controller.$(RUNTIME_NAMESPACE).svc.cluster.local./
            - --watch-all-namespaces=true
            - --log-level=info
            - --log-encoding=json
            - --enable-leader-election
            - --no-cross-namespace-refs=true
            - --default-service-account=tenant-deployer
```

Why both flags are mandatory:

- Without `--default-service-account`, any `HelmRelease` that omits `spec.serviceAccountName` runs under
  `helm-controller`'s own cluster-privileged `ServiceAccount`. Combining `--default-service-account=<tenant-deployer>`
  with a namespace-scoped `RoleBinding` (Section 3.2) is what confines Helm deployments to the tenant's namespace and
  causes cross-namespace `targetNamespace` or `storageNamespace` attempts to fail with Kubernetes RBAC `Forbidden`.
- Without `--no-cross-namespace-refs`, a `HelmRelease` can reference cross-namespace `sourceRef`, `chartRef`, or
  `dependsOn` targets (in Flux, `valuesFrom` is already same-namespace).

For Argo CD deployments, enforce equivalent namespace and cluster destination restrictions using Argo CD `AppProject`
policies (`destinations`, `sourceRepos`, and resource allowlists).

### 3.2 Dedicated Namespace-Scoped Deployer ServiceAccount per Tenant

Provision the configured default deployer `ServiceAccount` (for example, `tenant-deployer`) in each tenant namespace and
bind it **strictly via a namespace-scoped `RoleBinding`** (never a `ClusterRoleBinding`) granting only the workload
permissions permitted for that tenant.

### 3.3 No Privileged Identities or Remote Kubeconfigs in Tenant Namespaces

Do not place any cluster-privileged `ServiceAccount`, cluster-admin kubeconfig `Secret`, or remote-cluster
workload-identity `ConfigMap` inside a tenant namespace.

Because KuboCD passes `serviceAccountName` and `kubeConfig` (`secretRef` and `configMapRef`) through to Flux, any
credential present inside a tenant's own namespace is reachable by Flux when reconciling `HelmRelease`s in that
namespace. If remote-cluster kubeconfig `Secret`s or workload-identity `ConfigMap`s are intentionally placed in a tenant
namespace, the effective deployment boundary becomes `(destination cluster, namespace)` and equivalent controls must be
applied on the remote cluster.

### 3.4 Restricted Pod Security Admission (PSA)

Enforce Kubernetes Pod Security Standards on every tenant namespace (for example,
`pod-security.kubernetes.io/enforce: restricted` or a platform-approved policy) so Helm-deployed workloads cannot
escalate to host or node privileges.

### 3.5 Enforcing CNI for NetworkPolicies

Run a CNI plugin that enforces Kubernetes `NetworkPolicy` objects and keep `networkPolicies.enabled: true` (the
`kubocd-ctrl` chart default) so Flux `source-controller` and the internal chart server port (`9090`) remain isolated.

### 3.6 Strict Platform vs Tenant Kubernetes RBAC Boundary

| Responsibility                                                 | Platform Administrators | Tenant Teams (Namespace `RoleBinding` Only)                |
| -------------------------------------------------------------- | ----------------------- | ---------------------------------------------------------- |
| `kubocd` namespace (`Config`, controller, webhook, TLS certs)  | Full control            | No access                                                  |
| `flux-system` namespace (Flux controllers)                     | Full control            | No access                                                  |
| `ClusterContract` (cluster-scoped)                             | Full control            | Read-only (`get`, `list`, `watch`)                         |
| `Namespace` lifecycle and deployer SA `RoleBinding`s           | Full control            | No write access                                            |
| Shared platform `Context` namespaces                           | Full control            | Read-only (or via `defaultContexts` / `allowedNamespaces`) |
| Tenant `Release`, `Context`, `Connection`, `Contract`, `Claim` | Audit / break-glass     | CRUD on spec in own namespace only (never `*/status`)      |
| Tenant `OCIRepository`, `HelmRepository`, `HelmRelease`        | Audit / break-glass     | Read-only (`get`, `list`, `watch`) in own namespace        |

See [RBAC Matrix](rbac-matrix.md) for a ready-to-apply `kubocd-tenant-editor` `ClusterRole` template.

### 3.7 Optional Admission Policy: Reject Cross-Namespace `Release.spec.targetNamespace`

Because `Release.spec.targetNamespace` passes through to Flux (allowing single-tenant or Argo CD workflows to target
managed namespaces when permitted by Flux/Argo CD), multi-tenant Flux operators who also want immediate API-server
rejection of `Release.spec.targetNamespace != metadata.namespace` can apply this native Kubernetes
`ValidatingAdmissionPolicy`:

```yaml
apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingAdmissionPolicy
metadata:
  name: kubocd-release-same-namespace
spec:
  failurePolicy: Fail
  matchConstraints:
    resourceRules:
      - apiGroups: ["kubocd.kubotal.io"]
        apiVersions: ["v1alpha1"]
        operations: ["CREATE", "UPDATE"]
        resources: ["releases"]
  validations:
    - expression: >-
        !has(object.spec) || !has(object.spec.targetNamespace) || object.spec.targetNamespace == '' ||
        object.spec.targetNamespace == object.metadata.namespace || (request.operation == 'UPDATE' &&
        has(object.metadata.deletionTimestamp) && has(oldObject.spec) && object.spec == oldObject.spec)
      message: "Release spec.targetNamespace must be empty or match metadata.namespace"
---
apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingAdmissionPolicyBinding
metadata:
  name: kubocd-release-same-namespace
spec:
  policyName: kubocd-release-same-namespace
  validationActions: ["Deny"]
  matchResources:
    namespaceSelector:
      matchExpressions:
        - key: kubocd.kubotal.io/allow-cross-namespace-target
          operator: DoesNotExist
```

The deletion-time branch preserves finalizer cleanup for pre-existing cross-namespace Releases while blocking any `spec`
mutation during termination. The `DoesNotExist` selector enforces the policy fail-closed on every namespace by default
unless a platform administrator explicitly labels a namespace with `kubocd.kubotal.io/allow-cross-namespace-target`.

## 4. Explicit Non-Goals and Accepted Residual Risks

1. **Internal HTTP Chart Server Non-Confidentiality**: Until digest-pinned OCI chart artifacts replace the internal HTTP
   chart server in a future milestone, `kubocd-ctrl` serves extracted chart archives over plaintext cluster-internal
   HTTP under predictable per-Release paths (`/hr/<namespace>/<release>/...`, with directory listing disabled). **Helm
   chart contents MUST NOT be treated as confidential between teams sharing a cluster**, and secrets must never be
   embedded inside chart archives. Required operational mitigations today: keep `networkPolicies.enabled: true` on an
   enforcing CNI (admitting only Flux `source-controller` to port `9090`) and restrict `flux-system` pod/exec access to
   platform administrators.
2. **Eventual Revocation and Out-of-Band Credential Rotation**: Revoking a namespace from
   `Connection.spec.allowedNamespaces`, `Release.spec.outputAllowedNamespaces`, or `Context.spec.allowedNamespaces`
   takes effect **eventually after reconciliation** (informer caches and in-flight reconciliations can finish).
   Already-deployed Flux `HelmRelease`s retain previously rendered values until updated or deleted. Operators must
   rotate underlying backing-service credentials out-of-band after revoking access.
3. **Namespace Name Reuse**: `allowedNamespaces` authorizes by exact namespace name. Before deleting a tenant namespace
   and reassigning its name to another team, platform administrators must remove that namespace name from all
   `Connection.spec.allowedNamespaces`, `Context.spec.allowedNamespaces`, `Release.spec.outputAllowedNamespaces`, and
   `Config.spec.trustedRoleNamespaces` entries.
4. **`ClusterContract` Semantics**: `ClusterContract` is a platform-controlled schema definition (which may declare
   schema `default` values merged during validation) and must not contain secrets. Schema conformity validates structure
   only and does not authenticate or establish trust in the provider.
5. **`Config.spec.specPatch` Is Not a Security Policy**: `Release.spec.moduleOverrides[].specPatch` merges after
   `Config.spec.specPatch`. Mandatory deployment security controls must be enforced by Flux flags, Kubernetes RBAC, Pod
   Security Admission, or `ValidatingAdmissionPolicy`, not `Config.spec.specPatch`.
6. **`Release.spec.createNamespace` Compatibility Field**: `Release.spec.createNamespace` remains accepted for
   compatibility (not as a security boundary). Under a hardened namespace-scoped Flux deployer `ServiceAccount`,
   namespace creation is rejected by the Kubernetes API server.
7. **Intentional Removal of Unenumerated Global `ClusterConnection` Discovery**: With `ClusterConnection` removed,
   cross-namespace connection discovery by contract name alone is no longer supported. Consumers must address shared
   `Connection`s explicitly by namespace and name, and providers must opt in via `allowedNamespaces`.
8. **`kubocd render` Live Cross-Namespace `contracts` Read Requirement**: Running `kubocd render` against live
   cross-namespace `Connection`s performs the same live `ClusterContract` shadow-check (`findContract`) as the
   controller. This requires caller `get` permission on `contracts` in the provider namespace (in addition to
   `clustercontracts` and the `Connection`). Users without provider-namespace `contracts` read access should render
   against offline connection fixtures instead.
9. **Package Catalog Allowlisting and CLI Trust Contract**: KuboCD provides `Config.spec.packageRedirects`, Flux OCI
   signature verification (`spec.package.verify`), and default refusal of direct `insecure: true` OCI sources. Enforcing
   an organization-wide allowlist of approved OCI registries or packages is a platform admission-policy responsibility.
   The `kubocd` CLI executes with the caller's local and kubeconfig permissions and treats local package manifests as
   trusted input.
