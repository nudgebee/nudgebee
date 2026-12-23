{{- define "postgresMigrationImageName" -}}
{{- $registry := (default .Values.global.image.registry .Values.postgres_migrations.image.registry) -}}
{{- if $registry -}}
{{- if contains $registry .Values.postgres_migrations.image.repository -}}
{{- printf "%s:%s" .Values.postgres_migrations.image.repository .Values.postgres_migrations.image.tag -}}
{{- else -}}
{{- printf "%s/%s:%s" $registry .Values.postgres_migrations.image.repository .Values.postgres_migrations.image.tag -}}
{{- end -}}
{{- else -}}
{{- printf "%s:%s" .Values.postgres_migrations.image.repository .Values.postgres_migrations.image.tag -}}
{{- end -}}
{{- end }}


{{- define "imagePullSecret" }}
{{- printf "{\"auths\": {\"%s\": {\"auth\": \"%s\"}}}" ((default .Values.global.image.registry .Values.nudgebee_registry_secret.registry )) (printf "%s:%s" .Values.nudgebee_registry_secret.username (default .Values.nudgebee_secret.NUDGEBEE_LICENSE .Values.nudgebee_registry_secret.password) | b64enc) | b64enc }}
{{- end }}

{{/*
Return the name of the main Nudgebee secret.
If .Values.global.existingNudgebeeSecretName is set, use that. Otherwise, use the default name "nudgebee".
*/}}
{{- define "nudgebee.secretName" -}}
{{- .Values.global.existingNudgebeeSecretName | default "nudgebee" -}}
{{- end -}}

{{/*
Return the name of the Nudgebee registry secret.
If nudgebee_registry_secret.existingSecretName is set, use that. Otherwise, use the default name "nudgebee-registry-secret".
*/}}
{{- define "nudgebee.registrySecretName" -}}
{{- .Values.nudgebee_registry_secret.existingSecretName | default "nudgebee-registry-secret" -}}
{{- end -}}

{{/*
Return the name of the ClickHouse secret.
If clickhouse.auth.existingSecret is set, use that. Otherwise, use the default name "clickhouse".
*/}}
{{- define "nudgebee.clickhouseSecretName" -}}
{{- .Values.clickhouse.auth.existingSecret | default "clickhouse" -}}
{{- end -}}

{{/*
Return the name of the PostgreSQL secret.
If postgresql.auth.existingSecret is set, use that. Otherwise, use the default name "postgresql".
*/}}
{{- define "nudgebee.postgresqlSecretName" -}}
{{- .Values.postgresql.auth.existingSecret | default "postgresql" -}}
{{- end -}}

{{/*
Return the name of the RabbitMQ secret (primarily for password).
If rabbitmq.auth.existingPasswordSecret is set, use that. Otherwise, use the default name "rabbitmq".
*/}}
{{- define "nudgebee.rabbitmqSecretName" -}}
{{- .Values.rabbitmq.auth.existingPasswordSecret | default "rabbitmq" -}}
{{- end -}}

{{/*
URL of the bundled Qdrant's Service. The host is built the way
"nudgebee-qdrant-server.fullname" builds the Service name, so it stays right
when fullnameOverride is cleared or nameOverride / the release name change.
*/}}
{{- define "nudgebee.qdrantURL" -}}
{{- $q := index .Values "nudgebee-qdrant-server" | default dict -}}
{{- $host := "" -}}
{{- if $q.fullnameOverride -}}
{{- $host = $q.fullnameOverride | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- $name := default "nudgebee-qdrant-server" $q.nameOverride -}}
{{- if contains $name .Release.Name -}}
{{- $host = .Release.Name | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- $host = printf "%s-%s" .Release.Name $name | trunc 63 | trimSuffix "-" -}}
{{- end -}}
{{- end -}}
{{- printf "http://%s:%v" $host (dig "service" "httpPort" 6333 $q) -}}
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
Fail an upgrade that renders against the previous chart's defaults.
`helm upgrade --reuse-values` replaces this chart's values.yaml with the last
release's computed values, so every default this version changes is lost:
the release workflow pins each app image tag there, and 1.12 still carried
the Bitnami PostgreSQL/RabbitMQ/Redis settings. The release workflow stamps
chartDefaultsVersion with the chart version; a reused copy carries the old
stamp (or none, from 1.12 and older).
*/}}
{{- define "nudgebee.failOnReusedValues" -}}
{{- if and .Release.IsUpgrade (ne (toString .Values.chartDefaultsVersion) .Chart.Version) -}}
  {{- fail (printf "\n\n[ERROR] This upgrade is rendering with the defaults of chart %s, not %s.\n\n`helm upgrade --reuse-values` keeps the previous chart's defaults, including its image tags, so the release would keep running the old images (and, from 1.12, the old Bitnami settings).\n\nUpgrade with your values file (-f values.yaml) or with --reset-then-reuse-values instead. If your values file sets chartDefaultsVersion, remove it.\n" (toString (default "1.12 or older" .Values.chartDefaultsVersion)) .Chart.Version) -}}
{{- end -}}
{{- end -}}

{{/*
imagePullSecrets for a pod spec, from a list whose entries are either a
secret name or a {name: ...} map. global.imagePullSecrets uses the map form,
like every other chart here; the datastore charts also take plain names.
Empty entries are skipped. Renders nothing when no name is left.
*/}}
{{- define "nudgebee.imagePullSecrets" -}}
{{- $names := list }}
{{- range . }}
{{- if kindIs "map" . }}{{ with .name }}{{ $names = append $names . }}{{ end }}{{ else if . }}{{ $names = append $names . }}{{ end }}
{{- end }}
{{- with $names | uniq }}
imagePullSecrets:
{{- range . }}
  - name: {{ . | quote }}
{{- end }}
{{- end }}
{{- end }}

{{/*
The fixed uid and fsGroup a bundled datastore already runs with, as YAML, when
global.fixedUserIds is false (OpenShift). Its volume belongs to that uid, so an upgrade
that dropped it would leave the datastore unable to read its own data. Empty when the
platform assigns the ids (it sets them on the pod, not on the StatefulSet), on a new
install, and offline (helm template, Argo CD), where lookup finds nothing.
Pass (dict "root" $ "name" <StatefulSet name>). Values set explicitly win.
*/}}
{{- define "nudgebee.datastore.runningIds" -}}
{{- if eq (toString .root.Values.global.fixedUserIds) "false" -}}
{{- $sts := lookup "apps/v1" "StatefulSet" .root.Release.Namespace .name | default dict -}}
{{- $pod := dig "spec" "template" "spec" dict $sts -}}
{{- $uid := dig "securityContext" "runAsUser" "" $pod -}}
{{- $containers := $pod.containers | default list -}}
{{- if and (not $uid) $containers -}}
  {{- $uid = dig "securityContext" "runAsUser" "" (first $containers) -}}
{{- end -}}
{{- with $uid }}
runAsUser: {{ int64 . }}
{{- end }}
{{- with dig "securityContext" "fsGroup" "" $pod }}
fsGroup: {{ int64 . }}
{{- end }}
{{- end -}}
{{- end -}}
