{{/*
Passwords for the bundled datastores (Postgres, Temporal's Postgres login,
Redis, RabbitMQ and its Erlang cookie, ClickHouse).

The chart used to fall back to fixed values ("password", "default", a constant
cookie), so an install that set nothing ran its datastores on passwords anyone
can read in this repo (#43462). Each value now resolves in this order:

  1. the value set in nudgebee_secret;
  2. the value already in the cluster, read with `lookup`, so an upgrade keeps
     whatever the datastore was initialised with, even the old default;
  3. a random value, when the chart owns the Secret, can read the cluster, and
     the datastore does not exist yet (no StatefulSet, no data volume);
  4. offline (the render cannot read the cluster): the old default;
  5. otherwise the render stops with instructions.

Step 5 exists because Postgres and RabbitMQ store their password in the data
volume when it is created, and Redis only re-reads its own on restart. A new
value in the Secret would not reach the datastore, so the services would stop
being able to connect. That covers an upgrade whose Secret was deleted and a
reinstall onto volumes a previous release left behind. A datastore the chart
does not own (disabled, or an existingSecret you manage) is never generated
for: its password is whatever you set.

Step 4 is for offline renders (Argo CD, `helm template`, `--dry-run=client`;
Flux's helm-controller runs a real install and can read the cluster).
`lookup` returns empty there, so they see neither the Secret nor the
datastore, and a random value would be a new one on every reconcile: the
Secret changes, the datastore keeps the password it started with, and the
services are locked out on every sync after the first. The old default is
what such an install ran on before #43462, so it is never worse than that.
Argo CD installs should set these values explicitly.

"Can read the cluster" is checked only when a value would be generated, so an
install that sets every value never makes the check. It reads the release
namespace's `default` ServiceAccount, which every namespace gets and which
needs no more access than the Secret lookups above. A fresh
`helm install --create-namespace` renders before it creates the namespace, so
when that lookup is empty the kube-system Namespace decides. `lookup` fails
the render on Forbidden, so an installer that may create namespaces but not
read kube-system must set the values explicitly.

The Secrets that carry a value are rendered from different templates, and
randAlphaNum returns something new on every call. The result is computed once
per render and kept on .Values so every template reads the same value.
*/}}

{{/* Value of `key` in Secret `name`, decoded; empty when either is missing. */}}
{{- define "nudgebee.datastore.lookupKey" -}}
{{- $s := lookup "v1" "Secret" .ns .name | default dict -}}
{{- if and $s.data (index $s.data .key) -}}
{{- index $s.data .key | b64dec -}}
{{- end -}}
{{- end -}}

{{/* "true" when this render can read the cluster, else empty; see the top of this file. Checked once per render. */}}
{{- define "nudgebee.datastore.online" -}}
{{- if not (hasKey .Values "__nbDatastoreOnline") -}}
{{- $online := false -}}
{{- if lookup "v1" "ServiceAccount" .Release.Namespace "default" -}}
{{- $online = true -}}
{{- else if lookup "v1" "Namespace" "" "kube-system" -}}
{{- $online = true -}}
{{- end -}}
{{- $_ := set .Values "__nbDatastoreOnline" $online -}}
{{- end -}}
{{- if index .Values "__nbDatastoreOnline" }}true{{ end -}}
{{- end -}}

{{/*
Resolve one password. Arguments (dict):
  root      the top-level context
  value     the nudgebee_secret value (may be empty)
  sources   list of [secretName, key] to read from the cluster, in order
  generate  true when the chart owns the datastore's Secret
  sts, pvc  the datastore's StatefulSet and first data volume; if either
            exists the datastore already holds a password, so none is generated
  setting   the nudgebee_secret key to name in the error
  what      what is missing, for the error ("The Redis password")
  datastore the datastore that holds it, for the error
  legacy    the value the chart used to default to
*/}}
{{- define "nudgebee.datastore.resolve" -}}
{{- $v := toString (.value | default "") -}}
{{- $ns := .root.Release.Namespace -}}
{{- range .sources -}}
  {{- if not $v -}}
    {{- $v = include "nudgebee.datastore.lookupKey" (dict "ns" $ns "name" (index . 0) "key" (index . 1)) -}}
  {{- end -}}
{{- end -}}
{{- if and (not $v) .generate (not (include "nudgebee.datastore.online" .root)) -}}
  {{- $v = .legacy -}}
{{- else if and (not $v) .generate -}}
  {{- $sts := lookup "apps/v1" "StatefulSet" $ns .sts -}}
  {{- $pvc := lookup "v1" "PersistentVolumeClaim" $ns .pvc -}}
  {{- if or $sts $pvc -}}
    {{- fail (printf "\n\n[ERROR] %s could not be read from the cluster and will not be regenerated.\n\n%s already exists in namespace %s (StatefulSet %s or volume %s), but the Secret holding its password was not found: it was deleted, or this is a reinstall onto volumes an earlier release left behind. A new value generated now would not reach %s itself, which keeps the one it already has, so the services would stop being able to connect.\n\nSet the current value explicitly:\n\n  nudgebee_secret:\n    %s: <current value>\n\nAn install that never set it is still on the chart's old default, %q. Keep that for now, then rotate it (see deploy/kubernetes/README.md, \"Datastore passwords\"). If the old data is not needed, delete volume %s instead.\n" .what .datastore $ns .sts .pvc .datastore .setting .legacy .pvc) -}}
  {{- end -}}
  {{- $v = randAlphaNum 32 -}}
{{- end -}}
{{- $v -}}
{{- end -}}

{{/*
All datastore credentials for this render, as JSON. Use:
  {{- $ds := include "nudgebee.datastorePasswords" . | fromJson }}
*/}}
{{- define "nudgebee.datastorePasswords" -}}
{{- if not (hasKey .Values "__nbDatastorePasswords") -}}
{{- $s := .Values.nudgebee_secret -}}
{{- /*
  The Secret the services read. A bundled datastore is read from its own
  Secret; the services' Secret is a source only when you manage it yourself
  (existingSecretName), or for an external datastore, whose password only it
  carries. Otherwise a datastore enabled after install would inherit the old
  default that every pre-#43462 `nudgebee` Secret still holds.
*/ -}}
{{- $userSecret := .Values.nudgebee_secret.existingSecretName | default "" -}}
{{- $appSecret := $userSecret | default (include "nudgebee.secretName" .) -}}
{{- $own := list -}}
{{- if $userSecret -}}{{- $own = list $userSecret -}}{{- end -}}

{{- /* Postgres. The chart owns the Secret unless you named your own. */ -}}
{{- $pgOwned := and .Values.postgresql.enabled (or (not .Values.postgresql.auth.existingSecret) (eq .Values.postgresql.auth.existingSecret "postgresql")) -}}
{{- $pgSources := list -}}
{{- if .Values.postgresql.enabled -}}
{{- $pgSources = list (list (include "nudgebee.postgresql.secretName" .) (include "nudgebee.postgresql.adminPasswordKey" .)) -}}
{{- range $own }}{{ $pgSources = append $pgSources (list . "POSTGRES_PASSWORD") }}{{ end -}}
{{- end -}}
{{- $pg := include "nudgebee.datastore.resolve" (dict "root" . "value" $s.POSTGRES_PASSWORD "sources" $pgSources "generate" $pgOwned "sts" "postgresql" "pvc" "data-postgresql-0" "setting" "POSTGRES_PASSWORD" "what" "The PostgreSQL password" "datastore" "PostgreSQL" "legacy" "password") -}}

{{- /*
  APP_DATABASE_URL: set it for an external database. For the bundled one it is
  built from the Postgres password, so the two cannot drift apart. urlquery
  writes a space as "+", which is a literal plus in a URL's userinfo.
*/ -}}
{{- $dbURL := toString ($s.APP_DATABASE_URL | default "") -}}
{{- $tmp := toString ($s.TEMPORAL_DB_PASSWORD | default "") -}}
{{- if and .Values.postgresql.enabled (not $pg) (or (not $dbURL) (not $tmp)) -}}
{{- fail (printf "\n\n[ERROR] POSTGRES_PASSWORD is required.\n\npostgresql.auth.existingSecret is %q, and the chart could not read the password from it (the Secret is missing, or this render cannot reach the cluster). The services and Temporal need it. Set it to the password in that Secret:\n\n  nudgebee_secret:\n    POSTGRES_PASSWORD: <password>\n" (toString .Values.postgresql.auth.existingSecret)) -}}
{{- end -}}
{{- if and (not $dbURL) .Values.postgresql.enabled -}}
{{- $dbURL = printf "postgresql://postgres:%s@postgresql:5432/postgres?sslmode=disable" (urlquery $pg | replace "+" "%20") -}}
{{- end -}}
{{- if not $dbURL -}}
{{- $dbURL = include "nudgebee.datastore.lookupKey" (dict "ns" .Release.Namespace "name" $appSecret "key" "APP_DATABASE_URL") -}}
{{- end -}}

{{- /*
  Temporal logs in to the bundled Postgres as user `postgres`, so it follows
  the Postgres password (rotating one rotates both) unless set explicitly. For
  an external database it is yours to set; an upgrade keeps the stored one.
*/ -}}
{{- if not $tmp -}}
{{- if .Values.postgresql.enabled -}}
{{- $tmp = $pg -}}
{{- else -}}
{{- $tmp = include "nudgebee.datastore.lookupKey" (dict "ns" .Release.Namespace "name" "nudgebee-temporal" "key" "password") -}}
{{- end -}}
{{- end -}}

{{- /* Redis. */ -}}
{{- $redisOwned := and .Values.redis.enabled (or (not .Values.redis.auth.existingSecret) (eq .Values.redis.auth.existingSecret "redis")) -}}
{{- $redisSources := list (list $appSecret "REDIS_USER_PASSWORD") -}}
{{- if .Values.redis.enabled -}}
{{- $redisSources = list (list (include "nudgebee.redis.secretName" .) (include "nudgebee.redis.secretKey" .)) -}}
{{- range $own }}{{ $redisSources = append $redisSources (list . "REDIS_USER_PASSWORD") }}{{ end -}}
{{- end -}}
{{- $redis := include "nudgebee.datastore.resolve" (dict "root" . "value" $s.REDIS_USER_PASSWORD "sources" $redisSources "generate" $redisOwned "sts" "redis-master" "pvc" "redis-data-redis-master-0" "setting" "REDIS_USER_PASSWORD" "what" "The Redis password" "datastore" "Redis" "legacy" "password") -}}

{{- /* RabbitMQ: the default user's password and the Erlang cookie. */ -}}
{{- $rmqOwned := and .Values.rabbitmq.enabled (or (not .Values.rabbitmq.auth.existingPasswordSecret) (eq .Values.rabbitmq.auth.existingPasswordSecret "rabbitmq")) -}}
{{- $rmqSources := list (list $appSecret "RABBIT_MQ_PASSWORD") -}}
{{- $cookieSources := list -}}
{{- if .Values.rabbitmq.enabled -}}
{{- $rmqSources = list (list (include "nudgebee.rabbitmq.passwordSecret" .) "rabbitmq-password") -}}
{{- range $own }}{{ $rmqSources = append $rmqSources (list . "RABBIT_MQ_PASSWORD") }}{{ end -}}
{{- $cookieSources = list (list (include "nudgebee.rabbitmq.erlangSecret" .) "rabbitmq-erlang-cookie") -}}
{{- end -}}
{{- $rmq := include "nudgebee.datastore.resolve" (dict "root" . "value" $s.RABBIT_MQ_PASSWORD "sources" $rmqSources "generate" $rmqOwned "sts" "rabbitmq" "pvc" "data-rabbitmq-0" "setting" "RABBIT_MQ_PASSWORD" "what" "The RabbitMQ password" "datastore" "RabbitMQ" "legacy" "password") -}}
{{- $cookie := include "nudgebee.datastore.resolve" (dict "root" . "value" $s.RABBIT_MQ_ERLANG_COOKIE "sources" $cookieSources "generate" $rmqOwned "sts" "rabbitmq" "pvc" "data-rabbitmq-0" "setting" "RABBIT_MQ_ERLANG_COOKIE" "what" "The RabbitMQ Erlang cookie" "datastore" "RabbitMQ" "legacy" "Q1nAboy8GxEgOjEfOb9tvsBGRZamqMRd") -}}

{{- /* ClickHouse (off by default). */ -}}
{{- $chOwned := and .Values.clickhouse.enabled (or (not .Values.clickhouse.auth.existingSecret) (eq .Values.clickhouse.auth.existingSecret "clickhouse")) -}}
{{- $chSources := list (list $appSecret "CLICKHOUSE_PASSWORD") -}}
{{- if .Values.clickhouse.enabled -}}
{{- $chSources = list (list (.Values.clickhouse.auth.existingSecret | default "clickhouse") (.Values.clickhouse.auth.existingSecretKey | default "admin-password")) -}}
{{- range $own }}{{ $chSources = append $chSources (list . "CLICKHOUSE_PASSWORD") }}{{ end -}}
{{- end -}}
{{- $ch := include "nudgebee.datastore.resolve" (dict "root" . "value" $s.CLICKHOUSE_PASSWORD "sources" $chSources "generate" $chOwned "sts" "clickhouse-shard0" "pvc" "data-clickhouse-shard0-0" "setting" "CLICKHOUSE_PASSWORD" "what" "The ClickHouse password" "datastore" "ClickHouse" "legacy" "default") -}}

{{- $_ := set .Values "__nbDatastorePasswords" (dict "postgres" $pg "appDatabaseURL" $dbURL "temporal" $tmp "redis" $redis "rabbitmq" $rmq "erlangCookie" $cookie "clickhouse" $ch) -}}
{{- end -}}
{{- toJson (index .Values "__nbDatastorePasswords") -}}
{{- end -}}
