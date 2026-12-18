{{/*
Chart name.
*/}}
{{- define "pacwai.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{/*
Fully qualified app name.
*/}}
{{- define "pacwai.fullname" -}}
{{- if .Values.fullnameOverride -}}
{{- .Values.fullnameOverride | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- $name := default .Chart.Name .Values.nameOverride -}}
{{- if contains $name .Release.Name -}}
{{- .Release.Name | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- printf "%s-%s" .Release.Name $name | trunc 63 | trimSuffix "-" -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{/*
Common labels.
*/}}
{{- define "pacwai.labels" -}}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
{{ include "pacwai.selectorLabels" . }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end -}}

{{/*
Selector labels.
*/}}
{{- define "pacwai.selectorLabels" -}}
app.kubernetes.io/name: {{ include "pacwai.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end -}}

{{/*
Name of the Secret holding PACWAI_DB_URL / PACWAI_SECRET_KEY
(and POSTGRES_PASSWORD when the bundled database is enabled).
*/}}
{{- define "pacwai.secretName" -}}
{{- if .Values.secret.existingSecret -}}
{{- .Values.secret.existingSecret -}}
{{- else -}}
{{- include "pacwai.fullname" . -}}
{{- end -}}
{{- end -}}

{{/*
ServiceAccount name.
*/}}
{{- define "pacwai.serviceAccountName" -}}
{{- if .Values.serviceAccount.create -}}
{{- include "pacwai.fullname" . -}}
{{- else -}}
{{- default "default" .Values.serviceAccount.name -}}
{{- end -}}
{{- end -}}

{{/*
PACWAI_SECRET_KEY: explicit value, else the value persisted in the
existing Secret (lookup), else a fresh random one at install.
Preserving the generated key across upgrades keeps sessions valid.
*/}}
{{- define "pacwai.secretKey" -}}
{{- $provided := .Values.secret.values.secretKey -}}
{{- if $provided -}}
{{- $provided -}}
{{- else -}}
{{- $existing := (lookup "v1" "Secret" .Release.Namespace (include "pacwai.secretName" .)) -}}
{{- if and $existing $existing.data (hasKey $existing.data "PACWAI_SECRET_KEY") -}}
{{- $existing.data.PACWAI_SECRET_KEY | b64dec -}}
{{- else -}}
{{- randAlphaNum 48 -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{/*
POSTGRES_PASSWORD for the bundled database: explicit value, else the
value persisted in the existing Secret, else a fresh random one.
*/}}
{{- define "pacwai.postgresPassword" -}}
{{- if not .Values.postgres.enabled -}}
{{- fail "pacwai: bundled Postgres password requested with postgres.enabled=false" -}}
{{- end -}}
{{- $provided := .Values.secret.values.postgresPassword -}}
{{- if $provided -}}
{{- $provided -}}
{{- else -}}
{{- $existing := (lookup "v1" "Secret" .Release.Namespace (include "pacwai.secretName" .)) -}}
{{- if and $existing $existing.data (hasKey $existing.data "POSTGRES_PASSWORD") -}}
{{- $existing.data.POSTGRES_PASSWORD | b64dec -}}
{{- else -}}
{{- randAlphaNum 24 -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{/*
PACWAI_DB_URL: bundled Postgres DSN or the provided external URL.
Takes (dict "Root" . "Pass" <rendered password>) — the password is
rendered ONCE by the caller and passed in: calling
pacwai.postgresPassword from two templates would generate TWO different
random passwords on a fresh install (randAlphaNum per call), leaving
Postgres initdb'd with one and the DSN carrying the other — the bundled
stack would never authenticate (found by the first kind deployment).
*/}}
{{- define "pacwai.dbUrl" -}}
{{- $root := .Root -}}
{{- if $root.Values.postgres.enabled -}}
{{- printf "postgres://%s:%s@%s-postgres:%v/%s?sslmode=disable" $root.Values.postgres.user .Pass (include "pacwai.fullname" $root) $root.Values.postgres.port $root.Values.postgres.database -}}
{{- else -}}
{{- if not $root.Values.postgres.external.url -}}
{{- fail "pacwai: postgres.external.url is required when postgres.enabled=false" -}}
{{- else -}}
{{- $root.Values.postgres.external.url -}}
{{- end -}}
{{- end -}}
{{- end -}}
