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
2. **KuboCD delegates workload authorization to Kubernetes RBAC via optional uniform execution identity pinning**:
   In Open Mode (`--executionIdentity=""`), KuboCD acts as a 100% pass-through to Flux (and future Argo CD drivers). In
   Multi-Tenant Mode (`--executionIdentity=<deployer-sa>`), KuboCD uniformly pins `HelmRelease.spec.serviceAccountName`
   across every namespace while keeping workload placement and Helm options as clean pass-throughs enforced natively by
   Kubernetes RBAC on `<namespace>/<deployer-sa>`.

```text
+-----------------------------------------------------------------------------+
| Platform Control Plane Zone (Platform Administrators Only)                  |
|                                                                             |
|  Namespace: kubocd                      Namespace: flux-system              |
|  - kubocd-ctrl (30 ClusterRole,         - source-controller                 |
|    0 Secrets/ConfigMaps,                - helm-controller                   |
|    --executionIdentity=kubocd-deployer)   (stock install, optional          |
|  - kubocd-wh   (DELETE-only, 0 RBAC,      --default-service-account &       |
|                 no SA token default)      --no-cross-namespace-refs)        |
|  - Config      (MY_POD_NAMESPACE Role and cache only)                       |
|  - SA: kubocd-deployer (ClusterRoleBinding for platform-wide releases)      |
|  Cluster-Scoped (Read-Only for Tenants):                                    |
|  - ClusterContract (platform schema definitions, no secrets)                |
+------------------------------------+----------------------------------------+
                                     |
    KuboCD renders & pins uniform    |   Flux reconciles strictly under
    serviceAccountName in Release NS |   <namespace>/kubocd-deployer SA
                                     v
+-----------------------------------+ +---------------------------------------+
| Tenant Namespace: team-a          | | Tenant Namespace: team-b              |
| - Release, Context                | | - Release, Context                    |
| - Connection, Claim               | | - Connection, Claim                   |
| - Owned OCIRepository (generic)   | | - Owned OCIRepository (generic)       |
| - Owned HelmRepository            | | - Owned HelmRepository                |
| - Owned HelmRelease               | | - Owned HelmRelease                   |
| - SA: kubocd-deployer (Role only) | | - SA: kubocd-deployer (Role only)     |
|                                   | |                                       |
| Cross-ns reads ONLY via explicit  | | Denied cross-ns targets return        |
| Connection/Context allowlist      | | uniform NotFound-equivalent status    |
+-----------------------------------+ +---------------------------------------+
```

## 2. Guarantees Enforced by KuboCD (`v0.6.0`)

### 2.1 Zero `Secret`, Zero `ConfigMap`, and Least-Privilege Scoped RBAC

- `Replication` and `Package.conditions` were completely removed in `v0.6.0`.
- Neither `kubocd-ctrl` nor `kubocd-wh` holds any Kubernetes RBAC grant on core `secrets`, `configmaps`, `pods`,
  `namespaces`, `endpoints`, or `discovery.k8s.io/endpointslices` (verified across both `config/rbac/role.yaml` and
  `helm/kubocd-ctrl`).
- `kubocd-ctrl` contains zero Go code paths that read, list, watch, create, update, or delete Kubernetes `Secret` or
  `ConfigMap` objects.
- `kubocd-ctrl` scopes `Config` informers and RBAC strictly to `MY_POD_NAMESPACE` (`Cache.ByObject` plus namespaced
  `Role/<clusterRoleName>-config`), so a `Config` created in a tenant namespace triggers zero reconciliations and cannot
  invalidate the package cache.
- When `controller.featureGates.connections` is `false` (default), `helm/kubocd-ctrl` omits all 18 `connections`,
  `claims`, and `clustercontracts` permission tuples (leaving **30** `ClusterRole` tuples), and the
  controller skips those indexers, watches, reconcilers, and deletion listings, failing closed
  (`ConnectionsGateDisabled`) before any API call if a package or `Release` references connection features.
- `kubocd-ctrl` sets `automountServiceAccountToken: false` on its `ServiceAccount` and explicitly sets
  `automountServiceAccountToken: true` on the controller `Deployment` PodSpec.
- `kubocd-wh` (`/kubocd-webhook`) runs as a standalone TLS 1.2+ server (`--webhookBindAddress`, default `:9443`) with
  live `certwatcher` hot-reload, bounded request body (`4 MiB`) and HTTP read/write/idle timeouts (`5s/15s/15s/15s`),
  and `automountServiceAccountToken: false` on its `ServiceAccount` (mounting a token on the `Deployment` PodSpec and
  calling `ctrl.GetConfig()` only when `webhook.metrics.enabled && webhook.metrics.secured`).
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
- **Live `ClusterContract` integrity**: Every `Connection` requires an existing `READY` `ClusterContract` (even when
  `spec.values` is empty). For any cross-namespace `Connection`, after `AllowsNamespace` succeeds, KuboCD requires
  `Connection.IsReady()` (`Phase == READY` and `ObservedGeneration == Generation`), resolves the live `ClusterContract`
  via `findContract`, and validates current `spec.values` against the live `ClusterContract` schema.
- **Uniform denial parity**: `AllowsNamespace` runs before checking `spec.contract`, `ContractKind`, `Phase`, or
  `values`. Unauthorized and nonexistent cross-namespace `Connection` targets produce identical `WAIT_ICNX` phase,
  `Ready: False` condition, static `status.message` (`input#<N>: waiting for connection`), and deduplicated
  `MissingConnections` events (and denied optional inputs behave identically to absent optional inputs). Note that
  Kubernetes informer watches can still trigger internal reconciliations when a watched target object mutates, so KuboCD
  guarantees response-content and status parity rather than timing-channel immunity.

### 2.3 Release-Authorized Managed Outputs (`Release.spec.outputAllowedNamespaces`)

- A KuboCD package cannot authorize cross-namespace sharing of its output `Connection`s. Only the `Release` owner can
  grant cross-namespace access through `Release.spec.outputAllowedNamespaces` (default private). Unknown output keys in
  `outputAllowedNamespaces` fail fatally after package rendering.
- Early shrink-only grant synchronization (`syncOwnedOutputConnectionGrants`) runs before deletion handling, `Suspended`,
  duration validation, and `WAIT_*` checks so revoking a namespace or reverting a manually widened `Connection` grant
  takes effect immediately even when a `Release` is terminating (`DELETING`), suspended, or failing. New namespace grants
  are never widened early on stale `spec.values` and take effect atomically alongside updated values in
  `handleOutputConnection`. Invalid grant entries (or maps exceeding 64 entries) fail closed by resetting the owned
  `Connection`'s `allowedNamespaces` to `nil` (private).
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
  targets. After authorization succeeds, consumers require `Context.IsReady()` (`Phase == READY`, not terminating, and
  `status.observedGeneration == metadata.generation`) so a `Context` edited to add `allowedNamespaces` while scrubbing
  private values cannot serve stale prior-generation `status.context` data before `ContextReconciler` refreshes it.
- **Transitive re-sharing**: A child `Context` writes the merged values of its authorized parents into its own
  `status.context`. Granting `allowedNamespaces` to a consumer namespace therefore lets that namespace copy or re-share
  the merged data through its own child `Context`s or `Release`s.
- **Revocation cleanup**: When a parent `Context` revokes a consumer namespace from `spec.allowedNamespaces`, the child
  `Context` reconciles to `ERROR` and clears `status.context` (`nil`), preventing stale merged parent data from
  remaining in the child's status.
- **Bounded parent graphs**: `Context` parent traversal accepts at most `32` ancestors in depth and `256` nodes. A
  parent cycle puts the `Context` in `ERROR` fatally (not retried until `spec.parents` or a watched parent changes),
  whereas an exceeded depth or node limit or a transient read failure on an ancestor puts the `Context` in `ERROR` and
  is retried so fixing the parent graph recovers without editing the child.

### 2.5 Namespace-Scoped `Claim` and `RoleStore`

- `Claim` objects bind exclusively to ready `Connection`s (`IsReady()`) in the same namespace, with strict RFC 1123
  subdomain validation on `Claim.spec.target.connection` and `Claim.status.connection`.
- `RoleStore` matches `Release` roles strictly within `requester.Namespace` by default. Cross-namespace role
  dependencies are satisfied only by platform-declared `Config.spec.clusterRoles` or Releases in admin-configured
  `Config.spec.trustedRoleNamespaces` (empty by default). A lookup costs `O(1)` in the requester namespace and
  `O(|trustedRoleNamespaces|)` across namespaces.

### 2.6 Single-Namespace Packages and Chart Source Integrity Lock

- Multi-namespace packages are rejected: every module in a KuboCD package must render `targetNamespace` equal to the
  Release's effective `targetNamespace` (defaulted to `Release.metadata.namespace`).
- After merging all `specPatch` layers (`Config`, `OnFailureStrategy`, `Package`, and `Release.spec.moduleOverrides`)
  and decoding the concrete `fluxv2.HelmReleaseSpec`, KuboCD enforces:
  - `spec.TargetNamespace` equals the Release's effective `targetNamespace` (or is empty when effective
    `targetNamespace` equals `Release.metadata.namespace`), preventing any `specPatch` from splitting modules across
    namespaces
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
  namespace-scoped Kubernetes RBAC (Section 3.1).

### 2.7 Uniform Execution Identity Pinning and Pass-Through Delegation

KuboCD supports two explicit operating modes controlled by `--executionIdentity` (Helm chart value
`controller.security.executionIdentity`, also available offline via `kubocd render --executionIdentity`):

- **Open Mode (`controller.security.executionIdentity: ""`, default)**:
  - Designed for single-team, sandbox, and dedicated clusters with zero per-namespace `ServiceAccount` setup.
  - `Release.spec.targetNamespace` (defaulted to `Release.metadata.namespace`) and all Helm deployment fields in
    `specPatch` (`releaseName`, `storageNamespace`, `serviceAccountName`, `dependsOn`, `kubeConfig`, `valuesFrom`,
    `postRenderers`, `install.createNamespace`, and `install.crds`) pass straight through to Flux (or future Argo CD
    drivers), while generated `OCIRepository`, `HelmRepository`, and `HelmRelease` reconcile intervals enforce a `30s`
    minimum floor.
- **Multi-Tenant Mode (`controller.security.executionIdentity: "<deployer-sa>"`)**:
  - **Uniform identity across all namespaces with zero exemption list**: KuboCD stamps
    `HelmRelease.spec.serviceAccountName: <deployer-sa>` uniformly on every managed `HelmRelease` in every namespace,
    with no exemption list in `Config`. Authorization is expressed solely through standard Kubernetes RBAC: the platform
    namespace `<kubocd-ns>/<deployer-sa>` is bound via `ClusterRoleBinding` (for platform-wide releases), while each
    tenant namespace `<tenant-ns>/<deployer-sa>` is bound strictly via a namespace-scoped `RoleBinding` (created by the
    external project provisioner). If `<tenant-ns>/<deployer-sa>` is missing, Flux fails closed (`Forbidden`) without
    falling back to `helm-controller`'s `cluster-admin` identity.
  - **Post-decode invariants on typed `HelmReleaseSpec`**: After merging all `specPatch` layers and decoding
    `fluxv2.HelmReleaseSpec`, KuboCD enforces:
    - `spec.ServiceAccountName == <deployer-sa>` (stamping `<deployer-sa>` when unset or empty, and rejecting any
      `specPatch` override to a different `ServiceAccount`)
    - `spec.KubeConfig == nil` (blocking both remote-cluster `secretRef` targets and `configMapRef` workload-identity
      fallbacks to `helm-controller`'s own `ServiceAccount`)
    - Every `spec.DependsOn[]` entry has `Namespace` empty or equal to `Release.metadata.namespace` (blocking
      cross-namespace dependency references, including Flux `readyExpr` CEL reads across namespaces)
  - **`OCIRepository` source boundary**: When `--executionIdentity` is set and no segment-bounded
    `Config.spec.packageRedirects` entry (Section 2.9) matches the package URL, `Release.spec.package.provider` must be
    empty or `generic` (preventing ambient cloud workload IAM authentication such as `aws`, `azure`, or `gcp` in Flux
    `source-controller`), and any pre-existing owned `OCIRepository` using a disallowed unredirected provider is patched
    to `spec.suspend: true` (including upon redirect revocation) before failing closed. Same-namespace
    `serviceAccountName` (`imagePullSecrets`), `*SecretRef`, and `HelmRelease.spec.valuesFrom` remain pass-throughs
    within the tenant namespace confidentiality boundary (Section 3.3).
  - **Early live-migration guard**: On every reconciliation (including deletion), KuboCD inspects controlled
    `HelmRelease`s in the `Release` namespace before advancing `OCIRepository` or `HelmRepository` or deleting
    children. If a pre-existing controlled `HelmRelease` carries `spec.chartRef != nil`, a non-companion
    `spec.chart.spec.sourceRef` (not targeting the `Release`'s own same-namespace `HelmRepository` `kcd-<release>`), or
    (with `--executionIdentity` active) `spec.kubeConfig != nil`, KuboCD patches it to `spec.suspend: true` in place
    (stopping Flux reconciliation without redirecting remote workloads onto the local cluster or silently skipping
    `helm uninstall` on a suspended `HelmRelease`), continues re-pinning any sibling compliant local-cluster
    `HelmRelease`s, and fails closed (including holding `Release` deletion) until an administrator inspects, uninstalls
    its target Helm release manually if needed (as Flux skips `helm uninstall` on suspended `HelmRelease`s), and deletes
    the offending `HelmRelease` (`kubectl -n <ns> delete helmrelease <name>`). With `--executionIdentity` active, for
    every other pre-existing controlled `HelmRelease` with a missing or divergent `spec.serviceAccountName` or
    cross-namespace `spec.dependsOn` entries, KuboCD patches `spec.serviceAccountName` to `<deployer-sa>` and strips
    cross-namespace `dependsOn` entries immediately (and re-verifies live `APIReader` state with `UID` and
    `ResourceVersion` preconditions before every orphan or child `Delete`), even when `Release.spec.suspended` is `true`
    or package template rendering fails.
  - **Clean pass-through for workload placement and Helm lifecycle fields**: Placement and workload options
    (`targetNamespace`, `releaseName`, `storageNamespace`, `install.createNamespace`, `install.crds`, `upgrade.crds`,
    and `postRenderers`) remain clean pass-throughs enforced natively by Kubernetes RBAC on `<namespace>/<deployer-sa>`
    (and Argo CD `AppProject` policies). Note that Flux `helm-controller` resolves `HelmRelease.spec.valuesFrom` using
    its own `ServiceAccount` (scoped strictly to the `Release`'s own namespace by Flux's local reference schema), so a
    `Release` author or package `specPatch` can read `Secret`s and `ConfigMap`s within the `Release`'s own namespace
    regardless of `<deployer-sa>`'s `Secret` permissions (Section 3.3).
- `kubocd-wh` remains a stateless `DELETE`-only validating webhook (protecting `Release` and `Context` deletion without
  blocking `CREATE`/`UPDATE` operations or finalizer cleanup). For `Release` resources with `spec.protected` unset,
  `ValidateDelete` requires `status.observedGeneration == metadata.generation`,
  `status.protectedGeneration == metadata.generation`, and `status.printProtected == "-"` on the initial delete
  admission (and admits repeated `DELETE` requests idempotently once `metadata.deletionTimestamp` is already set). If a
  tenant sets
  `spec.protected: true` (or points a `Release` at an unloadable package before protection calculation completes), an
  administrator decommissioning the namespace can patch `spec.protected: false` on the blocking resource before
  deleting it.

### 2.8 Verified Chart Publishing, Bounded Rendering, and Diagnostic Hygiene

- **Private staging and locally rebuilt `index.yaml`**: Untrusted OCI package archives extract into a private staging
  folder (`0700`) and validate `original.yaml`, `status.yaml`, and every module `.tgz` `Chart.yaml` `(name, version)`
  before `HelmRepository` creation. KuboCD computes SHA-256 digests and generates `index.yaml` locally with strictly
  relative local chart filenames in `index.yaml` `urls`, serves charts strictly under `/hr/<ns>/<release>/<digest>/`,
  keeps package metadata in unserved `/meta/`, and prunes superseded digests only after `HelmRepository` switches to the
  new URL.
- **Bounded chart storage**: Publication is serialized. Before publishing a new digest, KuboCD prunes unserved
  reclaimable digests of the Release, then requires all concurrent bytes in `/works/server/hr` and `/works/server/meta`
  (including files retained on disk during atomic replacement) plus the incoming publication to stay within
  `--maxServerPublishedBytes`, returning a recoverable `ChartStorageLimit` otherwise. `helm/kubocd-ctrl` derives
  `--maxServerPublishedBytes` automatically as `controller.volumeSize.works` minus `80 MiB` (`120 MiB` / `125829120`
  bytes for the default `200Mi` `works` `emptyDir`), reserving up to `60 MiB` for peak transient staging (`20 MiB` archive
  plus `40 MiB` extracted content) and `20 MiB` of filesystem headroom to prevent pod eviction, and fails chart rendering when `works` is `80Mi` or smaller or when an explicit
  `controller.maxServerPublishedBytes` exceeds `works` minus `80 MiB`.
- **Single-replica chart server default**: Until digest-pinned OCI chart artifacts replace the internal HTTP server,
  `helm/kubocd-ctrl` defaults to `controller.replicaCount: 1` with `strategy: { type: Recreate, rollingUpdate: null }`,
  fails chart rendering when `replicaCount` is outside `0..1` (while allowing `replicaCount: 0`), refuses
  `--leaderElect=true` with an active chart server unless `--allowLeaderElectWithChartServer` is explicitly passed, and
  keeps zero `pods`, `endpoints`, or `endpointslices` RBAC everywhere.
- **Closed JSON Schema compilation**: Every schema compiles through a single constructor backed by a closed loader (zero
  network or file access). Local `$ref` values starting with `#/` resolve with the same JSON Reference semantics as the
  validator (including canonical percent-encoded pointers such as `#/definitions/a%20b`), within `1024` expansions and `10000`
  expanded nodes. Cyclic references (including `$ref: "#"`), external `$ref`, `$recursiveRef`, `$dynamicRef`, unknown
  `$schema` URIs, and `$id`/`id` values that could re-anchor a reference are rejected. KuboCD markers (`x-kubocd-*`,
  `connectionRef`, `claim`) are not allowed on or under a `$ref`-bearing schema object or inside a referenced subtree.
- **Two template tiers without user-defined templates**: `Release.spec.parameters` and package templates both reject
  `define`, `template`, `block`, `break`, and `continue` at parse time.
  - **`Release.spec.parameters` (tenant input)**: Each string leaf (at most `64 KiB`) is parsed against a loop-free,
    container-free profile. `range` is rejected, only allowlisted functions and the builtins `and`, `or`, `not`, `eq`,
    `ne`, `lt`, `le`, `gt`, `ge`, `len`, and `index` are accepted (`html`, `js`, and `urlquery` are not), container and
    parsing functions (`set`, `dict`, `list`, `append`, `prepend`, `concat`, `fromYaml`, `fromJson`, `split*`, `until`,
    `untilStep`, `seq`, `sortAlpha`, `uniq`, `compact`, `omit`, `without`, `regexMatch`, `regexReplaceAll`,
    `semverCompare`, `deepEqual`, `has`, `dig`) are unavailable, and `print`, `println`, `printf`, `quote`, `join`, and
    the math and numeric conversion functions (`add`, `add1`, `sub`, `mul`, `div`, `mod`, `max`, `min`, `divf`, `mulf`,
    `atoi`, `int`, `int64`, `float64`) accept scalar values only (`printf` rejects `[n]` argument indexes and `*` width
    or precision, and string arguments count against the scan budget). Every derived string (`repeat` included) is
    capped at `1 MiB`. One state per Release bounds all leaves and connection reference defaults together: `4 MiB` of
    output, `1024` evaluations, `1024` non-literal function and comparison operands, and `16 MiB` each of allocated and
    scanned bytes. Leaf keys are never templated, and rendered leaves are never parsed again as YAML or JSON.
  - **Package templates (packager input)**: Each package enforces `templateHeader <= 64 KiB`, `usage <= 64` entries,
    `modules <= 128` entries, and cumulative parsed template size `<= 4 MiB`. Each render is capped at `50,000` steps, counting every action and every `range` iteration (fatal). A `5s`
    wall-clock deadline aborts CPU-bound renders fatally so they cannot spin the controller workqueue, while genuine `resolveDNS` lookup timeouts remain retryable when enabled. When enabled
    via `--allowDNSLookups=true`, `resolveDNS` validates RFC-1123 hostnames or IP literals (`<= 253` bytes), caps lookups to
    `16` per render pass within a `3s` lookup timeout and the `5s` render deadline, and carries a post-execution deadline
    check (note that enabling `--allowDNSLookups=true` permits packager templates to query CoreDNS, including
    cross-namespace service names or external domains if egress is open). All allocating Tier 2 string, formatting,
    parsing, and container functions share a `32 MiB` retained-bytes budget per render, and every output action is
    size-checked for cycles, shared subtrees, depth, and the `4 MiB` output limit before Go formats the value. Intrinsic
    caps apply to `repeat`, `until`, `seq`, `indent`, `set`, `uniq`, `toYaml`, `toJson`, `html`, `js`, `urlquery`, and
    regular expressions in both templates and JSON Schemas (at most `4096` bytes, `16` Unicode property classes, and
    `600` compiled instructions, with `format: "regex"` rejected, schema validation work capped across `$ref`-expanded
    `pattern`, `propertyNames`, and `patternProperties`, and Tier 2 `regexMatch`/`regexReplaceAll` work charged against
    the per-render step budget). Packages remain trusted packager input: shared clusters must restrict them to approved
    sources (Section 2.9).
- **Ordered orphan cleanup and disabled-by-default debug dumps**: Removed and disabled package modules are uninstalled
  in reverse `dependsOn` order under strict controller ownership (`IsControlledBy` + UID preconditions). Status debug
  dumps (`Release.spec.debug.dumpContext` and `dumpParameters`) are disabled unless the platform enables
  `--allowDebugDumps` (emitting `DebugDumpsDisabled`, scrubbing stale status dumps at the start of reconciliation, and
  withholding verbatim `fail`/`required` output from untrusted `Release.spec.parameters` leaves).
  `Release.status.message` and event messages are globally length-capped, and wait messages
  (`Waiting for a required role dependency to be ready`, `input#<N>: waiting for connection`) avoid echoing rendered or
  private identifiers.
- **CLI diagnostics and fetch limits**: `kubocd render` accepts `--restrictPackageSources` (default `false`) to enforce
  `Config.spec.allowedPackageSources` and `--executionIdentity` (default `""`) to validate multi-tenant execution
  identity invariants during preview, caps Helm output (`64 MiB` stdout, `4 MiB` stderr, cancelling Helm
  on overflow), and never prints raw Helm failure output, which can quote resolved values. It writes Helm stderr to a
  `0600` `helm-error.log` beside `manifests.yaml` in the `0700` module output directory and prints one sanitized line
  pointing to it. In `kubocd package`, `helm dependency update` runs as a local CLI subprocess with empty isolated
  `HOME` and `HELM_*` directories (preventing inheritance of host `repositories.yaml` and `registry.json` aliases and
  credentials), a `2`-minute timeout, `4 KiB` of redacted error diagnostics, and a post-download `256 MiB` `charts/`
  size check (repository index and chart downloads are not stream-capped in real time during subprocess execution until
  native Go dependency resolution replaces the Helm CLI subprocess in a future milestone). Git chart sources use shallow
  single-branch clones (a full clone only when a raw commit SHA requires it) bounded at `256 MiB` per HTTP(S) response
  and `5` minutes (non-HTTP Git transports are bounded by the `5`-minute timeout), and the temporary clone is deleted
  after the chart is extracted.

### 2.9 Segment-Bounded Package Redirects and Optional Package Source Allowlist (`--restrictPackageSources`)

- In all deployment modes (Open Mode and Multi-Tenant Mode), `Config.spec.packageRedirects` matches `oldPrefix` strictly
  on an OCI repository or tag segment boundary (`/` anywhere, `:` after the repository path, or exact `repo:tag`
  equality once a tag `:` is already present in `oldPrefix`), preventing look-alike hosts, ports, sibling repository
  names, or partial tag prefixes without a trailing `:` from inheriting administrative redirect settings or cloud
  workload identity providers. Because an empty `oldPrefix: ""` acts as a catch-all redirect matching every package
  source, platform administrators should only set `oldPrefix: ""` when redirecting all traffic to a dedicated mirror
  (`newPrefix != ""`).
- In all deployment modes (regardless of `--restrictPackageSources`), registry authorities for which Flux
  (`google/go-containerregistry`) enables implicit plain-HTTP fallback even when `spec.insecure` is `false`
  (`localhost`, `*.localhost`, loopback addresses, RFC 1918 IPv4 literals, and authorities containing `127.0.0.1` or
  `::1`) are rejected and suspended on unredirected Releases (as well as on unanchored catch-all pass-through redirects
  where both `oldPrefix` and `newPrefix` are empty and `insecure` is `false`) unless `--allowReleaseInsecureSource` is
  enabled. Bracketed IPv6 registry hosts are canonicalized to RFC 5952 form before emission whenever doing so neither
  emits dotted IPv4-mapped notation nor introduces an implicit plain-HTTP marker absent from the input, and explicit
  `:443` entries on implicit-HTTP authorities never fold into portless (`:80`-capable) or raw non-canonical
  implicit-HTTP references during redirect or allowlist matching.
- With `--restrictPackageSources` (chart value `controller.security.restrictPackageSources: true`, also available in
  `kubocd render --restrictPackageSources`), a Release may use a package only when the URL of the `OCIRepository` that
  KuboCD generates for it, without the `oci://` scheme, matches an entry of `Config.spec.allowedPackageSources`. An
  entry is either an exact OCI repository or a prefix ending in `/`, written as an ASCII `host[:port][/path]` without
  scheme (at most `256` entries). Entries and URLs containing `://`, `..`, `//`, `@`, `\`, `?`, `#`, whitespace,
  non-ASCII characters, a leading `/`, or `:` in the repository path are rejected at both CRD admission and runtime, and
  the registry host is compared in lowercase (with bracketed IPv6 literals canonicalized to RFC 5952). An exact entry
  such as `ghcr.io/org` never matches `ghcr.io/org-evil/pkg`.
- The allowlist fails closed. With the flag on and an empty list, every package source is denied. A denied Release never
  gets a new or updated `OCIRepository`, and an `OCIRepository` it already owns is suspended so Flux `source-controller`
  stops pulling it.
- When `--restrictPackageSources=true` is enabled, unredirected `Release.spec.package.certSecretRef` and
  `proxySecretRef` are rejected so tenants cannot route an allowlisted OCI hostname through a tenant-controlled TLS CA
  or MITM proxy. Any custom TLS CA or proxy required for a restricted source must be configured by platform
  administrators on a matching `Config.spec.packageRedirects` entry. Because Flux resolves `OCIRepository`
  `certSecretRef`, `proxySecretRef`, `verify.secretRef`, and `verify.trustedRootSecretRef` as `LocalObjectReference`s
  inside the `Release` namespace, clusters where tenants have `Secret` write permissions in their namespace must either
  protect those named platform-provisioned Secrets from tenant modification or use keyless Cosign
  `verify.matchOIDCIdentity` without tenant-namespace transport Secrets.
- A package carries the Helm charts that `kubocd-ctrl` publishes and Flux `helm-controller` installs. Restricting
  package sources therefore keeps oversized or hostile packages and charts from unapproved registries away from both
  controllers.
- The flag defaults to `false` for single-team installs. A `Config` change re-reconciles every Release, so allowlist
  edits also apply to existing Releases.

## 3. Mandatory Shared-Cluster Prerequisites

KuboCD `v0.6.0` requires **Kubernetes `>= 1.30`** (enforced by `kubocd-ctrl` `kubeVersion: ">= 1.30.0-0"`) for CRD CEL
`optionalOldSelf` duration ratcheting. On a shared multi-tenant cluster, namespace isolation during Helm deployment is
enforced by `--executionIdentity` paired with per-namespace Kubernetes RBAC on Flux (or `AppProject` policies on Argo
CD). Complete the prerequisites below before granting tenants write access to KuboCD `Release` resources.

### 3.1 Uniform Execution Identity and Per-Namespace Deployer `ServiceAccount` Bindings

Configure `controller.security.executionIdentity` (for example, `kubocd-deployer`) on `kubocd-ctrl`:

```yaml
controller:
  security:
    executionIdentity: kubocd-deployer
```

Provision the `kubocd-deployer` `ServiceAccount` according to namespace role:

- **Platform namespace (`<kubocd-ns>/kubocd-deployer`)**: Create `ServiceAccount` `kubocd-deployer` in the platform
  namespace and bind it via a `ClusterRoleBinding` so platform-owned `Release`s in `<kubocd-ns>` can manage
  cluster-wide or cross-namespace infrastructure resources when needed.
- **Every tenant namespace (`<tenant-ns>/kubocd-deployer`)**: Have your namespace or project provisioner create
  `ServiceAccount` `kubocd-deployer` in each tenant namespace and bind it **strictly via a namespace-scoped
  `RoleBinding`** (never a `ClusterRoleBinding`) granting only the workload permissions approved for that tenant. If a
  tenant namespace omits `kubocd-deployer`, Flux `helm-controller` fails closed (`Forbidden`) instead of falling back to
  `cluster-admin`, and any cross-namespace `targetNamespace`, `storageNamespace`, `install.createNamespace`, or
  `install.crds` attempt by a tenant is denied natively by Kubernetes RBAC.

Before enabling `--executionIdentity` on an existing Open-Mode cluster, run this pre-flight check to locate any
pre-existing `HelmRelease` carrying `spec.kubeConfig`, `spec.chartRef`, or a non-companion
`spec.chart.spec.sourceRef` (all three of which KuboCD suspends in place and fails closed on both normal and deleting
reconciliations until a platform administrator deletes the offending `HelmRelease`), or a non-empty
`spec.serviceAccountName` other than `kubocd-deployer` (which KuboCD re-pins automatically on controlled local-cluster
`HelmRelease`s once `<namespace>/kubocd-deployer` RBAC is in place):

```bash
kubectl get helmreleases.helm.toolkit.fluxcd.io -A -o json | jq -r '.items[] | ([.metadata.ownerReferences[]? | select(.controller == true and .kind == "Release" and (.apiVersion | startswith("kubocd.kubotal.io/")))] | first) as $owner | select($owner != null) | select(.spec.kubeConfig != null or .spec.chartRef != null or (.spec.chart.spec.sourceRef.kind // "") != "HelmRepository" or ((.spec.chart.spec.sourceRef.apiVersion // "") != "" and .spec.chart.spec.sourceRef.apiVersion != "source.toolkit.fluxcd.io/v1") or ((.spec.chart.spec.sourceRef.namespace // "") != "" and .spec.chart.spec.sourceRef.namespace != .metadata.namespace) or (.spec.chart.spec.sourceRef.name // "") != ("kcd-" + $owner.name) or ((.spec.serviceAccountName // "") != "" and .spec.serviceAccountName != "kubocd-deployer")) | "\(.metadata.namespace)/\(.metadata.name)"'
```

### 3.2 Flux Multi-Tenancy Flags as Defense-in-Depth

Because `--executionIdentity` stamps `HelmRelease.spec.serviceAccountName`, blocks `kubeConfig` and cross-namespace
`dependsOn`, locks `chart.spec.sourceRef` to the same-namespace managed `HelmRepository`, and re-pins existing
controlled `HelmRelease`s early in reconciliation, KuboCD enforces multi-tenant isolation on a stock `flux install`
without requiring custom Kubernetes admission policies.

Configuring Flux `helm-controller` (and `kustomize-controller` if used) with `--no-cross-namespace-refs=true` and
`--default-service-account=kubocd-deployer` (plus `--no-cross-namespace-refs=true` on `notification-controller` and any
installed Flux image controllers, noting that `source-controller` does not accept `--no-cross-namespace-refs`) remains
recommended **defense-in-depth** against direct non-KuboCD `HelmRelease` writes or a controller misconfiguration or
compromise:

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
            - --default-service-account=kubocd-deployer
```

For Argo CD deployments, enforce equivalent namespace and cluster destination restrictions using Argo CD `AppProject`
policies (`destinations`, `sourceRepos`, and resource allowlists).

### 3.3 Tenant Namespace Confidentiality Boundary

When `--executionIdentity` is set, KuboCD blocks `HelmRelease.spec.kubeConfig` (`secretRef` and `configMapRef`), rejects
alternate `HelmRelease.spec.serviceAccountName` values, and restricts unredirected `OCIRepository.spec.provider` to
empty or `generic`.

Within a tenant's own namespace, however, same-namespace `Secret`s and `ConfigMap`s remain readable to that tenant via
pass-through `HelmRelease.spec.valuesFrom` references (resolved by Flux `helm-controller`'s own `ServiceAccount` within
the `Release` namespace) and `OCIRepository` pull credentials (`secretRef`, `certSecretRef`, `proxySecretRef`,
`verify.secretRef`, `verify.trustedRootSecretRef`, and same-namespace `serviceAccountName` `imagePullSecrets`).
Platform-confidential `Secret`s, privileged `imagePullSecrets`, or sensitive `ConfigMap`s must therefore never be placed
inside tenant namespaces. (In Open Mode without `--executionIdentity`, `serviceAccountName` and `kubeConfig` also pass
through, so any cluster-privileged `ServiceAccount` or remote-cluster kubeconfig `Secret` or workload-identity
`ConfigMap` placed in a namespace is directly usable by `Release`s in that namespace.)

### 3.4 Restricted Pod Security Admission (PSA)

Enforce Kubernetes Pod Security Standards on every tenant namespace (for example,
`pod-security.kubernetes.io/enforce: restricted` or a platform-approved policy) so Helm-deployed workloads cannot
escalate to host or node privileges.

### 3.5 Enforcing CNI for NetworkPolicies

Run a CNI plugin that enforces Kubernetes `NetworkPolicy` objects and keep `networkPolicies.enabled: true` (the default
in both `kubocd-ctrl` and `kubocd-wh`):

- `helm/kubocd-ctrl` isolates Flux `source-controller` and restricts inbound traffic to the internal chart server port
  (`9090`, plus `8443` when metrics are enabled).
- `helm/kubocd-wh` restricts inbound traffic strictly to TCP `9443` (plus `8443` when metrics are enabled) and blocks
  all outbound connections (`egress: []`, `policyTypes: [Ingress, Egress]`) whenever secured metrics are disabled.
  In shared multi-tenant clusters, set `networkPolicies.webhookIngressFrom` (a standard list of Kubernetes
  `NetworkPolicyPeer` objects, such as control-plane `ipBlock` CIDRs or `kube-apiserver` namespace/pod selectors) so
  unprivileged tenant pods cannot reach TCP `9443` directly and exhaust webhook admission connections.

Because post-DNAT `kube-apiserver` endpoint CIDRs and ports vary across Kubernetes distributions, `helm/kubocd-ctrl`
does not impose a default egress rule. Operators who enforce strict egress isolation on the `kubocd` namespace can apply
an additional `Egress` `NetworkPolicy` allowing cluster DNS (`53` UDP/TCP), Flux `source-controller` (`9090` TCP), and
their cluster's `kube-apiserver` endpoint CIDR:

```yaml
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata:
  name: kubocd-controller-egress
  namespace: kubocd
spec:
  podSelector:
    matchLabels:
      app.kubernetes.io/name: kubocd-ctrl-controller
  policyTypes:
    - Egress
  egress:
    - to:
        - namespaceSelector:
            matchLabels:
              kubernetes.io/metadata.name: kube-system
      ports:
        - port: 53
          protocol: UDP
        - port: 53
          protocol: TCP
    - to:
        - namespaceSelector:
            matchLabels:
              kubernetes.io/metadata.name: flux-system
          podSelector:
            matchLabels:
              app: source-controller
      ports:
        - port: 9090
          protocol: TCP
    - to:
        - ipBlock:
            cidr: <kube-apiserver-endpoint-cidr>/32
      ports:
        - port: 6443
          protocol: TCP
```

### 3.6 Strict Platform vs Tenant Kubernetes RBAC Boundary

| Responsibility                                                 | Platform Administrators | Tenant Teams (Namespace `RoleBinding` Only)                |
| -------------------------------------------------------------- | ----------------------- | ---------------------------------------------------------- |
| `kubocd` namespace (`Config`, controller, webhook, TLS certs)  | Full control            | No access                                                  |
| `flux-system` namespace (Flux controllers)                     | Full control            | No access                                                  |
| `ClusterContract` (cluster-scoped)                             | Full control            | Read-only (`get`, `list`, `watch`)                         |
| `Namespace` lifecycle and deployer SA `RoleBinding`s           | Full control            | No write access                                            |
| Shared platform `Context` namespaces                           | Full control            | Read-only (or via `defaultContexts` / `allowedNamespaces`) |
| Tenant `Release`, `Context`, `Connection`, `Claim`             | Audit / break-glass     | CRUD on spec in own namespace only (never `*/status`)      |
| Tenant `OCIRepository`, `HelmRepository`, `HelmRelease`        | Audit / break-glass     | Read-only (`get`, `list`, `watch`) in own namespace        |

See [RBAC Matrix](rbac-matrix.md) for a ready-to-apply `kubocd-tenant-editor` `ClusterRole` template.

### 3.7 Optional Catalog Governance: Restrict Package Sources to Approved Registries

Multi-tenant namespace isolation is enforced by `controller.security.executionIdentity` and per-namespace Kubernetes
RBAC (Section 3.1) even when `controller.security.restrictPackageSources` remains `false` (allowing tenant teams to
deploy custom packages within their own namespace boundary). Operators who also want to restrict teams to an approved
enterprise package catalog (and prevent unapproved packages from consuming shared `/works` cache capacity) can optionally
set `controller.security.restrictPackageSources: true` and list approved OCI repositories or prefixes in
`Config.spec.allowedPackageSources` (chart value `config.content.allowedPackageSources`):

```yaml
config:
  content:
    allowedPackageSources:
      - quay.io/kubocd/packages/
      - registry.example.com/platform/podinfo
controller:
  security:
    executionIdentity: kubocd-deployer
    restrictPackageSources: true
```

## 4. Explicit Non-Goals and Accepted Residual Risks

1. **Internal HTTP Chart Server Non-Confidentiality**: Until digest-pinned OCI chart artifacts replace the internal HTTP
   chart server in a future milestone, `kubocd-ctrl` runs single-replica (`replicaCount: 1`, `Recreate`) and serves
   verified chart archives and locally rebuilt `index.yaml` over plaintext cluster-internal HTTP under revisioned
   per-Release paths (`/hr/<namespace>/<release>/<digest>/...`, with directory listing disabled and package metadata
   kept in unserved `/meta/`). **Helm chart contents MUST NOT be treated as confidential between teams sharing a
   cluster**, and secrets must never be embedded inside chart archives. Required operational mitigations today: keep
   `networkPolicies.enabled: true` on an enforcing CNI (admitting only Flux `source-controller` to port `9090`) and
   restrict `flux-system` pod/exec access to platform administrators.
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
   `Config.spec.specPatch`. Mandatory deployment security controls must be enforced by `--executionIdentity`
   (`controller.security.executionIdentity`), per-namespace Kubernetes RBAC, Pod Security Admission, and optional
   defense-in-depth Flux flags, not `Config.spec.specPatch`.
6. **`Release.spec.createNamespace` Compatibility Field**: `Release.spec.createNamespace` remains accepted for
   compatibility (not as a security boundary). Under `--executionIdentity` with a namespace-scoped deployer
   `ServiceAccount`, namespace creation is rejected by the Kubernetes API server.
7. **Intentional Removal of Unenumerated Global `ClusterConnection` Discovery**: With `ClusterConnection` removed,
   cross-namespace connection discovery by contract name alone is no longer supported. Consumers must address shared
   `Connection`s explicitly by namespace and name, and providers must opt in via `allowedNamespaces`.
8. **Package Catalog Allowlisting and CLI Trust Contract**: KuboCD provides segment-bounded
   `Config.spec.packageRedirects`, the `--executionIdentity` lock restricting unredirected `OCIRepository.spec.provider`
   to empty or `generic`, Flux OCI signature verification (`spec.package.verify`), default refusal of direct
   `insecure: true` OCI sources, and the optional `--restrictPackageSources` allowlist (Section 2.9). Approving
   individual package versions or requiring signatures cluster-wide remains a platform admission-policy responsibility.
   The `kubocd` CLI executes with the caller's local and kubeconfig permissions and treats local package manifests as
   trusted input.
9. **Disabling `controller.featureGates.connections` After Prior Use**: When `controller.featureGates.connections` is
    `false`, the controller holds no RBAC on `Connection` or `Claim` objects and skips their cleanup passes. Before
    turning `connections` off on a cluster where Releases previously created managed `Connection` or `Claim` objects,
    drain or delete those objects first (or allow Kubernetes owner-reference garbage collection to remove them when the
    owning `Release` is deleted).
10. **Shared `/works` Storage Budget in `v0.6.x`**: Until Stage 2 removes `/works` and `:9090`, `--maxServerPublishedBytes`
    (`120 MiB` default) is shared across all namespaces to prevent controller pod eviction. On shared multi-tenant
    clusters, operators should pair `controller.security.restrictPackageSources: true` with per-namespace Kubernetes
    `ResourceQuota` limits on `count/releases.kubocd.kubotal.io`.
11. **Unrestricted Webhook Port `9443` When `networkPolicies.webhookIngressFrom` Is Unset**: Because `kube-apiserver`
    source CIDRs vary across Kubernetes distributions, `helm/kubocd-wh` leaves TCP `9443` open to cluster peers by
    default. While `kubocd-wh` closes non-admission/error connections immediately and enforces a `15s` idle timeout,
    multi-tenant clusters should configure `networkPolicies.webhookIngressFrom` (Section 3.5) to admit only
    control-plane / `kube-apiserver` peers so tenant pods cannot saturate the webhook listener (`failurePolicy: Fail`).
12. **Single-Worker `Release` Reconciliation and Multi-Tenant Fairness in `v0.6.x`**: The `Release` controller runs a
    single reconcile worker (`MaxConcurrentReconciles: 1`), serializes `/works` chart publication under a global lock
    (`publishMu`), and does not memoize fatal template render failures across repeated `Context` updates. On shared
    multi-tenant clusters, a tenant churning many `Release` objects that each consume up to the `5s` template deadline
    can delay reconciliation for other namespaces. Operators should pair per-namespace Kubernetes `ResourceQuota`
    limits on `count/releases.kubocd.kubotal.io` and `count/contexts.kubocd.kubotal.io` with
    `controller.security.restrictPackageSources: true` until Stage 2 removes `/works` and `:9090`.
13. **Minimum Flux `source-controller` Version (`>= v1.9.5`) for Implicit Plain-HTTP Parity**: KuboCD's implicit
    plain-HTTP host check matches `go-containerregistry >= v0.21.6` (bundled in Flux `source-controller >= v1.9.5`),
    which no longer falls back to plain HTTP for `*.local` hostnames. Clusters running older Flux versions
    (`go-containerregistry <= v0.20.6`) may still fall back to plain HTTP on `*.local` registries (including
    `*.svc.cluster.local`), so multi-tenant deployments should run Flux `source-controller >= v1.9.5`.
