
{{/*
Create a default fully qualified app name, to use as base bame for all ressources.
Use the release name by default
We truncate at 63 chars because some Kubernetes name fields are limited to this (by the DNS naming spec).
*/}}
{{- define "kubocd.baseName" -}}
{{- if .Values.baseNameOverride }}
{{- regexReplaceAll "[-.]+$" (.Values.baseNameOverride | trunc 63) "" }}
{{- else }}
{{- regexReplaceAll "[-.]+$" (.Release.Name | trunc 63) "" }}
{{- end }}
{{- end }}

{{/*
Append a suffix to a base name while keeping the full Kubernetes DNS-1035 / label name <= 63 bytes.
Input: dict "base" <baseName> "suffix" <suffix>.
*/}}
{{- define "kubocd.suffixedName" -}}
{{- $base := .base -}}
{{- $suffix := .suffix -}}
{{- $max := int (sub 63 (len $suffix)) -}}
{{- $prefix := regexReplaceAll "[-.]+$" ($base | trunc $max) "" -}}
{{- regexReplaceAll "[-.]+$" (printf "%s%s" $prefix $suffix | trunc 63) "" -}}
{{- end -}}

{{/*
Create chart name and version as used by the chart label.
*/}}
{{- define "kubocd.chartName" -}}
{{- printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
{{- end }}


{{/*
Create a default fully qualified app name, to use as base bame for all controller ressources.
*/}}
{{- define "kubocd.controller.baseName" -}}
{{- $ctrl := .Values.controller | default dict -}}
{{- if $ctrl.baseNameOverride }}
{{- regexReplaceAll "[-.]+$" ($ctrl.baseNameOverride | trunc 63) "" }}
{{- else }}
{{- include "kubocd.suffixedName" (dict "base" (include "kubocd.baseName" .) "suffix" "-controller") }}
{{- end }}
{{- end }}

{{/*
Common labels
*/}}
{{- define "kubocd.controller.labels" -}}
helm.sh/chart: {{ include "kubocd.chartName" . }}
{{- if .Chart.AppVersion }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
{{- end }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end }}


{{/*
Controller Selector labels
*/}}
{{- define "kubocd.controller.selectorLabels" -}}
app.kubernetes.io/name: {{ include "kubocd.controller.baseName" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}

{{/*
Create the name of the deployment to use
*/}}
{{- define "kubocd.controller.deploymentName" -}}
{{- $ctrl := .Values.controller | default dict -}}
{{- default (include "kubocd.controller.baseName" .) $ctrl.deploymentName }}
{{- end }}

{{/*
Render the controller container image reference (<repo>:<tag> or <repo>:<tag>@<digest>), nil-safe on .Values.image.
*/}}
{{- define "kubocd.controller.image" -}}
{{- $img := .Values.image | default dict -}}
{{- $repo := (index $img "repository") | default .Chart.Annotations.kubotal_image_repository -}}
{{- $tag := (index $img "tag") | default .Chart.AppVersion -}}
{{- $digestRaw := index $img "digest" -}}
{{- if and (not (kindIs "invalid" $digestRaw)) (ne (toString $digestRaw) "") -}}
  {{- $digest := toString $digestRaw -}}
  {{- if not (regexMatch "^sha256:[0-9a-f]{64}$" $digest) -}}
    {{- fail (printf "invalid value %q for image.digest: expected sha256:<64 lowercase hex>" $digest) -}}
  {{- end -}}
  {{- printf "%s:%s@%s" $repo $tag $digest -}}
{{- else -}}
  {{- printf "%s:%s" $repo $tag -}}
{{- end -}}
{{- end }}

{{/* --------------------------------------------------------------------- rbac */}}

{{/*
Create the name of the service account to use
*/}}
{{- define "kubocd.controller.serviceAccountName" -}}
{{- $ctrl := .Values.controller | default dict -}}
{{- default (include "kubocd.controller.baseName" .) $ctrl.serviceAccountName }}
{{- end }}

{{/*
Create the name of the associated role
*/}}
{{- define "kubocd.controller.clusterRoleName" -}}
{{- $ctrl := .Values.controller | default dict -}}
{{- default (include "kubocd.controller.baseName" .) $ctrl.clusterRoleName }}
{{- end }}

{{/* --------------------------------------------------------------------- metrics */}}

{{/*
Create the name of the metrics services
*/}}
{{- define "kubocd.controller.metrics.serviceName" -}}
{{- $ctrl := .Values.controller | default dict -}}
{{- $metrics := $ctrl.metrics | default dict -}}
{{- default (include "kubocd.suffixedName" (dict "base" (include "kubocd.controller.baseName" .) "suffix" "-metrics")) $metrics.serviceName }}
{{- end }}

{{/*
Create the name of the self-signed issuer for metrics certficate
*/}}
{{- define "kubocd.controller.metrics.certificateSelfSignedIssuerName" -}}
{{- $ctrl := .Values.controller | default dict -}}
{{- $metrics := $ctrl.metrics | default dict -}}
{{- default (include "kubocd.suffixedName" (dict "base" (include "kubocd.controller.baseName" .) "suffix" "-metrics")) $metrics.certificateSelfSignedIssuerName }}
{{- end }}

{{/*
Create the name of the metrics tls certificate
*/}}
{{- define "kubocd.controller.metrics.certificateName" -}}
{{- $ctrl := .Values.controller | default dict -}}
{{- $metrics := $ctrl.metrics | default dict -}}
{{- default (include "kubocd.suffixedName" (dict "base" (include "kubocd.controller.baseName" .) "suffix" "-metrics")) $metrics.certificateName }}
{{- end }}

{{/*
Create the name of the metrics tls secret
*/}}
{{- define "kubocd.controller.metrics.secretName" -}}
{{- $ctrl := .Values.controller | default dict -}}
{{- $metrics := $ctrl.metrics | default dict -}}
{{- default (include "kubocd.suffixedName" (dict "base" (include "kubocd.controller.baseName" .) "suffix" "-metrics")) $metrics.secretName }}
{{- end }}


{{/*
Create the name of the metrics serviceMonitor
*/}}
{{- define "kubocd.controller.metrics.serviceMonitor.name" -}}
{{- $ctrl := .Values.controller | default dict -}}
{{- $metrics := $ctrl.metrics | default dict -}}
{{- $monitor := $metrics.serviceMonitor | default dict -}}
{{- default (include "kubocd.controller.baseName" .) $monitor.name }}
{{- end }}

{{/* --------------------------------------------------------------------- helm-respitory */}}

{{/*
Create the name of the helm repository services
*/}}
{{- define "kubocd.controller.helm-repository.serviceName" -}}
{{- $ctrl := .Values.controller | default dict -}}
{{- $hr := $ctrl.helmRepository | default dict -}}
{{- default (include "kubocd.suffixedName" (dict "base" (include "kubocd.controller.baseName" .) "suffix" "-helm-repository")) $hr.serviceName }}
{{- end }}

{{/*
Strictly resolve a boolean value to normalized "true" or "false".
Input: dict "value" <value> "name" <values path used in error messages>.
Accepts nil (defaults to "false"), booleans, or Go strconv.ParseBool literals ("true", "false", "t", "f", "1", "0").
Fails chart rendering on any other value so RBAC and controller flags cannot diverge.
*/}}
{{- define "kubocd.strictBool" -}}
{{- $val := .value -}}
{{- if kindIs "invalid" $val -}}
false
{{- else -}}
  {{- $norm := lower (toString $val) -}}
  {{- if or (eq $norm "true") (eq $norm "t") (eq $norm "1") -}}
true
  {{- else if or (eq $norm "false") (eq $norm "f") (eq $norm "0") -}}
false
  {{- else -}}
    {{- fail (printf "invalid value %q for %s: expected true or false" (toString $val) .name) -}}
  {{- end -}}
{{- end -}}
{{- end -}}

{{/*
Resolve controller.featureGates.connections (omitted means "false").
*/}}
{{- define "kubocd.controller.featureGate.connections" -}}
{{- $featureGates := .Values.controller.featureGates | default dict -}}
{{- include "kubocd.strictBool" (dict "value" (index $featureGates "connections") "name" "controller.featureGates.connections") -}}
{{- end -}}

{{/*
Resolve controller.security.restrictPackageSources (omitted means "false").
*/}}
{{- define "kubocd.controller.restrictPackageSources" -}}
{{- $security := .Values.controller.security | default dict -}}
{{- include "kubocd.strictBool" (dict "value" (index $security "restrictPackageSources") "name" "controller.security.restrictPackageSources") -}}
{{- end -}}

{{/*
Resolve controller.enabled (omitted means "false").
*/}}
{{- define "kubocd.controller.enabled" -}}
{{- $ctrl := .Values.controller | default dict -}}
{{- include "kubocd.strictBool" (dict "value" (index $ctrl "enabled") "name" "controller.enabled") -}}
{{- end -}}

{{/*
Resolve controller.allowDNSLookups (omitted means "false").
*/}}
{{- define "kubocd.controller.allowDNSLookups" -}}
{{- $ctrl := .Values.controller | default dict -}}
{{- include "kubocd.strictBool" (dict "value" (index $ctrl "allowDNSLookups") "name" "controller.allowDNSLookups") -}}
{{- end -}}

{{/*
Resolve controller.metrics.enabled (omitted means "false").
*/}}
{{- define "kubocd.controller.metrics.enabled" -}}
{{- $ctrl := .Values.controller | default dict -}}
{{- $metrics := $ctrl.metrics | default dict -}}
{{- include "kubocd.strictBool" (dict "value" (index $metrics "enabled") "name" "controller.metrics.enabled") -}}
{{- end -}}

{{/*
Resolve controller.metrics.secured (omitted under --reuse-values means "false").
*/}}
{{- define "kubocd.controller.metrics.secured" -}}
{{- $ctrl := .Values.controller | default dict -}}
{{- $metrics := $ctrl.metrics | default dict -}}
{{- include "kubocd.strictBool" (dict "value" (index $metrics "secured") "name" "controller.metrics.secured") -}}
{{- end -}}

{{/*
Resolve controller.metrics.serviceMonitor.enabled (omitted means "false").
*/}}
{{- define "kubocd.controller.metrics.serviceMonitor.enabled" -}}
{{- $ctrl := .Values.controller | default dict -}}
{{- $metrics := $ctrl.metrics | default dict -}}
{{- $monitor := $metrics.serviceMonitor | default dict -}}
{{- include "kubocd.strictBool" (dict "value" (index $monitor "enabled") "name" "controller.metrics.serviceMonitor.enabled") -}}
{{- end -}}

{{/*
Resolve networkPolicies.enabled (omitted under --reuse-values means "false").
*/}}
{{- define "kubocd.controller.networkPolicies.enabled" -}}
{{- $np := .Values.networkPolicies | default dict -}}
{{- include "kubocd.strictBool" (dict "value" (index $np "enabled") "name" "networkPolicies.enabled") -}}
{{- end -}}

{{/*
Resolve controller.deployInControlPlane (omitted means "false").
*/}}
{{- define "kubocd.controller.deployInControlPlane" -}}
{{- $ctrl := .Values.controller | default dict -}}
{{- include "kubocd.strictBool" (dict "value" (index $ctrl "deployInControlPlane") "name" "controller.deployInControlPlane") -}}
{{- end -}}

{{/*
Resolve controller.disableProbes (omitted means "false").
*/}}
{{- define "kubocd.controller.disableProbes" -}}
{{- $ctrl := .Values.controller | default dict -}}
{{- include "kubocd.strictBool" (dict "value" (index $ctrl "disableProbes") "name" "controller.disableProbes") -}}
{{- end -}}

{{/*
Resolve config.enabled (omitted means "false").
*/}}
{{- define "kubocd.config.enabled" -}}
{{- $cfg := .Values.config | default dict -}}
{{- include "kubocd.strictBool" (dict "value" (index $cfg "enabled") "name" "config.enabled") -}}
{{- end -}}

{{/*
Resolve controller.security.executionIdentity (omitted or empty means disabled).
Validates that non-empty values are valid DNS-1123 subdomain ServiceAccount names (<= 253 chars).
*/}}
{{- define "kubocd.controller.executionIdentity" -}}
{{- $security := .Values.controller.security | default dict -}}
{{- $val := index $security "executionIdentity" -}}
{{- if kindIs "invalid" $val -}}
{{- else if not (kindIs "string" $val) -}}
  {{- fail (printf "invalid value %v for controller.security.executionIdentity: expected a Kubernetes ServiceAccount name string" $val) -}}
{{- else if ne $val "" -}}
  {{- if not (and (le (len $val) 253) (regexMatch "^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$" $val)) -}}
    {{- fail (printf "invalid value %q for controller.security.executionIdentity: expected a valid DNS-1123 subdomain ServiceAccount name" $val) -}}
  {{- end -}}
  {{- $val -}}
{{- end -}}
{{- end -}}

{{/*
Parse a Kubernetes byte quantity (plain integer bytes, binary Ki/Mi/Gi/Ti/Pi, or decimal k/M/G/T/P) into exact integer bytes.
Input: dict "value" <quantity> "name" <values path used in error messages>.
*/}}
{{- define "kubocd.parseQuantityBytes" -}}
{{- $val := .value -}}
{{- $name := .name -}}
{{- if or (kindIs "invalid" $val) (kindIs "bool" $val) (eq (toString $val) "") -}}
  {{- fail (printf "invalid value %q for %s: expected a Kubernetes byte quantity (for example 200Mi or 1Gi)" (toString $val) $name) -}}
{{- end -}}
{{- $raw := "" -}}
{{- if or (kindIs "float64" $val) (kindIs "int" $val) (kindIs "int64" $val) -}}
  {{- if ne (float64 $val) (float64 (int64 $val)) -}}
    {{- fail (printf "invalid value %v for %s: plain byte quantities must be integers" $val $name) -}}
  {{- end -}}
  {{- $raw = printf "%d" (int64 $val) -}}
{{- else if kindIs "string" $val -}}
  {{- $raw = $val -}}
{{- else -}}
  {{- fail (printf "invalid value %q for %s: expected a Kubernetes byte quantity" (toString $val) $name) -}}
{{- end -}}
{{- if not (regexMatch "^([0-9]+(\\.[0-9]+)?)(Ki|Mi|Gi|Ti|Pi|k|M|G|T|P)?$" $raw) -}}
  {{- fail (printf "invalid value %q for %s: expected a positive Kubernetes byte quantity (Ki, Mi, Gi, Ti, Pi, k, M, G, T, P, or plain integer bytes)" $raw $name) -}}
{{- end -}}
{{- $unit := regexFind "(Ki|Mi|Gi|Ti|Pi|k|M|G|T|P)$" $raw -}}
{{- $numStr := trimSuffix $unit $raw -}}
{{- $mult := int64 1 -}}
{{- if eq $unit "Ki" -}}{{- $mult = int64 1024 -}}
{{- else if eq $unit "Mi" -}}{{- $mult = int64 1048576 -}}
{{- else if eq $unit "Gi" -}}{{- $mult = int64 1073741824 -}}
{{- else if eq $unit "Ti" -}}{{- $mult = int64 1099511627776 -}}
{{- else if eq $unit "Pi" -}}{{- $mult = int64 1125899906842624 -}}
{{- else if eq $unit "k" -}}{{- $mult = int64 1000 -}}
{{- else if eq $unit "M" -}}{{- $mult = int64 1000000 -}}
{{- else if eq $unit "G" -}}{{- $mult = int64 1000000000 -}}
{{- else if eq $unit "T" -}}{{- $mult = int64 1000000000000 -}}
{{- else if eq $unit "P" -}}{{- $mult = int64 1000000000000000 -}}
{{- end -}}
{{- $maxSafe := int64 4503599627370496 -}}
{{- $bytes := int64 0 -}}
{{- if contains "." $numStr -}}
  {{- if eq $unit "" -}}
    {{- fail (printf "invalid value %q for %s: plain byte quantities without a unit suffix must be integers" $raw $name) -}}
  {{- end -}}
  {{- $f := mulf (float64 $numStr) (float64 $mult) -}}
  {{- if or (le $f 0.0) (gt $f (float64 $maxSafe)) -}}
    {{- fail (printf "invalid value %q for %s: byte quantity out of supported range" $raw $name) -}}
  {{- end -}}
  {{- $bytes = int64 $f -}}
{{- else -}}
  {{- if not (regexMatch "^[1-9][0-9]{0,16}$" $numStr) -}}
    {{- fail (printf "invalid value %q for %s: quantity must be positive without leading zeros" $raw $name) -}}
  {{- end -}}
  {{- $n := int64 $numStr -}}
  {{- if gt $n (div $maxSafe $mult) -}}
    {{- fail (printf "invalid value %q for %s: byte quantity out of supported range" $raw $name) -}}
  {{- end -}}
  {{- $bytes = mul $n $mult -}}
{{- end -}}
{{- printf "%d" $bytes -}}
{{- end -}}

{{/*
Resolve controller.maxServerPublishedBytes, bounded by controller.volumeSize.works minus 80 MiB (83886080 bytes:
60 MiB transient staging at the default package limits, 20 MiB archive + 40 MiB extracted content,
plus 20 MiB filesystem headroom). When raising --maxPackageArtifactSize or --maxPackageContentSize through
controller.additionalArgs, raise controller.volumeSize.works and set controller.maxServerPublishedBytes
explicitly (for example 125829120, its derived default), so the extra space goes to staging instead of published charts.
When controller.maxServerPublishedBytes is unset or empty, derives worksBytes - 80 MiB automatically.
Fails chart rendering if worksBytes <= 80 MiB or if an explicit maxServerPublishedBytes exceeds worksBytes - 80 MiB.
*/}}
{{- define "kubocd.controller.maxServerPublishedBytes" -}}
{{- $vol := .Values.controller.volumeSize | default dict -}}
{{- $worksBytes := int64 (include "kubocd.parseQuantityBytes" (dict "value" (index $vol "works") "name" "controller.volumeSize.works")) -}}
{{- $reserveBytes := int64 83886080 -}}
{{- if le $worksBytes $reserveBytes -}}
  {{- fail (printf "invalid controller.volumeSize.works %q (%d bytes): must exceed 80Mi (83886080 bytes) to reserve 60 MiB for staging and 20 MiB headroom" (toString (index $vol "works")) $worksBytes) -}}
{{- end -}}
{{- $maxAllowed := sub $worksBytes $reserveBytes -}}
{{- $val := .Values.controller.maxServerPublishedBytes -}}
{{- if and (not (kindIs "invalid" $val)) (ne (toString $val) "") -}}
  {{- $str := "" -}}
  {{- if or (kindIs "float64" $val) (kindIs "int" $val) (kindIs "int64" $val) -}}
    {{- if ne (float64 $val) (float64 (int64 $val)) -}}
      {{- fail (printf "invalid value %v for controller.maxServerPublishedBytes: expected a positive integer number of bytes" $val) -}}
    {{- end -}}
    {{- $str = printf "%d" (int64 $val) -}}
  {{- else if kindIs "string" $val -}}
    {{- $str = $val -}}
  {{- end -}}
  {{- if not (regexMatch "^[1-9][0-9]{0,16}$" $str) -}}
    {{- fail (printf "invalid value %q for controller.maxServerPublishedBytes: expected a positive integer number of bytes" (toString $val)) -}}
  {{- end -}}
  {{- $explicit := int64 $str -}}
  {{- if gt $explicit $maxAllowed -}}
    {{- fail (printf "invalid controller.maxServerPublishedBytes %d: must not exceed controller.volumeSize.works minus 80Mi (%d bytes)" $explicit $maxAllowed) -}}
  {{- end -}}
  {{- printf "%d" $explicit -}}
{{- else -}}
  {{- printf "%d" $maxAllowed -}}
{{- end -}}
{{- end -}}


