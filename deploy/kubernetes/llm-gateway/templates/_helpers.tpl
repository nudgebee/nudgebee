{{- define "llm-gateway.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" }}
{{- end }}

{{- define "llm-gateway.fullname" -}}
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

{{- define "llm-gateway.chart" -}}
{{- printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
{{- end }}

{{- define "llm-gateway.labels" -}}
helm.sh/chart: {{ include "llm-gateway.chart" . }}
{{ include "llm-gateway.selectorLabels" . }}
{{- if .Chart.AppVersion }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
{{- end }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end }}

{{- define "llm-gateway.selectorLabels" -}}
app.kubernetes.io/name: {{ include "llm-gateway.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}

{{- define "llm-gateway.serviceAccountName" -}}
{{- if .Values.serviceAccount.create }}
{{- default (include "llm-gateway.fullname" .) .Values.serviceAccount.name }}
{{- else }}
{{- default "default" .Values.serviceAccount.name }}
{{- end }}
{{- end }}

{{- define "llm-gateway.imageName" -}}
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

{{- define "nudgebee.secretName" -}}
  {{- $name := .Values.global.existingNudgebeeSecretName | default .Values.secretName -}}
  {{- default $name "nudgebee" -}}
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
