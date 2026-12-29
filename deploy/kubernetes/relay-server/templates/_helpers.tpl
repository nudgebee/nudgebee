{{- define "imageName" -}}
{{- $registry := (default .Values.global.image.registry .Values.image.registry) -}}
{{- if $registry -}}
{{- if contains $registry .Values.image.repository -}}
{{- printf "%s:%s" .Values.image.repository .Values.image.tag -}}
{{- else -}}
{{- printf "%s/%s:%s" $registry .Values.image.repository .Values.image.tag -}}
{{- end -}}
{{- else -}}
{{- printf "%s:%s" .Values.image.repository .Values.image.tag -}}
{{- end -}}
{{- end }}


{{/*
Expand the name of the chart.
*/}}
{{- define "relay-server.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Create a default fully qualified app name.
We truncate at 63 chars because some Kubernetes name fields are limited to this (by the DNS naming spec).
If release name contains chart name it will be used as a full name.
*/}}
{{- define "relay-server.fullname" -}}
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

{{/*
Create chart name and version as used by the chart label.
*/}}
{{- define "relay-server.chart" -}}
{{- printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Common labels
*/}}
{{- define "relay-server.labels" -}}
helm.sh/chart: {{ include "relay-server.chart" . }}
{{ include "relay-server.selectorLabels" . }}
{{- if .Chart.AppVersion }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
{{- end }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end }}

{{/*
Selector labels
*/}}
{{- define "relay-server.selectorLabels" -}}
app.kubernetes.io/name: {{ include "relay-server.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}

{{/*
Create the name of the service account to use
*/}}
{{- define "relay-server.serviceAccountName" -}}
{{- if .Values.serviceAccount.create }}
{{- default (include "relay-server.fullname" .) .Values.serviceAccount.name }}
{{- else }}
{{- default "default" .Values.serviceAccount.name }}
{{- end }}
{{- end }}


{{/*
Create the name of the rollbinding
*/}}
{{- define "relay-server.rollbindingName" -}}
{{- if .Values.serviceAccount.create }}
{{- printf "%s-%s-rollbinding" (include "relay-server.fullname" .) .Release.Namespace  | replace "+" "_" | trunc 63 | trimSuffix "-" }}
{{- end }}
{{- end }}

{{- define "nudgebee.secretName" -}}
  {{- $name := .Values.global.existingNudgebeeSecretName | default .Values.secretName -}}
  {{- default $name "nudgebee" -}}
{{- end -}}

{{/*
Init container image. A bare name:tag is composed onto global.initImages.registry,
falling back to global.image.registry. A value with a path is used as is, so an
override that sets a full ref keeps working.
*/}}
{{- define "initImage.postgres" -}}
{{- $ref := .Values.global.initImages.postgres -}}
{{- $registry := trimSuffix "/" (default .Values.global.image.registry .Values.global.initImages.registry) -}}
{{- if or (contains "/" $ref) (not $registry) -}}
{{- $ref -}}
{{- else -}}
{{- printf "%s/%s" $registry $ref -}}
{{- end -}}
{{- end -}}

{{/*
Secret that holds NUDGEBEE_ENCRYPTION_KEY (and the optional
NUDGEBEE_ENCRYPTION_KEY_PREVIOUS used during a key rotation). Only the services
that read or write encrypted values get the key, through
"nudgebee.encryptionKeyEnv"; it is no longer in the shared Secret every pod
envFrom's. First set wins:
  1. global.existingEncryptionSecretName: a Secret you manage that holds only the key.
  2. global.existingNudgebeeSecretName: your own shared Secret, which still holds the key.
  3. global.encryptionSecretName: the Secret the umbrella chart renders (nudgebee-encryption).
  4. secretName: a standalone install of this chart reads the key from the
     shared Secret, as it did before the key had its own Secret.
This definition is identical in every chart that uses it; keep it that way,
because the umbrella render keeps only one of them.
*/}}
{{- define "nudgebee.encryptionSecretName" -}}
{{- $g := .Values.global | default dict -}}
{{- coalesce $g.existingEncryptionSecretName $g.existingNudgebeeSecretName $g.encryptionSecretName .Values.secretName "nudgebee" -}}
{{- end -}}

{{- define "nudgebee.encryptionKeyEnv" -}}
- name: NUDGEBEE_ENCRYPTION_KEY
  valueFrom:
    secretKeyRef:
      name: {{ include "nudgebee.encryptionSecretName" . | quote }}
      key: NUDGEBEE_ENCRYPTION_KEY
- name: NUDGEBEE_ENCRYPTION_KEY_PREVIOUS
  valueFrom:
    secretKeyRef:
      name: {{ include "nudgebee.encryptionSecretName" . | quote }}
      key: NUDGEBEE_ENCRYPTION_KEY_PREVIOUS
      optional: true
{{- end -}}
