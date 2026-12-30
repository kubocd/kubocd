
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
Create a default fully qualified app name, to use as base bame for all webhook ressources.
*/}}
{{- define "kubocd.webhook.baseName" -}}
{{- $wh := .Values.webhook | default dict -}}
{{- if $wh.baseNameOverride }}
{{- regexReplaceAll "[-.]+$" ($wh.baseNameOverride | trunc 63) "" }}
{{- else }}
{{- include "kubocd.suffixedName" (dict "base" (include "kubocd.baseName" .) "suffix" "-webhook") }}
{{- end }}
{{- end }}

{{/*
Common labels
*/}}
{{- define "kubocd.webhook.labels" -}}
helm.sh/chart: {{ include "kubocd.chartName" . }}
{{- if .Chart.AppVersion }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
{{- end }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end }}


{{/*
webhook Selector labels
*/}}
{{- define "kubocd.webhook.selectorLabels" -}}
app.kubernetes.io/name: {{ include "kubocd.webhook.baseName" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}

{{/*
Create the name of the deployment to use
*/}}
{{- define "kubocd.webhook.deploymentName" -}}
{{- $wh := .Values.webhook | default dict -}}
{{- default (include "kubocd.webhook.baseName" .) $wh.deploymentName }}
{{- end }}

{{/*
Render the webhook container image reference (<repo>:<tag> or <repo>:<tag>@<digest>), nil-safe on .Values.image.
*/}}
{{- define "kubocd.webhook.image" -}}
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

{{/*
Strictly resolve a boolean value to normalized "true" or "false".
Input: dict "value" <value> "name" <values path used in error messages>.
Accepts nil (defaults to "false"), booleans, or Go strconv.ParseBool literals ("true", "false", "t", "f", "1", "0").
Fails chart rendering on any other value so RBAC, NetworkPolicy, and webhook flags cannot diverge.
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
Resolve networkPolicies.enabled (omitted under --reuse-values from <= v0.5.0 means "false").
*/}}
{{- define "kubocd.webhook.networkPolicies.enabled" -}}
{{- $np := .Values.networkPolicies | default dict -}}
{{- include "kubocd.strictBool" (dict "value" (index $np "enabled") "name" "networkPolicies.enabled") -}}
{{- end -}}

{{/*
Resolve webhook.metrics.enabled (omitted means "false").
*/}}
{{- define "kubocd.webhook.metrics.enabled" -}}
{{- $wh := .Values.webhook | default dict -}}
{{- $metrics := $wh.metrics | default dict -}}
{{- include "kubocd.strictBool" (dict "value" (index $metrics "enabled") "name" "webhook.metrics.enabled") -}}
{{- end -}}

{{/*
Resolve webhook.metrics.secured (omitted under --reuse-values means "false").
*/}}
{{- define "kubocd.webhook.metrics.secured" -}}
{{- $wh := .Values.webhook | default dict -}}
{{- $metrics := $wh.metrics | default dict -}}
{{- include "kubocd.strictBool" (dict "value" (index $metrics "secured") "name" "webhook.metrics.secured") -}}
{{- end -}}

{{/*
Resolve webhook.metrics.serviceMonitor.enabled (omitted means "false").
*/}}
{{- define "kubocd.webhook.metrics.serviceMonitor.enabled" -}}
{{- $wh := .Values.webhook | default dict -}}
{{- $metrics := $wh.metrics | default dict -}}
{{- $monitor := $metrics.serviceMonitor | default dict -}}
{{- include "kubocd.strictBool" (dict "value" (index $monitor "enabled") "name" "webhook.metrics.serviceMonitor.enabled") -}}
{{- end -}}

{{/*
Resolve webhook.deployInControlPlane (omitted means "false").
*/}}
{{- define "kubocd.webhook.deployInControlPlane" -}}
{{- $wh := .Values.webhook | default dict -}}
{{- include "kubocd.strictBool" (dict "value" (index $wh "deployInControlPlane") "name" "webhook.deployInControlPlane") -}}
{{- end -}}

{{/*
Resolve webhook.disableProbes (omitted means "false").
*/}}
{{- define "kubocd.webhook.disableProbes" -}}
{{- $wh := .Values.webhook | default dict -}}
{{- include "kubocd.strictBool" (dict "value" (index $wh "disableProbes") "name" "webhook.disableProbes") -}}
{{- end -}}

{{/* --------------------------------------------------------------------- rbac */}}

{{/*
Create the name of the service account to use
*/}}
{{- define "kubocd.webhook.serviceAccountName" -}}
{{- $wh := .Values.webhook | default dict -}}
{{- default (include "kubocd.webhook.baseName" .) $wh.serviceAccountName }}
{{- end }}

{{/*
Create the name of the associated role
*/}}
{{- define "kubocd.webhook.clusterRoleName" -}}
{{- $wh := .Values.webhook | default dict -}}
{{- default (include "kubocd.webhook.baseName" .) $wh.clusterRoleName }}
{{- end }}

{{/* --------------------------------------------------------------------- metrics */}}

{{/*
Create the name of the metrics services
*/}}
{{- define "kubocd.webhook.metrics.serviceName" -}}
{{- $wh := .Values.webhook | default dict -}}
{{- $metrics := $wh.metrics | default dict -}}
{{- default (include "kubocd.suffixedName" (dict "base" (include "kubocd.webhook.baseName" .) "suffix" "-metrics")) $metrics.serviceName }}
{{- end }}

{{/*
Create the name of the self-signed issuer for metrics certficate
*/}}
{{- define "kubocd.webhook.metrics.certificateSelfSignedIssuerName" -}}
{{- $wh := .Values.webhook | default dict -}}
{{- $metrics := $wh.metrics | default dict -}}
{{- default (include "kubocd.suffixedName" (dict "base" (include "kubocd.webhook.baseName" .) "suffix" "-metrics")) $metrics.certificateSelfSignedIssuerName }}
{{- end }}

{{/*
Create the name of the metrics tls certificate
*/}}
{{- define "kubocd.webhook.metrics.certificateName" -}}
{{- $wh := .Values.webhook | default dict -}}
{{- $metrics := $wh.metrics | default dict -}}
{{- default (include "kubocd.suffixedName" (dict "base" (include "kubocd.webhook.baseName" .) "suffix" "-metrics")) $metrics.certificateName }}
{{- end }}

{{/*
Create the name of the metrics tls secret
*/}}
{{- define "kubocd.webhook.metrics.secretName" -}}
{{- $wh := .Values.webhook | default dict -}}
{{- $metrics := $wh.metrics | default dict -}}
{{- default (include "kubocd.suffixedName" (dict "base" (include "kubocd.webhook.baseName" .) "suffix" "-metrics")) $metrics.secretName }}
{{- end }}


{{/*
Create the name of the metrics serviceMonitor
*/}}
{{- define "kubocd.webhook.metrics.serviceMonitor.name" -}}
{{- $wh := .Values.webhook | default dict -}}
{{- $metrics := $wh.metrics | default dict -}}
{{- $monitor := $metrics.serviceMonitor | default dict -}}
{{- default (include "kubocd.webhook.baseName" .) $monitor.name }}
{{- end }}


{{/* --------------------------------------------------------------------- webhook */}}

{{/*
Create the name of the self-signed issuer for webhook certficate
*/}}
{{- define "kubocd.webhook.certificateSelfSignedIssuerName" -}}
{{- $wh := .Values.webhook | default dict -}}
{{- default (include "kubocd.suffixedName" (dict "base" (include "kubocd.webhook.baseName" .) "suffix" "-webhook")) $wh.certificateSelfSignedIssuerName }}
{{- end }}

{{/*
Create the name of the webhook services
*/}}
{{- define "kubocd.webhook.serviceName" -}}
{{- $wh := .Values.webhook | default dict -}}
{{- default (include "kubocd.suffixedName" (dict "base" (include "kubocd.webhook.baseName" .) "suffix" "-webhook")) $wh.serviceName }}
{{- end }}

{{/*
Create the name of the webhook tls certificate
*/}}
{{- define "kubocd.webhook.certificateName" -}}
{{- $wh := .Values.webhook | default dict -}}
{{- default (include "kubocd.suffixedName" (dict "base" (include "kubocd.webhook.baseName" .) "suffix" "-webhook")) $wh.certificateName }}
{{- end }}

{{/*
Create the name of the webhook tls secret
*/}}
{{- define "kubocd.webhook.secretName" -}}
{{- $wh := .Values.webhook | default dict -}}
{{- default (include "kubocd.suffixedName" (dict "base" (include "kubocd.webhook.baseName" .) "suffix" "-webhook")) $wh.secretName }}
{{- end }}

{{/*
Create the name of the validating webhook configuration
*/}}
{{- define "kubocd.webhook.validatingWebhookConfiguration" -}}
{{- $wh := .Values.webhook | default dict -}}
{{- default (printf "%s-validating-webhook-configuration" (include "kubocd.webhook.baseName" .)) $wh.validatingWebhookConfiguration }}
{{- end }}
