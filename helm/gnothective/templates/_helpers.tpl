{{/*
_helpers.tpl — shared labels/name helpers (DRY) pre gnothective chart.
House style zrkadlí deploy/gnot-retention: app.kubernetes.io/name,
app.kubernetes.io/component, app.kubernetes.io/part-of=gnothective.

*/}}

{{/* Kanonické meno chartu (podľa Chart.yaml). */}}
{{- define "gnothective.name" -}}
{{ default "gnothective" .Chart.Name }}
{{- end -}}

{{/* Full labels block (app.kubernetes.io/* + app.kubernetes.io/instance). */}}
{{- define "gnothective.labels" -}}
app.kubernetes.io/name: {{ include "gnothective.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/component: backend
app.kubernetes.io/part-of: gnothective
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end -}}

{{/* Selector labels (stable identity, bez instance/managed-by). */}}
{{- define "gnothective.selectorLabels" -}}
app.kubernetes.io/name: {{ include "gnothective.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end -}}

{{/* ServiceAccount meno (values override alebo default). */}}
{{- define "gnothective.serviceAccountName" -}}
{{ default (include "gnothective.name" .) .Values.serviceAccount.name }}
{{- end -}}

{{/* Image string: [registry/]repository[:tag] — never a mutable :latest. */}}
{{- define "gnothective.image" -}}
{{- $img := .Values.image.repository -}}
{{- if .Values.image.registry -}}
{{- $img = printf "%s/%s" .Values.image.registry $img -}}
{{- end -}}
{{- if .Values.image.tag -}}
{{- $img = printf "%s:%s" $img .Values.image.tag -}}
{{- end -}}
{{- $img -}}
{{- end -}}
{{/* Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash */}}
