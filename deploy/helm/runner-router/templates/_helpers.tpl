{{- define "runner-router.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" }}
{{- end }}

{{- define "runner-router.fullname" -}}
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

{{- define "runner-router.selectorLabels" -}}
app.kubernetes.io/name: {{ include "runner-router.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}

{{- define "runner-router.labels" -}}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
{{ include "runner-router.selectorLabels" . }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end }}

{{- define "runner-router.image" -}}
{{- $tag := default .Chart.AppVersion .Values.image.tag -}}
{{- if .Values.image.digest -}}
{{ .Values.image.repository }}:{{ $tag }}@{{ .Values.image.digest }}
{{- else -}}
{{ .Values.image.repository }}:{{ $tag }}
{{- end -}}
{{- end }}

{{- define "runner-router.secretName" -}}
{{- default (include "runner-router.fullname" .) .Values.github.existingSecret }}
{{- end }}

{{- define "runner-router.validate" -}}
{{- $_ := required "github.org is required" .Values.github.org -}}
{{- $_ := required "failSafePool is required (a pool's name)" .Values.failSafePool -}}
{{- if not .Values.pools }}{{ fail "pools must list at least one pool" }}{{ end -}}
{{- $names := list -}}
{{- range .Values.pools }}{{ $names = append $names .name }}{{ end -}}
{{- if not (has .Values.failSafePool $names) }}{{ fail (printf "failSafePool %q is not a pool name" .Values.failSafePool) }}{{ end -}}
{{- if not (has .Values.github.auth (list "app" "token")) }}{{ fail "github.auth must be app or token" }}{{ end -}}
{{- if not (has .Values.variableScope (list "organization" "repository")) }}{{ fail "variableScope must be organization or repository" }}{{ end -}}
{{- if not .Values.github.existingSecret -}}
{{- if eq .Values.github.auth "app" -}}
{{- if not (and .Values.github.app.id .Values.github.app.installationId .Values.github.app.privateKey) }}{{ fail "set github.existingSecret, or github.app.id, installationId and privateKey" }}{{ end -}}
{{- else if not .Values.github.token }}{{ fail "set github.existingSecret or github.token" }}{{ end -}}
{{- end -}}
{{- end }}
