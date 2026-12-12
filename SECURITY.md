# Security Policy

## Supported Versions

| Version     | Supported                     | Security Notes                                                                                                                                                                                                                                                                                                                                         |
| ----------- | ----------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------ |
| `v0.6.x`    | Yes                           | Hardened multi-tenant release: zero `Secret` and zero `ConfigMap` RBAC, zero `Secret`/`ConfigMap` read code, private-by-default `Connection` and `Context`, `Release.spec.outputAllowedNamespaces`, namespaced `RoleStore`, single-namespace packages, and chart source integrity lock.                                                                |
| `v0.5.x`    | Maintenance until `v0.6.0` GA | Fixes malformed duration denial-of-service (`v0.5.0`). `Replication`, `ClusterConnection`, and `Package.conditions` remain present, and `config/rbac/role.yaml` includes `secrets` and `configmaps` rules.                                                                                                                                             |
| `<= v0.4.3` | No (EOL)                      | End of life. Upgrade to `v0.6.x`. Versions prior to `v0.4.0` allowed template file/credential disclosure, manifest `${VAR}` environment expansion, and CLI archive path traversal (fixed in `v0.4.0`). Versions up to `v0.4.3` were vulnerable to invalid duration strings blocking Release listing (fixed in `v0.5.0`, see Legacy Remediation below). |

## Reporting a Vulnerability

Do **not** open public GitHub issues, discussions, or pull requests for suspected security vulnerabilities.

Report vulnerabilities privately by emailing **`security@kubotal.io`**. Once a release line is published on the public
GitHub repository, GitHub Private Vulnerability Reporting (Security Advisories) will also be enabled there as an
official private reporting channel.

Please include the following details in your report when available:

- Affected KuboCD component (`kubocd-ctrl`, `kubocd-wh`, or `kubocd` CLI) and exact version
- Kubernetes version and Flux (or GitOps driver) version
- Minimal reproduction manifests or step-by-step instructions
- Security impact assessment and affected trust boundary
- Suggested mitigation or fix, if known

### Response and Disclosure Commitments

- **Acknowledgement**: within 3 business days
- **Initial triage and severity assessment**: within 7 business days
- **Coordinated disclosure target**: within 90 days, or earlier once a fix and advisory are published
- **Credit**: reporters are credited in the advisory upon request

## Security Architecture Summary

KuboCD `v0.6.0` separates control-plane isolation from workload deployment policy:

1. **Zero `Secret` and Zero `ConfigMap` Access**: Neither `kubocd-ctrl` nor `kubocd-wh` holds any Kubernetes RBAC
   permission on `secrets` or `configmaps`, and the controller contains no code path that reads `Secret` or `ConfigMap`
   objects (`Replication` and `Package.conditions` were removed in `v0.6.0`).
2. **Zero Cluster-Scoped Data Objects**: `ClusterConnection` was removed in `v0.6.0`. The only remaining cluster-scoped
   CRD is `ClusterContract` (platform-controlled schema definitions, read-only for tenants).
3. **Private-by-Default Cross-Namespace Controls**: Both `Connection` and `Context` are private to their own namespace
   by default and require explicit `spec.allowedNamespaces` opt-in (exact DNS-1123 namespace names, no wildcards).
   Cross-namespace sharing of managed output `Connection`s is authorized exclusively by the `Release` author through
   `Release.spec.outputAllowedNamespaces`, with early revocation independent of package or Helm readiness. `RoleStore`
   matches `Release` roles within the same namespace by default, plus platform-configured `Config.spec.clusterRoles` and
   `Config.spec.trustedRoleNamespaces`.
4. **Single-Target Packages and Chart Source Integrity**: Every module of a package must target the Release's effective
   `targetNamespace`, and `specPatch` cannot redirect a Flux `HelmRelease` away from the Release's managed
   `HelmRepository`, chart name, or chart version.
5. **Clean Pass-Through to Flux and Argo CD**: `Release.spec.targetNamespace` and Helm deployment fields in `specPatch`
   pass through to Flux (or future Argo CD drivers), where cluster-enforced tenancy controls
   (`--no-cross-namespace-refs`, `--default-service-account`, namespace-scoped deployer `ServiceAccount`, or Argo CD
   `AppProject`) govern deployment execution.
6. **Hardened Runtime Defaults**: `kubocd-wh` is a stateless `DELETE`-only validating webhook with an empty
   `ClusterRole` (`rules: []`). Both controller and webhook pods run non-root with `readOnlyRootFilesystem: true`,
   `allowPrivilegeEscalation: false`, all Linux capabilities dropped, and `RuntimeDefault` seccomp. Metrics default to
   HTTPS with Bearer authentication when enabled, NetworkPolicies isolate Flux `source-controller` and the internal
   chart server, and package/Release templates run with a pure allowlisted function set and size/iteration bounds.

For full architectural details, mandatory shared-cluster prerequisites, residual risks, and complete permission tables,
see:

- [Multi-Tenant Trust Model](docs/security/trust-model.md)
- [RBAC Matrix and Zero-Secrets Verification](docs/security/rbac-matrix.md)

## Legacy Remediation (`<= v0.4.3`)

On KuboCD `v0.4.3` and earlier, a `Release` containing an invalid Go duration string in `spec.package.interval`,
`spec.package.timeout`, or `spec.moduleOverrides[].timeout` / `interval` could prevent the controller from listing
`Release` objects. This issue was fixed in `v0.5.0`.

On clusters still running `<= v0.4.3`, remediate an offending `Release` by patching the invalid duration field directly
with `kubectl`, then upgrade to `v0.6.x`:

```bash
kubectl -n <namespace> patch release <name> --type=merge -p '{"spec":{"package":{"interval":"5m"}}}'
```
