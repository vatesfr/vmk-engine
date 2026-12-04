{{- define "vmk-engine.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" }}
{{- end }}

{{- define "vmk-engine.fullname" -}}
{{- if .Values.fullnameOverride }}
{{- .Values.fullnameOverride | trunc 63 | trimSuffix "-" }}
{{- else }}
{{- $name := default .Chart.Name .Values.nameOverride }}
{{- if contains $name .Release.Name }}
{{- .Release.Name | trunc 63 | trimSuffix "-" }}
{{- else }}
{{- printf "%s-%s" .Release.Name $name | trunc 63 | trimSuffix "-" }}
{{- end }}
{{- end }}
{{- end }}

{{- define "vmk-engine.labels" -}}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" }}
{{ include "vmk-engine.selectorLabels" . }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- if .Chart.AppVersion }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
{{- end }}
{{- end }}

{{- define "vmk-engine.selectorLabels" -}}
app.kubernetes.io/name: {{ include "vmk-engine.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}

{{- define "vmk-engine.serviceAccountName" -}}
{{- if .Values.serviceAccount.create }}
{{- default (include "vmk-engine.fullname" .) .Values.serviceAccount.name }}
{{- else }}
{{- default "default" .Values.serviceAccount.name }}
{{- end }}
{{- end }}

{{- define "vmk-engine.targetNamespace" -}}
{{- default .Release.Namespace .Values.config.namespace }}
{{- end }}

{{- define "vmk-engine.tlsSecretName" -}}
{{- if .Values.tls.existingSecret }}
{{- .Values.tls.existingSecret }}
{{- else if .Values.tls.certManager.enabled }}
{{- printf "%s-tls" (include "vmk-engine.fullname" .) }}
{{- else }}
{{- fail "tls.enabled requires tls.certManager.enabled or tls.existingSecret" }}
{{- end }}
{{- end }}

{{/* Secret and key of the client CA bundle, mounted without the CA key. */}}
{{- define "vmk-engine.clientCASecretName" -}}
{{- if .Values.tls.clientAuth.existingCASecret }}
{{- .Values.tls.clientAuth.existingCASecret }}
{{- else if .Values.tls.clientAuth.certManager.enabled }}
{{- printf "%s-client-ca" (include "vmk-engine.fullname" .) }}
{{- else }}
{{- fail "tls.clientAuth.enabled requires tls.clientAuth.certManager.enabled or tls.clientAuth.existingCASecret" }}
{{- end }}
{{- end }}

{{- define "vmk-engine.clientCASecretKey" -}}
{{- if .Values.tls.clientAuth.existingCASecret }}
{{- .Values.tls.clientAuth.existingCASecretKey }}
{{- else }}
{{- /* The CA certificate itself; the Secret also holds its key, never mounted. */ -}}
tls.crt
{{- end }}
{{- end }}

{{- define "vmk-engine.clientAuthEnabled" -}}
{{- if and .Values.tls.enabled .Values.tls.clientAuth.enabled }}true{{ end }}
{{- end }}

{{- define "vmk-engine.clientCertRenewalEnabled" -}}
{{- if and (include "vmk-engine.clientAuthEnabled" .) .Values.tls.clientAuth.renewal.enabled }}true{{ end }}
{{- end }}

{{/* Issuer that signs client certificate renewals. */}}
{{- define "vmk-engine.clientCertIssuerName" -}}
{{- if .Values.tls.clientAuth.renewal.issuerRef.name }}
{{- .Values.tls.clientAuth.renewal.issuerRef.name }}
{{- else if and .Values.tls.clientAuth.certManager.enabled (not .Values.tls.clientAuth.existingCASecret) }}
{{- printf "%s-client-ca" (include "vmk-engine.fullname" .) }}
{{- else }}
{{- fail "the chart does not create the client CA: set tls.clientAuth.renewal.issuerRef.name to the cert-manager issuer of that CA, or tls.clientAuth.renewal.enabled=false" }}
{{- end }}
{{- end }}

{{- define "vmk-engine.portName" -}}
{{- if .Values.tls.enabled }}https{{ else }}http{{ end }}
{{- end }}

{{/* Probe from values, switched to HTTPS when TLS is enabled. */}}
{{- define "vmk-engine.probe" -}}
{{- $probe := deepCopy .probe }}
{{- if and .root.Values.tls.enabled $probe.httpGet }}
{{- $_ := set $probe.httpGet "scheme" "HTTPS" }}
{{- if eq (toString $probe.httpGet.port) "http" }}
{{- $_ := set $probe.httpGet "port" "https" }}
{{- end }}
{{- end }}
{{- toYaml $probe }}
{{- end }}

{{- define "vmk-engine.servicePort" -}}
{{- .Values.service.port | default (ternary 443 80 .Values.tls.enabled) }}
{{- end }}
