# KuboCD RBAC Matrix and Zero-Secrets Verification

This document specifies every Kubernetes RBAC permission required by `kubocd-ctrl` and `kubocd-wh` in `v0.6.0`, explains
why each grant exists, proves zero `Secret` and zero `ConfigMap` access, and provides a recommended least-privilege
tenant RBAC profile.

## 1. Zero `Secret` and Zero `ConfigMap` Verification

In `v0.6.0`, `config/rbac/role.yaml` (generated from Go `+kubebuilder:rbac` markers) and
`helm/kubocd-ctrl/templates/rbac.yaml` converge to the exact same permission set:

- **`kubocd-ctrl` `ClusterRole`**: exactly **55** `(apiGroup, resource, verb)` tuples
- **`kubocd-ctrl` namespaced `Role`** (installation namespace only): exactly **3** tuples (`coordination.k8s.io/leases`)
- **`kubocd-wh` `ClusterRole`**: **0** tuples (`rules: []`)
- **Forbidden resources across all charts and generated manifests**: **0** rules on `secrets`, `configmaps`,
  `replications`, `replications/status`, `clusterconnections`, `clusterconnections/status`, `pods`, and `namespaces`

### Reproducible Verification Commands

```bash
# 1. Verify generated controller RBAC contains zero forbidden resources
grep -E 'secrets|configmaps|replications|clusterconnections|pods|namespaces' config/rbac/role.yaml
# Expected: no output (exit code 1)

# 2. Lint and render both Helm charts and verify controller RBAC rules
make verify-charts
# Expected: "verify-charts passed: helm lint, helm template, and RBAC checks succeeded."

# 3. Verify live cluster authorization against the controller ServiceAccount
# Replace 'kubocd' and 'kubocd-ctrl-controller' with your install namespace and '<release>-controller' SA.
# Check both --all-namespaces (ClusterRoleBindings) and -n kubocd (any stray namespaced RoleBindings).
for scope in "--all-namespaces" "-n kubocd"; do
  for res in secrets configmaps replications.kubocd.kubotal.io clusterconnections.kubocd.kubotal.io pods namespaces; do
    for verb in get list watch create update patch delete; do
      printf '%-16s %-40s %-7s -> ' "$scope" "$res" "$verb"
      kubectl auth can-i "$verb" "$res" $scope \
        --as=system:serviceaccount:kubocd:kubocd-ctrl-controller
    done
  done
done
# Expected: "no" on every line
```

Automated regression coverage is also enforced in `go test ./...` by `TestControllerChartExactRBAC`,
`TestGeneratedControllerRBACMatchesChart`, and `TestControllerChartAuthorization` (which executes live `envtest`
`SubjectAccessReview` queries across all verbs, including `deletecollection`, `bind`, `escalate`, and `impersonate`).

## 2. `kubocd-ctrl` Main `ClusterRole` Matrix (55 Tuples)

Role name: `<clusterRoleName>` in `helm/kubocd-ctrl` (`manager-role` in `config/rbac/role.yaml`).

| API Group                  | Resource / Subresource    | Verbs                                               | Tuples | Scope    | Justification and Code Reference                                                                                                                                                                                                                                 |
| -------------------------- | ------------------------- | --------------------------------------------------- | ------ | -------- | ---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `kubocd.kubotal.io`        | `releases`                | `get`, `list`, `watch`, `update`                    | 4      | Cluster  | Watch and reconcile `Release` objects across namespaces. `update` is used exclusively to add and remove `kubocd.kubotal.io/finalizer` (`internal/controller/release_controller.go`, `release_deletion.go`). Never creates or deletes Releases.                   |
| `kubocd.kubotal.io`        | `releases/finalizers`     | `update`                                            | 1      | Cluster  | Required on clusters enforcing `OwnerReferencesPermissionEnforcement` when managing Release finalizers (`release_controller.go`).                                                                                                                                |
| `kubocd.kubotal.io`        | `releases/status`         | `update`                                            | 1      | Cluster  | Write `Release.status` phase, `observedGeneration`, `Ready` condition, and observed child states (`release_controller.go`).                                                                                                                                      |
| `kubocd.kubotal.io`        | `contexts`                | `get`, `list`, `watch`                              | 3      | Cluster  | Read `Context` objects referenced by `Release`, `Config`, or parent `Context` chains (`context_controller.go`, `release_helpers.go`). Read-only on spec.                                                                                                         |
| `kubocd.kubotal.io`        | `contexts/status`         | `update`                                            | 1      | Cluster  | Write merged parent context and `READY`/`ERROR` phase to `Context.status` (`context_controller.go`).                                                                                                                                                             |
| `kubocd.kubotal.io`        | `configs`                 | `get`, `list`, `watch`                              | 3      | Cluster* | Load platform `Config` resources from `MY_POD_NAMESPACE` (`config_controller.go`, `configstore.go`). Read-only. (*Currently cluster-scoped for watch. Scoping watches and RBAC strictly to the installation namespace is planned as a follow-up hardening item.) |
| `kubocd.kubotal.io`        | `contracts`               | `get`, `list`, `watch`                              | 3      | Cluster  | Read namespaced `Contract` schemas for `Connection`/`Claim` validation and live cross-namespace shadow detection (`contract_controller.go`, `connection_controller.go`). Read-only on spec.                                                                      |
| `kubocd.kubotal.io`        | `contracts/status`        | `patch`                                             | 1      | Cluster  | Write schema validation status (`READY`/`ERROR`) on `Contract` (`contract_controller.go`).                                                                                                                                                                       |
| `kubocd.kubotal.io`        | `clustercontracts`        | `get`, `list`, `watch`                              | 3      | Cluster  | Read platform-defined `ClusterContract` schemas (`clustercontract_controller.go`, `connection_controller.go`). Read-only on spec.                                                                                                                                |
| `kubocd.kubotal.io`        | `clustercontracts/status` | `patch`                                             | 1      | Cluster  | Write schema validation status on `ClusterContract` (`clustercontract_controller.go`).                                                                                                                                                                           |
| `kubocd.kubotal.io`        | `connections`             | `get`, `list`, `watch`, `create`, `patch`, `delete` | 6      | Cluster  | Manage owned output `Connection` objects in `Release.metadata.namespace`, synchronize `allowedNamespaces` grants, watch input `Connection`s, and delete owned orphans (`connection_controller.go`, `release_outputconnection.go`, `release_deletion.go`).        |
| `kubocd.kubotal.io`        | `connections/status`      | `patch`                                             | 1      | Cluster  | Write validation phase, `observedGeneration`, and contract metadata on `Connection` (`connection_controller.go`).                                                                                                                                                |
| `kubocd.kubotal.io`        | `claims`                  | `get`, `list`, `watch`, `create`, `patch`, `delete` | 6      | Cluster  | Manage owned `Claim` objects in `Release.metadata.namespace` and clean up owned orphans (`release_claims.go`, `claim_controller.go`, `release_deletion.go`).                                                                                                     |
| `kubocd.kubotal.io`        | `claims/status`           | `patch`                                             | 1      | Cluster  | Bind same-namespace `Claim` objects targeting an existing `Connection` (`claim_controller.go`).                                                                                                                                                                  |
| `source.toolkit.fluxcd.io` | `ocirepositories`         | `get`, `list`, `watch`, `create`, `patch`, `delete` | 6      | Cluster  | Manage owned Flux `OCIRepository` (`kcd-<release>`) in `Release.metadata.namespace`, including ordered deletion (`release_ocirepository.go`, `release_deletion.go`).                                                                                             |
| `source.toolkit.fluxcd.io` | `helmrepositories`        | `get`, `list`, `watch`, `create`, `patch`, `delete` | 6      | Cluster  | Manage owned Flux `HelmRepository` (`kcd-<release>`) in `Release.metadata.namespace`, including recreation on package revision change and ordered deletion (`release_helmrepository.go`, `release_deletion.go`).                                                 |
| `helm.toolkit.fluxcd.io`   | `helmreleases`            | `get`, `list`, `watch`, `create`, `patch`, `delete` | 6      | Cluster  | Manage owned Flux `HelmRelease` per enabled module in `Release.metadata.namespace`, including ordered deletion (`release_helmrelease.go`, `release_deletion.go`).                                                                                                |
| `""` (core)                | `events`                  | `create`, `patch`                                   | 2      | Cluster  | Emit Kubernetes `Normal` and `Warning` events on reconciled objects (`release_controller.go`).                                                                                                                                                                   |

Total: **55 tuples**.

## 3. `kubocd-ctrl` Namespaced Leader-Election `Role` (3 Tuples)

Role name: `<clusterRoleName>-leader-election` in `.Release.Namespace` (`leader-election-role` in
`config/rbac/role.yaml`).

| API Group             | Resource | Verbs                     | Tuples | Scope                                  | Justification                                                                                                                                    |
| --------------------- | -------- | ------------------------- | ------ | -------------------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------ |
| `coordination.k8s.io` | `leases` | `get`, `create`, `update` | 3      | Namespaced (`.Release.Namespace` only) | Controller manager leader election (`26cd80d1.kubocd.kubotal.io`, `cmd/kubocd/cmd/controller.go`). Zero access to Leases in any other namespace. |

## 4. `kubocd-wh` Main `ClusterRole` Matrix (0 Tuples)

Role name: `<webhook-clusterRoleName>` in `helm/kubocd-wh`.

| API Group | Resource | Verbs       | Tuples | Scope   | Justification                                                                                                                           |
| --------- | -------- | ----------- | ------ | ------- | --------------------------------------------------------------------------------------------------------------------------------------- |
| _(none)_  | _(none)_ | `rules: []` | 0      | Cluster | `kubocd-wh` runs stateless `DELETE`-only validation webhooks on `releases` and `contexts` and requires zero Kubernetes API permissions. |

## 5. Optional Secured Metrics RBAC (`kubocd-ctrl` and `kubocd-wh`)

Metrics are disabled by default (`metrics.enabled: false`). The following roles are created **only** when both
`metrics.enabled: true` and `metrics.secured: true` are set:

| Role                                    | Subject                                                                                          | API Group / URL         | Resource               | Verbs    | Justification                                                               |
| --------------------------------------- | ------------------------------------------------------------------------------------------------ | ----------------------- | ---------------------- | -------- | --------------------------------------------------------------------------- |
| `<role>-metrics-auth` (`ClusterRole`)   | Controller or Webhook SA                                                                         | `authentication.k8s.io` | `tokenreviews`         | `create` | Validate Bearer tokens presented to `:8443/metrics`.                        |
| `<role>-metrics-auth` (`ClusterRole`)   | Controller or Webhook SA                                                                         | `authorization.k8s.io`  | `subjectaccessreviews` | `create` | Verify scraper authorization for `get /metrics`.                            |
| `<role>-metrics-reader` (`ClusterRole`) | Optional `prometheusServiceAccount` (bound only when both `name` and `namespace` are configured) | nonResourceURL          | `/metrics`             | `get`    | Grant Prometheus scraper read access to the authenticated metrics endpoint. |

## 6. Explicitly Denied and Removed Permissions

| API Group                                              | Resource / Verb                                                                    | Status in `v0.6.0`    | Notes                                                                                                                                      |
| ------------------------------------------------------ | ---------------------------------------------------------------------------------- | --------------------- | ------------------------------------------------------------------------------------------------------------------------------------------ |
| `""` (core)                                            | `secrets`                                                                          | **Denied (0 grants)** | Removed with `Replication`. Kubelet mounts TLS certificate Secrets locally when enabled without granting API `secrets` RBAC to the pod SA. |
| `""` (core)                                            | `configmaps`                                                                       | **Denied (0 grants)** | Removed with `Replication` and `Package.conditions`.                                                                                       |
| `kubocd.kubotal.io`                                    | `replications`, `replications/status`, `replications/finalizers`                   | **Denied (0 grants)** | CRD and controller removed in `v0.6.0`.                                                                                                    |
| `kubocd.kubotal.io`                                    | `clusterconnections`, `clusterconnections/status`, `clusterconnections/finalizers` | **Denied (0 grants)** | CRD and controller removed in `v0.6.0`.                                                                                                    |
| `""` (core)                                            | `pods`, `nodes`, `namespaces`, `serviceaccounts`, `services`                       | **Denied (0 grants)** | Never needed by `kubocd-ctrl` or `kubocd-wh`.                                                                                              |
| `apps`                                                 | `deployments`, `daemonsets`, `statefulsets`                                        | **Denied (0 grants)** | Workloads are deployed by Flux under the tenant deployer SA.                                                                               |
| `rbac.authorization.k8s.io`                            | `*`                                                                                | **Denied (0 grants)** | KuboCD never reads or mutates RBAC objects.                                                                                                |
| `admissionregistration.k8s.io`, `apiextensions.k8s.io` | `*`                                                                                | **Denied (0 grants)** | CRDs and webhook configs are installed by platform admins via Helm.                                                                        |
| `coordination.k8s.io`                                  | `leases` outside install namespace                                                 | **Denied (0 grants)** | Strictly scoped to `.Release.Namespace` via namespaced `Role`.                                                                             |
| Any group                                              | `deletecollection`, `bind`, `escalate`, `impersonate`                              | **Denied (0 grants)** | Verified denied by `TestControllerChartAuthorization`.                                                                                     |

## 7. Recommended Tenant RBAC Profile

Bind `kubocd-tenant-editor` **exclusively via a namespace-scoped `RoleBinding`** in each tenant namespace.

> **Important**: Granting `create` or `update` on `Release` in namespace `N` grants full deployment authority inside
> namespace `N` equivalent to creating a Flux `HelmRelease` in `N`. Never grant tenants write permissions on any
> `*/status` subresource, on `configs` in the controller namespace, or on `clustercontracts`.

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: kubocd-tenant-editor
rules:
  - apiGroups:
      - kubocd.kubotal.io
    resources:
      - releases
      - contexts
      - connections
      - contracts
      - claims
    verbs:
      - get
      - list
      - watch
      - create
      - update
      - patch
      - delete
  - apiGroups:
      - source.toolkit.fluxcd.io
    resources:
      - ocirepositories
      - helmrepositories
    verbs:
      - get
      - list
      - watch
  - apiGroups:
      - helm.toolkit.fluxcd.io
    resources:
      - helmreleases
    verbs:
      - get
      - list
      - watch
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: kubocd-clustercontract-viewer
rules:
  - apiGroups:
      - kubocd.kubotal.io
    resources:
      - clustercontracts
    verbs:
      - get
      - list
      - watch
```

Example binding for tenant `team-a`:

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: team-a-kubocd-editor
  namespace: team-a
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: kubocd-tenant-editor
subjects:
  - kind: Group
    name: team-a-developers
    apiGroup: rbac.authorization.k8s.io
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: team-a-clustercontract-viewer
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: kubocd-clustercontract-viewer
subjects:
  - kind: Group
    name: team-a-developers
    apiGroup: rbac.authorization.k8s.io
```
