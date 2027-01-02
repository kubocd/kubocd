# v0.6.0

- BREAKING: The `Replication` CRD, `ReplicationReconciler`, `controller.featureGates.replications` Helm value, and all
  `secrets`, `configmaps`, `replications`, and `replications/status` RBAC rules are removed from both
  `config/rbac/role.yaml` and `helm/kubocd-ctrl`. `kubocd-ctrl` `Config` RBAC and informer watches are narrowed to the
  installation namespace (`Role/<clusterRoleName>-config` / `Role/config-reader-role`), and the 18
  `connections`/`claims`/`clustercontracts` RBAC tuples (plus their Go indexers, watches, reconcilers, and
  deletion passes) are gated behind `controller.featureGates.connections` (default `false`). Default `kubocd-ctrl` RBAC
  is now **30** `ClusterRole` tuples (**48** with `connections: true`) plus **6** installation-namespace `Role` tuples
  (`leases` and `configs`), with zero `Secret`, `ConfigMap`, `Pod`, or `Namespace` permissions.
- BREAKING: The `ClusterConnection` CRD, controller, RBAC, and CLI support are removed. Cross-namespace service sharing
  is replaced by namespaced `Connection` resources with `spec.allowedNamespaces` (private to their own namespace by
  default, exact DNS-1123 namespace names only, no wildcards, maximum 256 entries). Cross-namespace consumption requires
  explicit `<namespace>/<name>` references in `schema.parameters`/`schema.context` (`type: connectionRef`, always
  authorized against `Release.metadata.namespace`) or structured `{namespace, name}` in `Package.inputs[].connectionRef`
  (`/` rejected in `name`). Cross-namespace `inputs[].releaseRef` and cross-namespace contract-only lookups are
  rejected.
- BREAKING: The namespaced `Contract` CRD and controller are removed in favor of platform-wide `ClusterContract`
  resources. Every `Connection` (including one with empty `spec.values`) and `Claim` now requires a live `READY`
  `ClusterContract` and live schema validation against current `spec.values`. `ConnectionStatus` gains
  `observedGeneration` and `contractUID`, clears stale `contractKind`/`contractGeneration`/`contractUID` when no
  contract exists, and `Connection.IsReady()` verifies both `READY` phase and `observedGeneration == generation`
  (preventing deleted-and-recreated generation-1 `ClusterContract` reuse). Unauthorized and
  nonexistent cross-namespace `Connection` targets report identical `WAIT_ICNX` status
  (`input#<N>: waiting for connection`), and `MissingConnections` events are deduplicated on status change.
- BREAKING: Cross-namespace sharing of Release-managed output `Connection`s is authorized exclusively by the `Release`
  owner via `Release.spec.outputAllowedNamespaces` (private by default, never set by `Package.outputs`). Grant
  reductions synchronize early before deletion handling, `Suspended`, duration validation, and `WAIT_*` checks (failing
  closed to private on invalid entries or oversized maps), and unknown output keys fail fatally after package rendering
  (including when a package renders `outputs: null`). Managed `Connection` and `Claim` reconciliation enforces
  `metav1.IsControlledBy`, UID-keyed output indexing, and UID preconditions on patches, status updates, and deletes.
- BREAKING: `Context` resources gain `spec.allowedNamespaces` (private by default, exact DNS-1123 namespace names).
  Cross-namespace `Context` reads are enforced in both `Release` context merging (`ComputeContext`, with an explicit
  exemption for platform `Config.spec.defaultContexts` whether merged implicitly or also named in `Release.spec.contexts`)
  and `Context` inheritance (`spec.parents` and `parentCycle` traversal, with `MaxItems=256` on both `Context.spec.parents`
  and `Release.spec.contexts`), with uniform `not found or not accessible`
  errors and clearing of stale child `status.context` on missing or revoked parents. `helm/kubocd-ctrl` supports
  `allowedNamespaces` under `.Values.contexts[]`.
- BREAKING: `Package.conditions`, `ReleasePhaseWaitConditions` (`WAIT_COND`), `--conditionCelCostLimit`,
  `--conditionCelTimeout`, and `--skipConditions` are removed, eliminating the last `Secret`/`ConfigMap` read path from
  the controller.
- BREAKING: Multi-namespace packages are removed. Every module of a package must render `targetNamespace` equal to the
  Release's effective `targetNamespace` (defaulted to `Release.metadata.namespace`). `Release.spec.targetNamespace` and
  Helm deployment fields in `specPatch` continue passing through to Flux (subject to `--executionIdentity` when
  configured), while `PopulateHelmRelease` locks decoded
  `HelmRelease.spec.targetNamespace` to the Release's effective `targetNamespace` (preventing `specPatch` from splitting
  modules across namespaces) and enforces chart source integrity (`ChartRef == nil`, `Chart.Spec.SourceRef` locked to
  the Release's `HelmRepository`, and exact chart name and version).
- BREAKING: `RoleStore` matches `Release` roles within the requester's own namespace by default, in addition to
  platform-declared `Config.spec.clusterRoles` and admin-only `Config.spec.trustedRoleNamespaces` (empty by default).
- `Claim.spec.target.connection` is strictly validated as a same-namespace RFC 1123 subdomain (`MaxLength=253`), and
  binding requires `Connection.IsReady()`.
- `Package` rendering explicitly rejects `null` elements in `modules`, `outputs`, and `inputs`.
- `helm/kubocd-ctrl` emits only known feature gates (`connections`), ignores stale `replications: false` values during
  upgrade, and fails chart rendering when `controller.featureGates.replications` is truthy (`true`).
- BREAKING: `Release.spec.parameters` must be a JSON object and is rendered leaf-by-leaf on string values only (never
  template-rendering map keys or re-parsing rendered leaves as YAML/JSON). Each leaf (at most `64 KiB`) uses a
  loop-free, container-free template profile: `range`, `define`, `template`, `block`, `break`, and `continue` are
  rejected, only allowlisted functions and the builtins `and`, `or`, `not`, `eq`, `ne`, `lt`, `le`, `gt`, `ge`, `len`,
  and `index` are accepted, `set`, `dict`, `list`, `append`, `prepend`, `concat`, `fromYaml`, `fromJson`, `split*`,
  `until`, `untilStep`, `seq`, `sortAlpha`, `uniq`, `compact`, `omit`, `without`, `regexMatch`, `regexReplaceAll`,
  `semverCompare`, `deepEqual`, `has`, and `dig` are removed, `print`, `println`, `printf`, `quote`, `join`, and the
  math and numeric conversion functions (`add`, `add1`, `sub`, `mul`, `div`, `mod`, `max`, `min`, `divf`, `mulf`,
  `atoi`, `int`, `int64`, `float64`) accept scalar values only (charging string arguments against the scan budget), and
  every derived string is capped at `1 MiB`. One state per Release bounds all leaves and connection reference defaults
  (`4 MiB` output, `1024` evaluations, `1024` non-literal function and comparison operands, `16 MiB` allocated and
  `16 MiB` scanned bytes). `actionsAsWritten` fallback parsing is removed.
- BREAKING: Package templates reject `define`, `template`, `block`, `break`, and `continue`, enforce package bounds
  (`templateHeader <= 64 KiB`, `usage <= 64`, `modules <= 128`, and cumulative parsed template source `<= 4 MiB`), and
  run `trimAll` and `uniq` in linear time. Each render is capped at `50,000`
  steps (every action and `range` iteration counts) and `32 MiB` of retained bytes across all allocating Tier 2 string,
  formatting, parsing, and container functions, a `5s` wall-clock deadline (enforced both during evaluation, including a
  `3s`-capped lookup context in `resolveDNS` with RFC-1123 host validation and `<= 16` lookups per render, and
  immediately after execution) aborts CPU-bound renders fatally while keeping genuine `resolveDNS` timeouts retryable
  when enabled, and every output action is size-checked before formatting.
- BREAKING: `Release.spec.debug.dumpContext` and `Release.spec.debug.dumpParameters` are disabled by default and require
  platform opt-in (`--allowDebugDumps=true`). When disabled, requesting debug dumps emits a `DebugDumpsDisabled` warning
  event, stale `Status.Context` and `Status.Parameters` dumps are scrubbed at the start of reconciliation, and verbatim
  `fail`/`required` output from untrusted `Release.spec.parameters` leaves is withheld. `Release.status.message` and
  event messages are globally length-capped, and Flux `HelmRelease`/`OCIRepository` status messages, wait strings
  (`Waiting for a required role dependency to be ready`, `input#<N>: waiting for connection`), and remaining raw API and
  schema errors are sanitized to bounded static messages and reason codes.
- BREAKING: `helm/kubocd-ctrl` defaults `controller.replicaCount` to `1` with explicit
  `strategy: { type: Recreate, rollingUpdate: null }` (for clean upgrades from `RollingUpdate`), fails chart rendering
  when `controller.replicaCount` is outside `0..1` (preserving scale-to-zero `replicaCount: 0`), and keeps zero `pods`,
  `endpoints`, or `endpointslices` RBAC until OCI chart artifacts replace the internal HTTP chart server. The controller
  chart server runs as a managed `Runnable` with `/readyz` linked to informer cache sync and chart server readiness, and
  refuses `--leaderElect=true` with an active chart server unless `--allowLeaderElectWithChartServer` is explicitly set.
- BREAKING: Minimum supported Kubernetes version is now **`>= 1.30`** (enforced via `kubeVersion: ">= 1.30.0-0"` in
  `kubocd-ctrl` `Chart.yaml`) due to CRD CEL `optionalOldSelf` duration ratcheting.
- BREAKING: JSON Schemas compile through a closed loader. Local `$ref` values starting with `#/` are supported (resolved
  with the validator's JSON Reference semantics, including percent-encoded pointers, within `1024` expansions and
  `10000` expanded nodes). Cyclic references (including `$ref: "#"`), external `$ref`, `$recursiveRef`, `$dynamicRef`,
  unknown `$schema` URIs, re-anchoring `$id`/`id` values, `format: "regex"`, `pattern` / `patternProperties` regular
  expressions exceeding `4096` bytes, `16` Unicode property classes, or `600` compiled instructions (maximum `128`
  regexes, `16` `patternProperties`, and `8192` total compiled instructions per schema including `$ref` expansions,
  plus schema-guided validation regex work caps), and KuboCD
  markers on or under a `$ref`-bearing schema object or inside a referenced subtree are rejected. YAML manifest and
  `Chart.yaml` decoding fail closed on alias amplification, excessive nesting depth, and node limits, and chart `.tgz`
  archives must share a single top-level chart directory. Generated Flux `OCIRepository`, `HelmRepository`, and
  `HelmRelease` reconcile intervals enforce a `30s` minimum floor.
- Added the optional package source allowlist: `--restrictPackageSources` (chart value
  `controller.security.restrictPackageSources`, default `false`, and `kubocd render --restrictPackageSources`) limits
  Release packages to `Config.spec.allowedPackageSources` entries (at most `256`, each an exact ASCII
  `host[:port][/path]` OCI repository or a prefix ending in `/`, without scheme, rejecting `://`, `..`, `//`, `@`, `\`,
  `?`, `#`, whitespace, non-ASCII characters, a leading `/`, and `:` in the path at both CRD validation and runtime,
  with an ASCII lowercase registry host comparison), rejects unredirected `Release.spec.package.certSecretRef` and
  `proxySecretRef` overrides when active, denies every source when the list is empty, and suspends and sanitizes an
  already owned `OCIRepository` on denial (including before early reconciliation returns). Optional for enterprise
  catalog governance.
- BREAKING: `Config.spec.packageRedirects` and the `imageRedirect` template function now share ASCII case-insensitive
  registry host matching (with bracketed IPv6 literals canonicalized to RFC 5952 form) and strict OCI segment-boundary
  matching (`/`, `:`, or `@`) in all modes, and `Release.spec.package.repository` and `tag` are unconditionally
  validated before redirect resolution. Unredirected `Release` package sources whose registry authority triggers
  implicit plain-HTTP fallback in Flux (`localhost`, `*.localhost`, loopback addresses, RFC 1918 IPv4 literals, or
  authorities containing `127.0.0.1` or `::1`) are rejected by default (and pre-existing owned `OCIRepository`
  resources pointing to such unredirected authorities are suspended on upgrade) unless routed through a platform
  `Config.spec.packageRedirects` rule or `--allowReleaseInsecureSource=true` is enabled, and explicit `:443` entries on
  those hosts never fold into portless (`:80`-capable) references. Partial host,
  repository, or tag prefixes such as `ghcr.io` against `ghcr.io.evil.tld/...`, `ghcr.io/org` against
  `ghcr.io/org-evil/...`, or `repo:1.` without a full tag or trailing `:`, as well as unqualified single-segment image
  names without a registry `/`, are rejected or do not match. `imageRedirect` now supports `@sha256:` digests and IPv6
  registries while keeping `repository:tag` recomposable, and explicit empty maps (`{}`) in rendered module values and
  `specPatch` are preserved during null pruning.
- Added uniform multi-tenant execution identity pinning: `--executionIdentity` (chart value
  `controller.security.executionIdentity`, default `""`, and `kubocd render --executionIdentity`) uniformly stamps
  `HelmRelease.spec.serviceAccountName` across every namespace without exemption lists, enforces post-decode rejection
  of `kubeConfig`, divergent `serviceAccountName`, and cross-namespace `dependsOn` entries on `HelmRelease`, re-pins
  pre-existing controlled `HelmRelease`s early in reconciliation (and re-verifies live `APIReader` objects with `UID`
  and `ResourceVersion` preconditions before every orphan or child deletion) before advancing chart sources (suspending
  any pre-existing controlled `HelmRelease` carrying `chartRef`, a non-companion `chart.spec.sourceRef`, or
  `kubeConfig` in place on all reconciliations until an administrator deletes the offending `HelmRelease`), and
  restricts unredirected
  `OCIRepository` `spec.provider` values to empty or `generic` (suspending any pre-existing owned `OCIRepository` on
  violation, including upon redirect revocation).
- BREAKING: `kubocd-wh` `ValidateDelete` now requires `status.observedGeneration == metadata.generation` and
  `status.protectedGeneration == metadata.generation` in addition to `status.printProtected == "-"` when
  `spec.protected` is unset (closing stale protection windows across upgrades and floating-tag OCI revision changes;
  set `spec.protected: false` to force-delete an unreconciled Release). When `--workDir` (`-w`) is omitted, `kubocd package`, `kubocd render`, and `kubocd dump` now
  use an isolated per-invocation temporary directory removed on exit instead of sharing `$HOME/.kubocd`, and CLI
  Kubernetes client resolution honors multi-file `KUBECONFIG` lists and `$HOME`-less environments.
- BREAKING: `kubocd render` fails closed when a package source configures `verify` unless `--skipVerify` is explicitly
  passed. Global unscoped `KCD_OCI_USER` and `KCD_OCI_SECRET` environment variables now fail closed in favor of
  host-scoped OCI credentials (`KCD_OCI_<TAG>_HOST` / `KCD_OCI_CREDENTIAL_HOSTS`).
- When `controller.featureGates.connections` is `false`, Packages or Releases requesting connection or claim features
  fail closed with event reason `ConnectionsGateDisabled` before making any Kubernetes API call to gated resources.
- `ConfigSpec` duration fields are converted to `v1alpha1.Duration`, all duration fields add ratcheted CEL validation
  (`optionalOldSelf`) preserving finalizer removal on pre-`v0.6.0` invalid objects (`Release.spec.moduleOverrides`
  accepts at most `128` entries whose `timeout` and `interval` must use `ms`, `s`, `m`, or `h` units), and
  `ClusterContract` status patches use UID and `ResourceVersion` preconditions.
- Untrusted OCI package archives stage privately (`0700`), validate `original.yaml`/`status.yaml` and every module
  `Chart.yaml` `(name, version)` before creating `HelmRepository`, rebuild `index.yaml` locally with strictly relative
  local chart filenames in `index.yaml` `urls` and SHA-256 digests, serve strictly `/hr/<ns>/<release>/<digest>/` while
  storing metadata in unserved `/meta/`, and prune old revisions only after `HelmRepository` switches to the new URL.
  Publication is serialized, reclaimable unserved digests of a Release are pruned first, and all concurrent bytes in
  `/works/server/hr` and `/works/server/meta` (including retained files during atomic replacement) plus the incoming
  publication must stay within `--maxServerPublishedBytes`, or a recoverable `ChartStorageLimit` is reported. The
  default `controller.volumeSize.works` is raised to `200Mi`, and `helm/kubocd-ctrl` automatically derives
  `--maxServerPublishedBytes` as `controller.volumeSize.works` minus `80 MiB` (`125829120` / `120 MiB` by default,
  reserving `60 MiB` for transient staging at the default package limits and `20 MiB` of filesystem headroom, and failing chart rendering when `works`
  is `80Mi` or smaller or when an explicit `controller.maxServerPublishedBytes` exceeds `works` minus `80 MiB`).
- YAML pre-parsing rejects `%YAML`/`%TAG` directives and bounds raw comment work before invoking `yaml.v3`.
- Removed and disabled package modules uninstall their owned `HelmRelease`s in reverse `dependsOn` order under strict
  `IsControlledBy` and UID preconditions, holding `WAIT_HREL` until gone.
- Package template functions keep intrinsic caps on `repeat`, `until`, `seq`, `indent`, `set`, `toYaml`, `toJson`,
  `html`, `js`, `urlquery`, and regular expressions (at most `600` compiled instructions, `16` Unicode property classes,
  bounded execution work, and proportional step-budget charging on `regexMatch` and `regexReplaceAll`), and `Release.status.usage`
  and `printDescription` are bounded in size. `RoleStore` lookups cost `O(1)` in the requester namespace and
  `O(|trustedRoleNamespaces|)` across namespaces, `Context` parent graphs fail fatally on cycles and are bounded to a
  depth of `32` and `256` nodes (recoverable errors), and `ClusterContract` schemas and CEL expressions are
  cached.
- `kubocd-wh` sets `automountServiceAccountToken: false` by default on both `ServiceAccount` and `Deployment` (enabling
  it only when `webhook.metrics.enabled && webhook.metrics.secured`), fixes `cert-manager.io/inject-ca-from` to
  reference `kubocd.webhook.certificateName` instead of `kubocd.webhook.secretName`, and runs a standalone TLS 1.2+
  server (`--webhookBindAddress`, default `:9443`) with `certwatcher` hot-reload, 4 MiB request body cap, and bounded
  HTTP timeouts (`5s/15s/15s/15s`).
- `kubocd` CLI hardens `package` and `render`: strips URL credentials from published manifests (keeping the non-secret
  `git@` user of `ssh://` URLs), enforces `.git` and `.helmignore` filtering on local charts, rejects chart
  `name-version.tgz` SHA-256 collisions, unifies archive reading on `internal/archiveio` (accepting PAX global headers),
  inserts `--` and DNS-1123 validation before `helm template` positional arguments, and uses `0700`/`0600` work/dump
  permissions without `--debug` manifest dumps on failure. `kubocd render` accepts `--restrictPackageSources` and
  `--executionIdentity`, caps Helm
  output (`64 MiB` stdout, `4 MiB` stderr), and writes Helm failure output to a `0600` `helm-error.log` beside
  `manifests.yaml` instead of printing it. In `kubocd package`, `helm dependency update` runs as a local CLI subprocess
  in isolated empty `HOME` and `HELM_*` directories with a `2`-minute timeout, `4 KiB` of redacted error diagnostics on
  failure, and a post-download `256 MiB` `charts/` size check (real-time stream capping of dependency index and chart
  downloads is deferred until native Go dependency resolution replaces the subprocess). Git chart sources use shallow
  single-branch clones capped at `256 MiB` per response and `5` minutes, and the temporary clone is deleted after use.
  `kubocd package` warns when a package exceeds the controller defaults (`20 MiB` archive, `40 MiB` content, `1000`
  entries).
- BREAKING: Binary entrypoints are split into three dedicated Go binaries: `cmd/kubocd` (CLI only: `package`, `render`,
  `connections`, `dump`, and `version`, removing hidden `controller` and `webhook` subcommands),
  `cmd/kubocd-controller` (`/kubocd-controller`, using a deterministic pure-Go `index.yaml` builder with zero
  `helm.sh/helm/v4`, `oras-go`, `go-git`, `kubectl`/`cli-runtime`, or WASM runtime dependencies), and
  `cmd/kubocd-webhook` (`/kubocd-webhook`, minimal `v1alpha1`-only scheme). Both server binaries ship together in the
  single distroless image `<registry>/exec/kubocd` (`gcr.io/distroless/static:nonroot` pinned by `@sha256:` digest,
  excluding the `kubocd` CLI). `helm/kubocd-ctrl` and `helm/kubocd-wh` invoke `/kubocd-controller` and
  `/kubocd-webhook` directly, enforce `kubeVersion: ">= 1.30.0-0"` on both charts, support optional `image.digest`
  (`repo:tag@sha256:<64 hex>`), set `automountServiceAccountToken: false` on `kubocd-ctrl` `ServiceAccount` (`true` on
  `Deployment`), support optional `.labels` on `extraNamespaces`, and add a default nil-safe `NetworkPolicy` to
  `helm/kubocd-wh` (`Ingress` TCP `9443` plus `8443` when metrics are enabled, and `egress: []` unless secured metrics
  are enabled).
- Supply-chain and CI hardening: `.github/workflows/build-artifacts.yml` scopes write permissions strictly to the
  protected `release` job, derives a deterministic UTC `BUILD_TS` from the `HEAD` commit timestamp (`-trimpath`),
  publishes in `docker-buildx` -> `charts` -> `cli-release` order with immutable final-release skip-if-published guards
  and `replace_existing_artifacts: false` (`F19`), generates SPDX (`spdx-json`) SBOMs for all CLI targets and
  `linux/amd64` + `linux/arm64` server images, and signs/verifies all OCI digests and `checksums.txt` with Cosign
  (dedicated `COSIGN_PRIVATE_KEY` with `--tlog-upload=false` while private, and keyless Sigstore OIDC +
  `actions/attest-build-provenance` + constrained `--certificate-oidc-issuer` / `--certificate-identity` verification
  when public). `.github/dependabot.yml` tracks `gomod`, Go is updated to `1.27.5` (`go.mod`, `.tool-versions`, and
  multi-arch digest in `Dockerfile`) and `golang.org/x/net` is upgraded so `make vulncheck` exits `0`,
  `.goreleaser.yaml` removes the publication-time `go mod tidy` hook, `Makefile` pins all build and security scanner
  container images by `@sha256:` digest (`hack/check-build-pins.sh`), and CI enforces `go mod tidy` cleanliness,
  `make verify-charts`, `make verify-trivy` (socket-free multi-arch image and Helm scans, 0 High/Critical), and
  `make verify-kubescape` (NSA/CISA offline and CIS v1.12.0 Helm scans), alongside `make verify-scorecard`,
  `make verify-supplychain`, and entitlement-gated `.github/workflows/scorecard.yml` and `.github/workflows/codeql.yml`.
- Added `make verify-charts` to lint both charts, render templates, and assert RBAC, entrypoint, NetworkPolicy,
  strategy, replica, and SA token invariants in a temporary directory.
- Added `SECURITY.md`, `docs/security/trust-model.md` (covering Open Mode vs `--executionIdentity` Multi-Tenant Mode,
  per-namespace deployer `RoleBinding` prerequisites, pre-flight migration checks, defense-in-depth Flux lockdown flags,
  and an operator egress `NetworkPolicy` sample), `docs/security/rbac-matrix.md`, and
  `docs/security/anssi-compliance.md`.
- Schema defaulting honors object-level `default` values with deep copies after recursion depth and node-count guards,
  applying the object-level default instead of child property defaults when an entire object property is omitted (`#39`),
  removed package modules delete orphaned child `HelmRelease`s cleanly (`#40`), and `Package.extensions` plus
  `kubocd package --config` / `--configMediaType` / `--artifactType` are supported with `0600` file permissions and a
  `1 MiB` regular-file config limit (`#41`).

## Upgrading from v0.5.0

Follow these steps **in order** before upgrading `kubocd-ctrl` to `v0.6.0`:

1. **Drain and delete all `Replication` resources BEFORE upgrading** (while the `v0.5.0` controller and its RBAC are
   still active so `kubocd.kubotal.io/finalizer` is removed and replicated copies are cleaned up):
   - Migrate workloads off `Replication` to a dedicated secret sync tool or per-namespace Secrets/ConfigMaps.
   - Delete every `Replication` (`kubectl delete replications --all -A`) and confirm `kubectl get replications -A`
     returns no resources.
   - If a cluster was already upgraded without draining, remove `metadata.finalizers` manually from remaining
     `Replication` objects and audit/delete destination resources carrying annotation `kubocd.kubotal.io/replication`.
2. **Migrate `ClusterConnection` resources and OCI packages**:
   - Inventory existing objects with `kubectl get clusterconnections`.
   - Replace each `ClusterConnection` with a namespaced `Connection` declaring `spec.allowedNamespaces` (or
     `Release.spec.outputAllowedNamespaces` for Release-managed outputs) validated against a `ClusterContract`.
   - Update and republish any OCI package declaring `kind: ClusterConnection` in `inputs` or `outputs`, as those
     packages now fail to render.
   - Update consumer `Release` parameters to `<namespace>/<name>` and `Package.inputs[].connectionRef` to structured
     `{namespace, name}` references.
3. **Update shared `Context` resources and infrastructure role namespaces**:
   - Add `spec.allowedNamespaces` to any `Context` referenced across namespaces that is not listed in
     `Config.spec.defaultContexts` (including entries managed via `helm/kubocd-ctrl` `.Values.contexts[]`).
   - If platform infrastructure namespaces provide `roles` consumed by Releases in other namespaces, list those provider
     namespaces in `Config.spec.trustedRoleNamespaces` (or declare global roles in `Config.spec.clusterRoles`).
4. **Audit packages and existing cross-namespace `HelmRelease`s**:
   - Remove any `conditions` stanza from packages and split any multi-namespace package into single-namespace packages.
   - Move any `range`, container (`dict`, `list`, `set`, ...), or parsing logic out of `Release.spec.parameters` into
     the package templates, and replace `define`/`template`/`block` in package templates with inline expressions.
   - Vendor chart dependencies that rely on host Helm repository aliases or stored registry credentials into the chart
     `charts/` directory before running `kubocd package`, as `helm dependency update` no longer reads the host
     `repositories.yaml` or `registry.json`.
   - In all deployment modes, update any `Config.spec.packageRedirects` rules that relied on partial host, repository,
     or tag prefixes (such as `repo:1.`) to match on a `/` or `:` segment boundary after the repository path (or exact
     `repo:tag`).
   - On shared multi-tenant clusters, configure `controller.security.executionIdentity` (for example,
     `kubocd-deployer`), provision `<namespace>/kubocd-deployer` via a namespace-scoped `RoleBinding` in every tenant
     namespace (and `ClusterRoleBinding` only in the platform namespace), audit and delete any pre-existing
     `HelmRelease`s carrying `spec.kubeConfig` before enabling the flag, and optionally enable Flux
     `--default-service-account` and `--no-cross-namespace-refs=true` as defense-in-depth (see
     `docs/security/trust-model.md`).
5. **Clean up Helm values and custom RBAC**:
   - Remove `controller.featureGates.replications` from your values files. Stale `replications: false` is ignored during
     upgrade, while `replications: true` fails chart rendering.
   - Ensure `controller.replicaCount` is set to `1` (the new default, using `strategy.type: Recreate`) or `0`. Values
     outside `0..1` fail chart rendering until OCI chart artifacts replace the internal HTTP chart server. Client-side
     Helm upgrades clear `spec.strategy.rollingUpdate` automatically via `rollingUpdate: null`, whereas operators
     upgrading a `v0.5.0` install managed via Server-Side Apply (Helm v4 `--server-side=true`, Flux, or Argo CD) should
     either upgrade once with `--server-side=false` or run
     `kubectl -n <ns> patch deployment <name> --type=json -p='[{"op":"replace","path":"/spec/strategy","value":{"type":"Recreate"}}]'`
     beforehand because Kubernetes SSA ignores `null` on non-atomic struct fields.
   - If you maintain custom controller RBAC, move `kubocd.kubotal.io/configs` (`get`, `list`, `watch`) from the
     `ClusterRole` into a namespaced `Role` in the installation namespace (`<clusterRoleName>-config`), remove any
     namespaced `Contract` resources (converting them to `ClusterContract`), and omit `connections*`, `claims*`, and
     `clustercontracts*` unless `controller.featureGates.connections: true`.
   - If you previously ran with `connections: true` and are switching to `connections: false`, drain or delete
     Release-owned `Connection` and `Claim` resources beforehand.
   - Optionally, if restricting teams to an approved enterprise package catalog, list approved package repositories in
     `config.content.allowedPackageSources` and set `controller.security.restrictPackageSources: true` (an empty list
     then denies every package source).
   - If workloads rely on `Release.spec.debug.dumpContext`/`dumpParameters`, pass `--allowDebugDumps=true` in
     `controller.additionalArgs`. Update CLI automation to replace global `KCD_OCI_USER`/`KCD_OCI_SECRET` with
     host-scoped OCI credentials and pass `--skipVerify` to `kubocd render` when intentionally skipping `verify`.
6. **Verify Kubernetes version (`>= 1.30`) and apply the updated CRDs server-side before upgrading charts** (Helm does
   not update CRDs in `crds/` on upgrade, and `v0.6.0` CRD duration ratcheting requires Kubernetes `>= 1.30`):
   ```bash
   helm pull oci://quay.io/kubocd/charts/kubocd-ctrl --version v0.6.0 --untar
   kubectl apply --server-side --force-conflicts -f kubocd-ctrl/crds/crds.yaml
   ```
7. **Upgrade `kubocd-wh` and `kubocd-ctrl` Helm charts**:
   - Both charts continue pulling `<registry>/exec/kubocd:<appVersion>` by default while invoking `/kubocd-webhook` and
     `/kubocd-controller` instead of `/kubocd`. If your values pin `image.tag` or a private mirror to a `<= v0.5.0`
     image, update the mirrored image and tag to `v0.6.0` during upgrade (`<= v0.5.0` images contain only `/kubocd`).
   - Prefer `helm upgrade --reset-then-reuse-values` over `--reuse-values` when upgrading from `<= v0.5.0`. While all
     templates render safely under `--reuse-values`, reusing old chart defaults carries forward `v0.5.0`'s
     `controller.replicaCount: 2` (which triggers the `v0.6.0` single-replica guard unless `--set controller.replicaCount=1`
     is also passed) and `controller.volumeSize.works: 100Mi` (pass `--set controller.volumeSize.works=200Mi` to adopt
     the `120 MiB` published chart budget), omits newly added `v0.6.0` keys such as `networkPolicies.enabled: true` on
     `kubocd-wh` (unless `--set networkPolicies.enabled=true` is passed explicitly), and retains any prior
     `podSecurityContext` or `metrics.secured` overrides.
   - Pre-existing `Connection` objects lack `status.observedGeneration` prior to their first `v0.6.0` reconciliation, so
     consuming `Release`s briefly enter `WAIT_ICNX` until `ConnectionReconciler` rewrites `status.observedGeneration`.
8. **Delete the removed CRDs** once zero legacy objects remain (note that any `Connection` previously referencing a
   namespaced `Contract` now binds by name to a `ClusterContract` or enters `ERROR` until one exists):
   ```bash
   kubectl delete crd replications.kubocd.kubotal.io clusterconnections.kubocd.kubotal.io contracts.kubocd.kubotal.io
   ```

# v0.5.0

- `kubocd render` resolves connection parameters and claims the same way the controller does.
- The deletion of a Release is ordered. When waiting on children or retrying a deletion error, the Release goes to the
  phase `DELETING`, with `Ready` `False` and the reason `Deleting`, and keeps its finalizer until each step is over:
  1. It deletes its child HelmReleases, a HelmRelease only once no other child that lists it in `spec.dependsOn` is
     left, and waits until they are gone. Its HelmRepository, OCIRepository and chart folder stay in place meanwhile, so
     helm-controller uninstalls from a source that still exists. HelmReleases that depend on each other in a cycle are
     deleted together, once no HelmRelease out of the cycle depends on one of them. While a HelmRelease under
     uninstallation depends on one already gone, no other one is deleted.
  2. Once the HelmReleases are gone, it deletes its Claims, output Connections and ClusterConnections, HelmRepository
     and OCIRepository, waits until they are gone, then removes its chart folder and its finalizer.

  A status that cannot be written does not stop the deletion. Deletion errors are written to `status.message` and
  emitted as `Warning` `DeletionError` events. Ordered deletion assumes default background propagation (as used by Flux
  prune and `kubectl delete`): deleting a Release with `--cascade=foreground` or deleting its namespace with
  `kubectl delete namespace` bypasses ordered deletion because Kubernetes garbage collection deletes owned children in
  parallel. The controller needs `delete` on `ocirepositories`: the chart grants it.

- A Release status has `observedGeneration`, the generation it was written for, and a `Ready` condition with the same
  `observedGeneration`. `Ready` is `True` in the phase `READY` only: the Flux sources and the child HelmReleases are
  ready for the generation of their current spec, and they hold the rendering of the Contexts and input connections read
  by that reconciliation. In any other phase it is `False`, with a reason that names the phase
  (`WaitingForHelmReleases`, `Suspended`, `Failed`, ...) and the status message. A change of the Release spec that
  leaves the phase as it is still updates both, so a client that compares them with `metadata.generation`, as kstatus
  does, never reads a `Ready` of an older generation as current. A change of a Context or of an input connection does
  not bump the generation: it reconciles the Release again, and until that reconciliation, `Ready` describes the
  previous rendering.
- A Release whose `spec.package.interval`, `spec.package.timeout`, `spec.moduleOverrides[].timeout` or
  `spec.moduleOverrides[].interval` holds a text that is not a Go duration goes to the phase `ERROR` with a message
  naming the field, with no retry. The API server accepts such a text: a value beyond the range of a Go duration (about
  `2562047h`, for example `999999999m`) on any of the four fields, and any string on the module overrides (the patterns
  of `spec.package` refuse the other malformed values, and hours on `spec.package.timeout`). A Release holding one used
  to make the controller fail to list every Release. The controller now lists and reconciles the others, the text stays
  in the Release as written, and the deletion webhook applies its usual rules to it. `kubocd render` refuses the same
  Release file.
- A negative module override duration goes to the phase `ERROR` as well.
- BREAKING (Go API): `PackageSourceSpec.Interval`, `PackageSourceSpec.Timeout`, `ModuleOverrideSpec.Timeout` and
  `ModuleOverrideSpec.Interval` have the type `v1alpha1.Duration` (or `*v1alpha1.Duration`) instead of
  `metav1.Duration` (or `*metav1.Duration`). `NewDuration` builds one, its `Duration` field is the `time.Duration`, and
  the `MetaV1` and nil-safe `MetaV1Ptr` methods convert to `metav1.Duration`.

## Upgrading from v0.4.3

- Manually reapply the `releases.kubocd.kubotal.io` CRD when running `helm upgrade`, because Helm does not update CRDs
  in `crds/` on upgrade. Without the updated CRD, the API server strips `status.observedGeneration` and
  `status.conditions` from Release status updates.
- If you maintain custom controller RBAC instead of using the `kubocd-ctrl` chart ClusterRole, add `delete` on
  `ocirepositories` in API group `source.toolkit.fluxcd.io`.
- Go consumers importing `kubocd/api/v1alpha1` must update code touching the four Release duration fields from
  `metav1.Duration` to `v1alpha1.Duration` (use `NewDuration`, `.Duration`, `.MetaV1()`, or `.MetaV1Ptr()`).
- Ordered deletion requires background propagation on the Release itself. Deleting with `--cascade=foreground` or
  running `kubectl delete namespace` bypasses ordered deletion and lets Kubernetes garbage collection delete owned
  children in parallel.
- The validating deletion webhook remains fail-closed: if the controller has not yet computed a Release's protection
  (for example on a Release whose package never loaded or whose duration is invalid), set `spec.protected: false` before
  deleting it.

# v0.4.3

- Templates can call `contains`, `hasPrefix`, `hasSuffix`, `b64enc`, `b64dec`, `substr`, `splitn`, `add`, `add1`,
  `sub`, `mul`, `max`, `mod`, `atoi`, `int64`, `all`, `any`, `kindOf`, `deepEqual`, `regexMatch`, `semverCompare`,
  `snakecase`, `kebabcase` and `camelcase` again. Removed by v0.4.0, their result depends on their arguments only and
  they do not modify them.
- Templates can call `repeat` again. It checks the result size before allocation and refuses a result larger than
  4 MiB with `repeat: the result is larger than 4194304 bytes`. A negative count fails with
  `repeat: the count must not be negative`. This applies to the controller and `kubocd render`, with no retry on
  the refusal in the controller.
- Templates can call `untilStep` and `seq` again. Each builds at most 10000 numbers and checks the count before
  allocation, including at integer extremes. A larger count fails with
  `untilStep: the count is beyond the limit of 10000` or `seq: the count is beyond the limit of 10000`.
  This applies to the controller and `kubocd render`, with no retry on the refusal in the controller.
- Templates can call `without` again, restricted to scalar items. Every list item and every argument to omit must
  be a string, number, boolean or null. Otherwise it fails with
  `without: the list items must be strings, numbers, booleans or null`, with no retry in the controller.
  It returns a new list and does not modify its arguments or share nested maps or lists with them.

# v0.4.2

- `indent`, `nindent` and `replace` refuse an intermediate result larger than 4 MiB, even when the final rendered text
  is small, with `indent: the result is larger than 4194304 bytes`, `nindent: the result is larger than 4194304 bytes`
  or `replace: the result is larger than 4194304 bytes`. This applies to the controller and `kubocd render`, with no
  retry on the refusal in the controller.
- A negative indentation fails with `indent: the indentation must not be negative` or
  `nindent: the indentation must not be negative`, with no retry in the controller.
- `join`, `printf` and `regexReplaceAll` refuse an intermediate result when its size bound says it can exceed 4 MiB,
  even when the final rendered text is small, with `join: the result can exceed 4194304 bytes`,
  `printf: the result can exceed 4194304 bytes` or `regexReplaceAll: the result can exceed 4194304 bytes`.
  Conservative bounds can also refuse a smaller result: non-string join items and regex capture replacements can be
  over-counted. For `printf`, bounds can over-count quoted or hexadecimal strings (`%q`, `%x`, `%X`, and quoted strings
  in `%#v`), containers, numeric formatting (including precision) and invalid-format diagnostics. Plain `%s` and `%v`
  strings are counted exactly.
  The controller and `kubocd render` use the same bound, with no retry on the refusal in the controller.
- A matching `packageRedirect` keeps the `verify` of the Release when it does not set its own. A mirror without a
  compatible signature stops reconciling. `--allowRedirectVerifyDrop=true` restores the previous behavior, where such
  a redirect removed verification, without changing its other addons. The controller and `kubocd render` accept the
  flag. Set it in `controller.additionalArgs` when using the `kubocd-ctrl` chart.
- A Release with `spec.package.insecure: true` and no matching `packageRedirect` fails with
  `Release.spec.package.insecure is not allowed without a matching packageRedirect`, with no retry in the controller.
  A matching redirect keeps its own `insecure` setting, even when the Release also sets it. Use TLS, an administrator
  redirect, or `--allowReleaseInsecureSource=true` to restore direct insecure sources. The controller and
  `kubocd render` accept the flag. Set it in `controller.additionalArgs` when using the `kubocd-ctrl` chart.
- Before refusing a direct insecure source, the controller sets `spec.insecure: false` on an existing OCIRepository
  controlled by the Release, retaining its other settings. A failed patch is retried with
  `could not disable insecure transport on associated OCIRepository`. The fatal refusal follows a successful patch.
- Git and local charts refuse files and `file://` dependencies outside their source root. Internal links and Git
  sibling charts inside the clone still work. An absolute `source.local.path` selects the trusted local root.
  Local `file://../sibling` dependencies remain unsupported. Special files fail with
  `chart source path "templates/fifo.yaml" is not a regular file or directory`.
- Absolute `file://` dependencies fail with
  `absolute local chart dependency "file:///abs/path" is not allowed; use a relative file:// path inside the source root`.
- `--allowExternalLinks` on `kubocd package`, `dump package` and `render` restores reads outside the source root
  in the previous source layout and accepts absolute `file://` dependencies unchanged.
  It does not permit special files or add local sibling dependency support.
- CLI paths outside their work/output parent fail with
  `path "../victim" is not inside its trusted parent directory`.
  A `.transient` marker must be a regular file and cannot authorize cleanup of the parent itself.
- `kubocd render --output=""` refuses symlinks or special files left in `charts/` by earlier runs before running Helm.
- CLI archive reads default to 47087616 decompressed bytes, 40 MiB of logical content, 1000 entries including
  implicit directories, 1 MiB per metadata file and 1 MiB per listing. Skipped content and archive overhead count.
  These limits apply per archive traversal, not per command. Nested archives have separate budgets.
- `package`, `render`, `dump package`, `dump helmRepository` and `dump oci` accept `--maxArchiveStreamSize`,
  `--maxArchiveContentSize`, `--maxArchiveEntries`, `--maxArchiveMetadataSize` and `--maxArchiveListingSize` to raise
  these limits, or `--disableArchiveLimits` to disable resource limits. Downloads and Helm subprocess resource use
  are outside these budgets. The bundled Helm loader has a separate 100 MiB content limit. Path protection and archive
  validation remain enabled with the opt-out.
- Archive listing and metadata reads propagate limit and corruption errors, including errors after a metadata match.
  Archives must have a complete tar end marker and valid gzip footer. Nonzero data after the tar end is refused.
- Git chart clones send `GITHUB_TOKEN` only to HTTPS on `github.com:443` by default. A non-blank
  `KCD_GIT_TOKEN_HOSTS` replaces that list with comma-separated hostnames and optional ports. Hostnames are
  case-insensitive, omitted ports mean 443, and subdomains do not match automatically. Invalid entries, including
  hostnames with `_`, fail with
  `invalid KCD_GIT_TOKEN_HOSTS entry 1: expected a hostname with an optional port from 1 to 65535 (no scheme, path, userinfo, wildcard, or IPv6 literal)`.
  The entry index starts at 1. This setting is validated for every Git source, including SSH and local clones.
- Git URL credentials require HTTPS. Authenticated requests outside their original origin fail with
  `Git credentials cannot be sent to a different origin`. HTTPS downgrades fail with
  `Git HTTPS-to-HTTP redirect is not allowed`. Plain-HTTP URL credentials fail with
  `Git credentials require HTTPS`. SSH and local clones receive no `GITHUB_TOKEN`.
- HTTP(S) Git URLs whose DNS hostname contains `_` or any character other than ASCII letters, digits, `-` and `.`
  fail with `invalid Git URL`. Use ASCII punycode for internationalized names. Empty labels, labels longer than
  63 characters, leading or trailing hyphens, and hostnames longer than 253 characters also fail. IP literals remain
  accepted in HTTP(S) URLs. These hostname checks do not apply to SSH URLs.
- Git clone messages and errors remove URL userinfo and credential values, including Go-quoted and JSON-escaped
  secrets, while preserving safe paths and email text. This protection has no opt-out.
- OCI reads and package pushes refuse configured credentials over HTTP before sending a request, with
  `OCI credentials require HTTPS; use --allowInsecureCredentials to allow authentication over HTTP`.
  HTTPS token services remain supported. Anonymous HTTP registries, including anonymous Bearer flows, still work.
- OCI credential checks cover token-service requests and redirects. A credential-related downgrade fails with
  `OCI HTTPS-to-HTTP redirect with credentials is not allowed; use --allowInsecureCredentials to allow authentication over HTTP`.
- `--allowInsecureCredentials` on `package`, `dump oci`, `dump package` and `render` permits OCI authentication
  over HTTP, including OCI modules. Existing HTTP selections (`--plainHTTP`, `--insecure`, or `insecure: true`)
  remain separate. The flag does not disable certificate checks or change Git protections. ORAS still refuses
  an HTTP token realm advertised by an HTTPS registry. For example:
  `kubocd package package.yaml --ociRepoPrefix localhost:5000/packages --plainHTTP --allowInsecureCredentials`.
- OCI redirects to another origin never carry the initial request's Authorization header, including later hops
  within that other origin. Redirects with userinfo at another origin are refused.
  Empty credential-helper secrets keep anonymous authentication and the default ORAS User-Agent.
- Conditions accept only core Secret/ConfigMap objects (case-insensitive kinds) in the Release's
  `spec.targetNamespace`, defaulted to `metadata.namespace`. Other targets fail at render time with
  `condition[0]: only core Secret and ConfigMap conditions in the Release target namespace are allowed`
  (zero-based index), with no scheduled condition retry. This also applies to `kubocd render --skipConditions`.
  The Release status and the controller's `Warning ConditionError` event include the rendering prefix:
  `error on rendering: condition[0]: only core Secret and ConfigMap conditions in the Release target namespace are allowed`.
- Conditions need `get` access in the target namespace. Chart permissions remain gated by
  `controller.featureGates.replications` (default false). Administrators can instead grant scoped read access.
  Forbidden reads give the retryable error
  `condition read forbidden: grant get access to the condition kind in the Release target namespace`.
  `kubocd render` uses its caller's permissions.
- Condition CEL evaluation defaults to 1000000 cost units and 1s in the controller and `kubocd render`.
  Set `--conditionCelCostLimit` and `--conditionCelTimeout` (chart: `controller.additionalArgs`).
  0 disables the corresponding limit while retaining caller cancellation/deadlines. Negative values fail startup
  with `conditionCelCostLimit must not be negative` or `conditionCelTimeout must not be negative`.
- Budget exhaustion fails with `condition CEL cost limit exceeded` or `condition CEL evaluation deadline exceeded`,
  with no scheduled condition retry. Shutdown returns `condition evaluation canceled` without a warning event.
  Parsing and type-checking get no new budget. Existing rendering and cel-go limits remain. The evaluation
  deadline is cooperative, not a hard time or memory ceiling, and excludes API reads and compilation.
- Leader election uses a Role/RoleBinding named `<clusterRoleName>-leader-election` in the installation
  namespace, with Lease get/create/update only. Cluster-wide Lease access is removed.
  Custom `controller.clusterRoleName` values remain supported.
- Controller RBAC drops unused patch/update permissions, OCIRepository delete, status get and unused finalizer
  permissions. Generated controller and leader election rules match the chart with all feature gates enabled.
  Chart gate defaults stay unchanged.
- The chart server allows 5 seconds to read request headers and 60 seconds between requests on an idle keep-alive
  connection. `--helmRepoReadHeaderTimeout` and `--helmRepoIdleTimeout` of the controller change these durations, and
  0 disables a limit. A chart download has no time limit. GET, HEAD and byte-range requests are unchanged.
- Context decoding failures report `context decoding error, message withheld, as it can quote the data` instead of
  the decoder's message. This also applies when a child Context, a Release, `kubocd render` or `kubocd dump` merges
  Context values.
  Events, errors, logs and Release status withhold these decoder diagnostics. Reasons, phases and retry behavior
  are unchanged. Inspect the Context values directly when diagnosing malformed data.
- A Release refuses a Flux source it does not control, before changing it or using its readiness or artifact.
  Source patches and HelmRepository deletion carry the source UID so a replacement at the same name is left alone.
  An ownership conflict reports `OCIRepositoryOwner` or `HelmRepositoryOwner` and is retried until resolved, also for
  a Release with `spec.package.insecure: true`, as the ownership check comes first.
  Inspect the source's `metadata.ownerReferences` and compare its controller UID with the current Release UID.
  For a hand-created source or one restored with an old Release UID, first check that nothing else uses it.
  The default fix is to delete that source and let KuboCD recreate it from the Release.
  To keep the source instead, first check that no other controller owns it, then use `kubectl edit` to set its
  controller ownerReference to the current Release's apiVersion, kind, name and UID, with `controller: true`.
  KuboCD then manages it as its own: it rewrites its spec, and deletes and recreates a HelmRepository whose
  `kubocd.kubotal.io/package-revision` annotation differs. KuboCD never adopts or deletes a foreign source on its own.
- Build workflows pin GitHub actions to commit SHAs and production base images to multi-architecture index digests.
  CI checks these pins, and Dependabot proposes weekly updates. Review update PRs by checking the action tags and
  image indexes and building for both linux/amd64 and linux/arm64 before merging.
- Both charts default `metrics.secured` to true. Metrics remain disabled by default. When enabled,
  migrate HTTP/anonymous scrapers to HTTPS with an authorized bearer token, or set `metrics.secured: false`
  under `controller` or `webhook` to restore unauthenticated HTTP. See the upgrade notes below for value reuse.
- ServiceMonitors now select only the metrics Service, verify its DNS name with `ca.crt`, and omit client
  certificate/key references. By default, secured scrapes read
  `/var/run/secrets/kubernetes.io/serviceaccount/token` inside Prometheus.
- Set `metrics.serviceMonitor.prometheusServiceAccount.name` and `.namespace` to grant the token's identity
  `get /metrics`. Empty values leave authorization external. The binding also works without a ServiceMonitor.
  Half-filled identity or credential pairs fail rendering even when metrics are disabled.
- For `arbitraryFSAccessThroughSMs.deny: true`, set `metrics.serviceMonitor.authorization.credentials.name`
  and `.key` to use a token Secret in the release namespace. See values.yaml for the SA/Secret recipe and
  rotation caveat. Complete identity and credential settings are ignored with `secured: false`.
- `kubocd render` applies the package source policy before downloading: a direct insecure source is refused before
  any package registry request unless `--allowReleaseInsecureSource` is set, and a matching `packageRedirect` uses
  its own `insecure` setting to select the transport.
- `kubocd render` appends `outputConnections.yaml` and `outputClusterConnections.yaml` only inside its output
  directory (the current directory with `--output=""`), refusing escaping links and special files. Refusals include
  `ERROR: output[0]: could not append connection: path "./outputConnections.yaml" is not inside its trusted parent directory`
  or `ERROR: output[0]: could not append connection: path "outputConnections.yaml" is not a regular file`.

## Upgrading from v0.4.1

Set controller flags in `controller.additionalArgs` when using the `kubocd-ctrl` chart.

- In both charts, `helm upgrade --reuse-values` keeps `metrics.secured: false` from the previous chart defaults.
  Use `--reset-then-reuse-values` instead, or explicitly set `controller.metrics.secured: true` or
  `webhook.metrics.secured: true`. An explicitly saved false value still overrides the new default with
  `--reset-then-reuse-values` and must be changed explicitly. Metrics remain disabled unless enabled.
- Enabled metrics require HTTPS and an authorized bearer token. Configure the scraper's CA and grant its identity
  `get /metrics`, using `metrics.serviceMonitor.prometheusServiceAccount.name` and `.namespace` or external RBAC.
  With `arbitraryFSAccessThroughSMs.deny: true`, also set `metrics.serviceMonitor.authorization.credentials.name`
  and `.key` to a token Secret in the chart's namespace. These settings go under `controller` or `webhook`.
  `metrics.secured: false` restores unauthenticated HTTP.
- A `packageRedirect` without its own `verify` keeps the Release's verification. Ensure the mirror has compatible
  signatures. `--allowRedirectVerifyDrop=true` restores dropping verification for such redirects in the controller
  and `kubocd render`.
- Releases with `spec.package.insecure: true` and no matching `packageRedirect` stop reconciling. Use TLS or an
  administrator redirect, or set `--allowReleaseInsecureSource=true` in the controller and `kubocd render` to
  restore direct insecure sources. A matching redirect uses its own `insecure` setting.
- A Flux OCIRepository or HelmRepository not controlled by its Release is refused. Compare its controller
  ownerReference UID with the current Release UID. For a hand-created source or one restored with an old UID,
  check that no other controller owns it and nothing else uses it, then delete it so KuboCD can recreate it.
  Ownership conflicts are retried until resolved and have no opt-out.
- Git and local charts must keep files and dependencies inside their source root. `--allowExternalLinks` on
  `kubocd package`, `kubocd dump package` and `kubocd render` restores external reads and absolute `file://`
  dependencies. Special files remain refused, and local sibling dependencies remain unsupported.
- `kubocd render` fails to append connection output files when a symbolic link escapes the output directory
  (the current directory with `--output=''`) or the target is a special file. Errors include
  `could not append connection: path "<path>" is not inside its trusted parent directory` or
  `could not append connection: path "<path>" is not a regular file`. Replace the link or special file with a
  regular file, or point `--output` at a clean directory. This restriction has no opt-out.
- For CLI archives that exceed the new defaults, raise `--maxArchiveStreamSize`, `--maxArchiveContentSize`,
  `--maxArchiveEntries`, `--maxArchiveMetadataSize` or `--maxArchiveListingSize`. `--disableArchiveLimits` restores
  unbounded CLI archive resource handling while keeping path checks and archive validation. These flags apply to
  `kubocd package`, `kubocd render`, `kubocd dump package`, `kubocd dump helmRepository` and `kubocd dump oci`.
  The bundled Helm loader's separate 100 MiB content limit remains.
- OCI credentials require HTTPS. `--allowInsecureCredentials` on `kubocd package`, `kubocd dump oci`,
  `kubocd dump package` and `kubocd render` restores OCI authentication over HTTP. Select HTTP separately with the
  existing transport setting. The flag does not relax Git protections or certificate checks.
- Git chart clones send `GITHUB_TOKEN` only to `https://github.com:443` by default. Set `KCD_GIT_TOKEN_HOSTS` to
  comma-separated hostnames and optional ports to restore token use on other HTTPS hosts. The list replaces the
  default, and an omitted port means 443. It does not allow token use over HTTP or authenticated origin changes.
- HTTP(S) Git DNS hostnames containing `_` or characters outside ASCII letters, digits, `-` and `.` fail with
  `invalid Git URL`. Use a valid hostname, with punycode for internationalized names. Invalid hostnames also fail as
  `KCD_GIT_TOKEN_HOSTS` entries. SSH URL hosts are not checked, but the environment setting is still validated.
- Conditions must target core Secrets or ConfigMaps in the Release target namespace. With
  `controller.featureGates.replications: false`, grant the controller scoped `get` access to these objects.
  `kubocd render` needs the caller's access. The scope restriction has no opt-out, even with `--skipConditions`.
- Condition CEL evaluation defaults to 1000000 cost units and 1s. In the controller and `kubocd render`,
  `--conditionCelCostLimit=0` and `--conditionCelTimeout=0` restore evaluation without the corresponding new limit.
  Caller cancellation and deadlines still apply.
- The chart server limits header reads to 5s and idle keep-alive waits to 60s. In the controller,
  `--helmRepoReadHeaderTimeout=0` and `--helmRepoIdleTimeout=0` restore unlimited waits for each respective stage.
  Chart downloads still have no time limit.
- Leader election uses a namespaced Role/RoleBinding, and cluster-wide Lease access is removed. The controller
  chart installs these resources during upgrade. If you maintain custom RBAC, grant the controller ServiceAccount
  Lease `get`, `create` and `update` in the installation namespace and remove its cluster-wide Lease grant.
- Templates using `indent`, `nindent`, `replace`, `join`, `printf` or `regexReplaceAll` must stay within the new
  4 MiB intermediate-result limits, even if their final output is smaller. Reduce oversized operations and avoid
  negative indentation. Conservative size bounds can also refuse smaller results. These checks have no opt-out.

# v0.4.1

- A refused update of the finalizer of a Release no longer quotes the answer of the API server.
- A Release computes why an output connection is not ready as its controller does, and never copies its stored message.
- The deletion of a Release logs the folder and the ClusterConnection it could not remove as values.
- An API error keeps a standard Kubernetes reason only, and a field only if a kind that KuboCD writes declares it.
- The controller logs the creation of an output connection once the API server has created it.
- A HelmRelease spec that does not decode blames `specPatch` only when the spec decodes without it.
- A failed list of a watch of the controller is logged without its message, which can quote the selector.
- A Context without `spec.context` is READY.
- A module type other than `HelmChart` or `Package` is refused, and fetching the chart of a module no longer panics.
- A Release names an output connection that no controller checked yet, and says when the `connections` gate is off.
- A missing parent Context is no longer reported as a failed read of it, nor the reverse.
- A Release waiting for a Flux source that is not ready shows the message of its Ready condition.
- A change of the Configs no longer crashes the controller, nor gives a Release a half-rebuilt configuration. Configs
  that fail to load leave the previous configuration in effect.
- A Config without `specPatch` no longer removes the `specPatch` of a Config sorted before it.
- A failed status update of a Release no longer changes how the next failure of another Release is reported.
- A Release names the Connection or the ClusterConnection of an output in its status from the pass that creates it.
- The controller stops when it cannot create an index of the Releases, instead of running without it.
- `kubocd package` reports a `manifest.json` that it cannot add to the image, instead of a later error.
- A Release is not READY while it cannot list its output connections, and retries.
- The error on the values of a connection of an input names the input as the other input errors do, `input#N` from 1.
- A Release leaves alone a ClusterConnection whose `parentRelease` names another Release, and reports it.
- A Release patches or deletes only the HelmReleases it controls. One of another Release, of a deleted Release of the
  same name, or without owner, is refused for an enabled module and left in place for a disabled one.
- A change of the Helm timeout or interval defaults of the Configs reaches, at their next reconciliation, the modules
  that take these defaults, also when their package is already loaded.
- The finalizer of a deleted Release stays until the API server accepts the deletion of each of its ClusterConnections.
- A cycle in the parents of a Context is reported as `parents form a cycle`, and the Context stays in ERROR until it is
  broken.
- A commit of `main` is published once its CI passed. A final version never moves its tag, nor deletes its release.
- The NetworkPolicy of the `kubocd-ctrl` chart opens source-controller to the pods of the KuboCD controller and of the
  Flux namespace, where it opened it to every pod of the cluster.
- A NetworkPolicy of the `kubocd-ctrl` chart lets only source-controller reach the chart server of the controller, and
  keeps the metrics port open when the metrics are on. The chart server no longer lists its folders.
- The `kubocd-wh` chart no longer installs mutating webhooks, and its validating webhooks check deletions only. Releases
  and Contexts can be created and updated, and a deleted Release loses its finalizer, while the webhook is down.
- The deletion of a Release checks `spec.protected` when it is set, before the protection in its status.
- A restarted controller keeps the HelmRepository of each Release whose package has not changed, where it deleted and
  recreated it. The first start of this version still recreates once the HelmRepositories that an earlier version
  created.
- One execution of a template renders at most 4 MiB of text, and fails past it with
  `the rendered text is larger than 4194304 bytes`. The controller schedules no retry on such an error, a change of what
  the Release reads reconciling it again.
- `until` builds at most 10000 items either way, and fails past it with `until: the count is beyond the limit of 10000`,
  with no retry either.
- The controller refuses a package archive larger than `--maxPackageArtifactSize` bytes (20 MiB by default), whose files
  hold more than `--maxPackageContentSize` bytes (40 MiB), or with more than `--maxPackageEntries` entries (1000), with
  no retry on the refusal. The folders that a name needs count as entries, and a name of more than 32 levels is refused.
  A fetch ends after 5 minutes. The flags go in the `controller.additionalArgs` of the `kubocd-ctrl` chart, for instance
  `--maxPackageArtifactSize=52428800`.
- The `original.yaml` and the `status.yaml` of a package are refused past `--maxPackageManifestSize` bytes each (1 MiB
  by default).
- The cache of loaded packages holds at most `--maxCachedPackages` packages (100 by default), and the packages of at
  most `--maxCachedPackagesSize` bytes of `original.yaml` and `status.yaml` (4 MiB). A package that left it is loaded
  again from its files.
- A field removed from a `specPatch`, or left by a change of failure strategy, leaves the existing HelmRelease, as it is
  absent from a new one. A field that the spec sets, `null` included, is written as before, and `spec.suspend` set on
  the HelmRelease, by `flux suspend` for instance, stays when the spec does not set it.
- A Release waits for its OCIRepository, its HelmRepository and its HelmReleases until Flux has reconciled their current
  generation, where it took a Ready condition of their previous spec.
- A package schema in OpenAPI form, with `$schema` set, keeps the `default` of an array parameter, where the parameter
  got an empty list.
- `kubocd package` refuses more than one manifest, where it packaged the first one only.
- An action in the `parameters` of a Release written as a map can quote a string, as in
  `{{ printf "%s.%s" .Context.a .Context.b }}`. Such parameters are parsed as before, then, when that fails, with their
  actions as written, unless an action holds, outside its comments, a backslash, a control character, or a tab or a
  newline in a string, which keeps the parse error. The text that an action renders is still inserted in the parameters
  as it is, and must leave them a valid document.
- `kubocd render` runs `helm template` with the namespace and the release name that Flux uses for the HelmRelease it
  writes, and `values.yaml` holds the values of that HelmRelease, patches included. It used the target namespace of the
  Release, the name of the HelmRelease and the values of the module before the patches. `valuesFrom` and the values
  files of a chart are not read.
- A Context with parents writes its status only when its phase, its parents or its values change.
- The CRD descriptions of `defaultHelmInterval` and `defaultPackageInterval` in the Config, and of
  `spec.package.interval` in the Release, give the defaults that apply: 30m for `defaultHelmInterval`, 5m for
  `spec.package.interval`, which the API server sets, and 30m for `defaultPackageInterval`, which applies to an interval
  of 0s.
- The deletion of a Release without `spec.protected` is refused until the controller has written its computed
  protection, which `status.printProtected` (column `PRT`) shows, with a message that says to set
  `spec.protected: false` to delete it anyway, as for a Release whose package never loads. A status without
  `printProtected` gets it at the next status write after the controller loads the package. A protection computed for an
  earlier package is not detected.
- The kustomize installer is removed: `make build-installer`, `config/_dist_/install.yaml` and the files of `config/`
  that only it read. It could not start the controller. The Helm charts install KuboCD.
- The Replication controller reports a refused request with the reason of the API server and without its message, in the
  status, the events and the log, as the other controllers do.
- The check of the dependencies of a Release reads one configuration, where it could accept one dependency by the
  previous configuration and another by the new one.
- A Release is reconciled when a Context it takes by default changes, also after a change of the default Contexts of the
  Configs, and the deletion of a Release no longer stops the reconciliation of the other Releases of its Contexts.
- The spec of a HelmRelease is built from one configuration, and a change of the Configs during the build no longer
  blames the `specPatch` of a module for an error of the configuration.
- Every Release is reconciled again once a change of the Configs is published, where a Release reconciled before the
  publication could keep the previous configuration until another change.
- `make docker-buildx` fails when the image build fails, and the publication of a commit with it.
- While the Ready condition of a HelmRelease is Unknown, as before an upgrade, the Release shows `Deploying...`, and no
  longer gives a Warning event with the message of the previous Helm action.
- Hardening: building the model of the templates of a Release returns an error, where it panicked, when the JSON of the
  Release does not convert to YAML.
- The `manifests.yaml` of `kubocd render` holds the manifests only, the debug lines of helm going to the standard error.
- The errors of the defaults of an OpenAPI schema name the property at fault from its own path.

# v0.4.0

- BREAKING: Package and Release templates can only call a fixed list of functions, whose result depends on their
  arguments only. The list is on the "Template functions" reference page of the documentation. Every other function is
  gone: the Sprig functions outside the list, among them `getHostByName`, `now`, `date`, `rand*`, `uuidv4`, `genCA`,
  `b64enc` and `contains`, the KuboCD functions `readFile`, `toToml`, `fromYamlArray` and `fromJsonArray`, and the
  `include`, `tpl` and `lookup` placeholders. A template calling one of them fails with `function "x" not defined`.
- BREAKING: `resolveDNS` is off by default, and only package templates can call it. The platform operator turns it on
  for every package of the cluster with the `controller.allowDNSLookups` value of the `kubocd-ctrl` chart, and
  `kubocd render` has the matching `--allowDNSLookups` flag. When off, a package calling it fails to render with
  `resolveDNS is disabled by platform policy`. The parameters of a Release never get it.
- BREAKING: A `${...}` sequence in a package or Release manifest stays literal. Neither the CLI nor the controller
  replaces it with an environment variable anymore. A CI pipeline prepares its substitutions before running
  `kubocd package`.
- BREAKING: Templates receive plain data only. `.ImageRedirector` is replaced by `.ImageRedirects`, the table of image
  redirects from the Configs. `imageRedirect` is called as before, with the root context (`.` or `$`).
- BREAKING: `keys` returns the keys sorted.
- BREAKING: `slice` is the text/template builtin, which takes integer indexes only, where the Sprig version converted
  them.
- Each template execution works on its own copy of the data. `set` and `sortAlpha` no longer change what another
  template, or another Release of the same package, sees.
- `printf` rejects the `%p` verb, which prints a memory address.
- A map with two keys that are the same once converted to strings (`1` and `"1"`, `true` and `"true"`) is an error in a
  manifest read by the CLI or the controller, in the rendered text of a template, and in a document read by `fromYaml`.
  One of the two values used to be kept at random. The keys are checked before the document is converted, so that the
  same document always gives the same result. A map key that cannot be converted to a string, such as `null`, gets a
  fixed message too.
- The value a Release gives to a `connectionRef` parameter is a connection name, never rendered again as a template.
  Only the templated default of the package schema is rendered.
- Template render errors no longer quote the data or the rendered text. They name the template, the place and the
  reason. A failing action is located by its line and column in the field, or in the `templateHeader`, which is then
  named. Invalid YAML is located by its line in the rendered text. A parse error keeps the message of text/template,
  which quotes the template only, and whose line counts from the first line of the `templateHeader`. The messages of
  text/template and of the Sprig functions at execution, which can print the value at fault, give way to a category such
  as `error calling regexReplaceAll`. The messages of the KuboCD functions, and those written with `fail` and
  `required`, are kept as written. A schema validation error on the parameters or the context no longer names a property
  the schema does not declare.
- Once the templates of a Release are rendered, the errors of building its HelmReleases (`specPatch`,
  `onFailureStrategy`), of reading, creating, updating or deleting them and the connections of its outputs, of reading
  or listing its input connections, and of checking its conditions no longer quote a rendered value either. They name
  the module, the field, or the index of the output, input or condition, and a category, such as
  `specPatch of module 'main' has a field that HelmRelease does not define`. From then on, a request refused by the API
  server gives the reason of the answer and the fields at fault, without its message, which can quote the value refused.
  This holds for the status, the events and the log of the controller, status updates of the Release included, for the
  input lookups of `kubocd render`, and for the deletion of the ClusterConnections of a deleted Release. A Release
  waiting for a condition still names the object it checks, but no longer quotes the CEL expression nor the message of
  the CEL evaluation, which can quote the object. A Release waiting for a connection or a role still names it. The
  messages copied from a HelmRelease (Helm) are shown as written.
- A Connection or a ClusterConnection whose values do not match its contract gets a message that names the place and the
  category of the failure, with the property names that the contract schema declares only:
  `validation error on values: (root): a property is not declared in the schema`. Values that do not decode and a
  missing contract get fixed messages, the latter naming `spec.contract`. When the API server refuses to read the
  contract or to update the status, their controllers give the reason and the fields of the answer only. A Release
  copies these messages into its status and events, as before.
- The images and the CLI binaries are built with Go 1.27.3 and `golang.org/x/net` v0.60.0, which fix the vulnerabilities
  that `govulncheck` reports in code called by KuboCD, such as HTTP/2, TLS and certificate verification. Building from
  source now requires Go 1.27.3 or later.
- `kubocd render`, `kubocd dump package`, `kubocd dump oci` and `kubocd dump helmRepository` refuse an archive entry
  whose name is not a relative path inside the target folder, or holds a backslash, and prevent archive paths from
  escaping that folder, including through existing symbolic links. Link entries are still skipped.
- The `controller.extraEnv` and `webhook.extraEnv` chart values add their entries to the `env` list of the container.
  Their indentation made the rendered Deployment invalid. The webhook pod now declares the volumes of
  `webhook.extraVolumes`, not only their mounts.

## Security

Before v0.4.0, KuboCD templates could disclose files and credentials readable by the controller or the host running
`kubocd render`. Manifest loading also expanded `${VAR}` from the controller or CLI environment. The v0.4.0 CLI also
refuses an archive entry that would be written outside the target folder, and v0.4.0 is built with the fixed
`golang.org/x/net` v0.60.0 and Go 1.27.3. Upgrade the controller and CLI to v0.4.0. If untrusted parties could create or
modify Releases, supply packages consumed by the controller, or provide manifests processed by the CLI, treat
credentials accessible through those paths as potentially exposed and rotate or revoke them.

## Upgrading from v0.3.x

- Before upgrading the controller, use the v0.4.0 CLI's `kubocd dump package <manifest>` to check package parsing
  without publishing an image. It rejects a template calling a function outside the list, and a manifest with map keys
  that are the same once converted to strings. This check does not execute templates or compile templated
  `connectionRef` defaults. Also test representative Releases with `kubocd render`. Upgrade consuming controllers before
  publishing packages that rely on the new literal `${...}` behaviour. Once the controller is upgraded, a Release whose
  package fails stays in error, its HelmReleases are left as they are, and the Releases depending on its roles wait.
- A package calling `resolveDNS` needs `controller.allowDNSLookups: true`, or the address written in its parameters or
  its context.
- A manifest relying on `${VAR}` substitution is prepared by the CI before `kubocd package`.
- A template reading `.ImageRedirector` reads `.ImageRedirects` instead. One calling `slice` with a non-integer index
  converts it with `int`.
- The message that v0.3.x wrote in the status of a Connection or a ClusterConnection, which can name a property of its
  values, is replaced when the connection controller of v0.4.0, which runs with the `connections` feature gate on,
  reconciles the connection and records its status. It reconciles every connection when it starts. A refused read of the
  contract or a refused patch of the status delays the replacement to a later reconciliation. The change of the
  connection triggers a reconciliation of its Release, which copies the new message once its HelmReleases are ready.
  Until then, the log of the controller at the V(1) level (the `debug` log level) can show the old message of the
  Release, and it shows it once more in the trace of the status update that replaces it. Events already emitted keep
  their text.
- Remove any top-level `extraVolumes` value used only to work around the webhook guard, keep volume definitions under
  `webhook.extraVolumes`, and remove any patches that corrected `extraEnv` indentation.

# v0.3.2

Add the connectionRef parameter

# v0.3.1

WARNING: All feature tagged as EXPERIMENTAL are under active development. Their resources, fields and behavior may
change, or be removed, in any future release without prior notice and without a migration path. Do not use for
production and be ready to modify any application using one of these features.

Tu use them, such feature must be explicitly enabled when deploying the Helm chart. See `controller.featureGates` in the
`values.yaml` file.

## Controller:

- EXPERIMENTAL: Implementation of Replication resources
- EXPERIMENTAL: Implementation of Connection sub system
- The Release.Status has been modified. Error message are reported in a single field, decreasing the need to dig inside
  child resources to retrieve errors.
- Internally now using helm v4 (Following up fluxCD)
- Updated go and go libraries dependencies to latest current version.

- Empty entries are pruned from generated values object.

  ```
  global:
      stuff:
        {{ if .Parameters.myVar }}
        config:
          foo: bar
        {{ end }}
  ```

  result in empty string ("") if `.Parameters.myVar` is false

  Previously, was:

  ```
  global:
      stuff: null
  ```

  NOTE: The pruning also removes entries explicitly set to `null`, as well as empty maps (`{}`), including inside a
  list. As a consequence, the Helm idiom `key: null`, which removes a value defined in the chart's `values.yaml` file,
  is not effective anymore. The chart default value is kept.

## CLI:

- On render command, the targetNamespace was not properly set in resulting 'manifests'. Fixed

## Upgrading from v0.3.0

**The CRDs must be applied manually, before upgrading the Helm chart.** They are shipped in the `crds/` folder of the
`kubocd-ctrl` chart, which Helm applies on `install`, but never on `upgrade`. As v0.3.1 both modifies the `Release` CRD
and adds new ones, a plain `helm upgrade` leaves the controller unable to work.

```
helm pull oci://quay.io/kubocd/charts/kubocd-ctrl --version v0.3.1 --untar
kubectl apply --server-side -f kubocd-ctrl/crds/crds.yaml
```

Skipping this step leads to one of the following:

- The controller exits at startup with `no matches for kind "Connection" in version "kubocd.kubotal.io/v1alpha1"`. The
  new `Contract`, `ClusterContract`, `Connection`, `ClusterConnection` and `Replication` CRDs must be present. Note the
  controller sets up watches and indexes on `Connection` and `ClusterConnection` whatever the value of
  `controller.featureGates`. So, having the `connections` feature gate off does NOT make these CRDs optional.
- Every `Release` status update is rejected with `Release "xxx" is invalid: status.missingDependency: Required value`,
  and no `Release` is reconciled anymore. This is because `Release.status.missingDependency` has been removed (replaced
  by `Release.status.message`) while it is a required field of the v0.3.0 CRD.

Other points to be aware of when upgrading:

- The `kubectl get releases` columns have changed: `Ready` is now `Rel.`, `Wait` is now `Message`, and a new `Out`
  column has been added. Scripts parsing this output must be adjusted.
- Explicit `null` values are now pruned from the generated values object (see below). A package relying on the Helm
  idiom `key: null` to remove a value defined in the chart's `values.yaml` will now keep the chart default. This may
  change the manifests generated for an already deployed `Release`.
- The `image.repository` Helm value does not default to `quay.io/kubocd/kubocd` anymore. The controller and webhook
  images are now published under `<registry>/exec/kubocd`, and the chart default is provided by the
  `kubotal_image_repository` annotation of the `Chart.yaml` file. A deployment pinning `image.repository` to the old
  value in its own values file must drop or update this setting.

# v0.3.0

Core

- A specific module name (`noname`) now allow the derivative components name to be build without the module name
  ([ref](https://www.kubocd.io/user-guide/140-under-the-hood/#naming_2))
- A mechanism to configure helmRelease deployment error has been implemented.
  ([ref](https://www.kubocd.io/user-guide/220-deployment-failure/))
- The `Release.spec.package.interval` is not mandatory anymore, with a default in global value.
- The `Release.spec.specPathByModule` attribute has bee removed, replaced by
  `Release.spec.moduleOverride[module].specPath`
  ([ref](https://www.kubocd.io/reference/510-release/#releasespecmoduleoverride)).
- Many default values are now configurable in a `config` resource
  ([ref](https://www.kubocd.io/reference/530-config/#configspec))

CLI

- Adding KCD*OCI*{REGISTRY}_USER and KCD_OCI_{REGISTRY}\_USER environment variable for alternate OCI registry
  authentification. ([ref](https://www.kubocd.io/user-guide/130-a-first-deployment/#package-build))
- When building a package with an helm chart from a Git repository, only charts related files are included (cf:
  https://helm.sh/docs/v3/topics/charts). A new `extraFilePrefixes` has been added to include other files if needed
  ([ref](https://www.kubocd.io/reference/500-package/#packagemodulesourcegit))
- A `helm dependency update` command is now performed during packaging for both local and git source.
- A new `kubocd dump config` has been added ([ref](https://www.kubocd.io/user-guide/180-kubocd-cli/#kubocd-dump-config))

Helm (`kubocd-ctrl` and `kubocd-wh`)

- Add `nodeSelector` and `tolerations`, to control deployment location.
- Add a `deployInControlPlane` shortcut, for cluster with standard layout.
- Change in `values.yaml` file layout: Configuration is now in `config.content` sub-element. And a `config.enabled` has
  been added. ([ref](https://www.kubocd.io/user-guide/170-context-and-config/#configuration-via-helm-chart))
