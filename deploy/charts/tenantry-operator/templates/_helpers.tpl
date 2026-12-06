{{- define "tenantry.labels" -}}
app.kubernetes.io/part-of: tenantry
app.kubernetes.io/managed-by: {{ .Release.Service }}
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version }}
{{- end }}

{{/* GOMEMLIMIT: 90% of resources.limits.memory (Mi or Gi), so that the Go
runtime collects harder before the kernel kills it; empty without a limit. */}}
{{- define "tenantry-operator.goMemLimit" -}}
{{- with (dig "limits" "memory" "" .Values.resources) | toString -}}
{{- $mi := 0 -}}
{{- if hasSuffix "Gi" . -}}{{- $mi = mul (trimSuffix "Gi" . | atoi) 1024 -}}
{{- else if hasSuffix "Mi" . -}}{{- $mi = trimSuffix "Mi" . | atoi -}}
{{- else -}}{{- fail "resources.limits.memory must be in Mi or Gi" -}}
{{- end -}}
{{- div (mul $mi 9) 10 }}MiB
{{- end -}}
{{- end }}
