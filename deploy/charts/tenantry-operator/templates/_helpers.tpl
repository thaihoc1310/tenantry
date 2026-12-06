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
{{- if not (regexMatch "^[0-9]+(Mi|Gi)$" .) -}}
{{- fail "resources.limits.memory must be a whole number of Mi or Gi" -}}
{{- end -}}
{{- $mi := 0 -}}
{{- if hasSuffix "Gi" . -}}{{- $mi = mul (trimSuffix "Gi" . | atoi) 1024 -}}
{{- else -}}{{- $mi = trimSuffix "Mi" . | atoi -}}
{{- end -}}
{{- div (mul $mi 9) 10 }}MiB
{{- end -}}
{{- end }}
