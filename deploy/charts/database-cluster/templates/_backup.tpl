{{/*
Shared backup helpers. The values contract carries ONE canonical shape
(backup.enabled / schedule / retentionDays / runAt / s3.*); each engine's
template translates it into whatever its operator wants, and the differences
between them are exactly why this lives in one place.

THE CRON ARITY TRAP: proxcloud stores a plain 5-field cron. CloudNativePG's
ScheduledBackup wants SIX fields (leading seconds) and silently misreads a
5-field string as seconds-minutes-hour-dom-month — i.e. it runs at the wrong
time rather than failing. `database-cluster.backupCron6` prepends the seconds
field; Percona and mariadb take the 5-field string as-is.
*/}}

{{- define "database-cluster.backupEnabled" -}}
{{- if and .Values.backup.enabled .Values.backup.s3.bucket .Values.backup.s3.endpoint -}}true{{- end -}}
{{- end }}

{{/* 5-field cron -> 6-field (CNPG). Anything already 6-field passes through. */}}
{{- define "database-cluster.backupCron6" -}}
{{- $c := .Values.backup.schedule | trim -}}
{{- if eq (len (splitList " " $c)) 5 -}}
{{- printf "0 %s" $c -}}
{{- else -}}
{{- $c -}}
{{- end -}}
{{- end }}

{{/* s3://bucket/prefix/<id> — one folder per database so retention and delete
     never reach a sibling's data. */}}
{{- define "database-cluster.backupPath" -}}
{{- $name := include "database-cluster.name" . -}}
{{- with .Values.backup.s3.prefix -}}
{{- printf "s3://%s/%s/%s" $.Values.backup.s3.bucket . $name -}}
{{- else -}}
{{- printf "s3://%s/%s" .Values.backup.s3.bucket $name -}}
{{- end -}}
{{- end }}

{{/* The SOURCE database's folder, for recovery. Derived exactly like
     backupPath so the two sides can never disagree about where a backup went. */}}
{{- define "database-cluster.restorePath" -}}
{{- with .Values.restore.s3.prefix -}}
{{- printf "s3://%s/%s/%s" $.Values.restore.s3.bucket . $.Values.restore.sourceId -}}
{{- else -}}
{{- printf "s3://%s/%s" .Values.restore.s3.bucket .Values.restore.sourceId -}}
{{- end -}}
{{- end }}

{{- define "database-cluster.restoreHostPort" -}}
{{- .Values.restore.s3.endpoint | trimPrefix "https://" | trimPrefix "http://" | trimSuffix "/" -}}
{{- end }}

{{- define "database-cluster.restoreTLS" -}}
{{- if hasPrefix "https://" .Values.restore.s3.endpoint -}}true{{- else -}}false{{- end -}}
{{- end }}

{{/* mariadb wants HOST:PORT with NO scheme and decides TLS from a separate
     flag, so the scheme has to be stripped and remembered. */}}
{{- define "database-cluster.backupHostPort" -}}
{{- .Values.backup.s3.endpoint | trimPrefix "https://" | trimPrefix "http://" | trimSuffix "/" -}}
{{- end }}

{{- define "database-cluster.backupTLS" -}}
{{- if hasPrefix "https://" .Values.backup.s3.endpoint -}}true{{- else -}}false{{- end -}}
{{- end }}

{{/* Retention for barman, which takes a barman retention string ("30d"). */}}
{{- define "database-cluster.backupRetention" -}}
{{- with .Values.backup.retentionDays -}}
{{- printf "%dd" (int .) -}}
{{- end -}}
{{- end }}

{{/* Retention for mariadb-operator, whose maxRetention is a GO DURATION parsed
     by time.ParseDuration — which has NO day unit. "30d" is rejected outright
     ("unknown unit \"d\" in duration"), so days become hours. */}}
{{- define "database-cluster.backupRetentionHours" -}}
{{- with .Values.backup.retentionDays -}}
{{- printf "%dh" (mul (int .) 24) -}}
{{- end -}}
{{- end }}

{{/* spec.storage of a mariadb PhysicalBackup. The folder has a twin in the
     portal, which lists it: dbaas.mariaDBBackupFolder. */}}
{{- define "database-cluster.mariadbBackupStorage" -}}
s3:
  bucket: {{ .Values.backup.s3.bucket | quote }}
  endpoint: {{ include "database-cluster.backupHostPort" . | quote }}
  prefix: {{ printf "%s/%s" (.Values.backup.s3.prefix | default "proxcloud") (include "database-cluster.name" .) | quote }}
  {{- with .Values.backup.s3.region }}
  region: {{ . | quote }}
  {{- end }}
  accessKeyIdSecretKeyRef:
    name: {{ .Values.backup.s3.credsSecret }}
    key: AWS_ACCESS_KEY_ID
  secretAccessKeySecretKeyRef:
    name: {{ .Values.backup.s3.credsSecret }}
    key: AWS_SECRET_ACCESS_KEY
  tls:
    enabled: {{ include "database-cluster.backupTLS" . }}
    {{- with .Values.backup.s3.caCertSecret }}
    caSecretKeyRef:
      name: {{ . }}
      key: ca.crt
    {{- end }}
{{- end }}

{{/* The room a mariadb backup or restore has for its copies. They are on the
     system disk of the machine the job runs on, which the databases there need
     too, so nothing may take more than mariadb.stagingGi. A backup stages the
     data and its compressed file, a restore the file and the data twice
     (measured: 2.2 and 3.4 times data that does not compress). So a backup gets
     45 % of it, and one that fits can be restored. A volume would not do: the
     job runs beside the instance it reads, and ours cannot follow it to another
     machine. Called with (dict "root" . "percent" 45). */}}
{{- define "database-cluster.mariadbStagingStorage" -}}
volume:
  emptyDir:
    sizeLimit: {{ div (mul (int .root.Values.mariadb.stagingGi) 1024 (int .percent)) 100 }}Mi
{{- end }}

{{/* The resources of a mariadb backup job, and of the job that lays a backup
     on the volume of a replica. Each asks for all of mariadb.stagingGi. The provider sets it to half of a machine's system disk
     (20 fits 40 GiB): the scheduler then lets one run after the other on a
     machine. Over the limit the kubelet stops the job once it measures, and not
     a database beside it.
     CPU and memory are as good as nothing on purpose. The job has to run on the
     machine of the instance it reads, and databases can have taken all of its
     memory: 128 MiB more did not fit, so there was no backup, and a replica
     that waits for one was not made again. When the machine runs short, Linux
     ends this job before a database (oom_score_adj), and it is tried again. */}}
{{- define "database-cluster.mariadbJobResources" -}}
requests:
  cpu: 1m
  memory: 1Mi
  ephemeral-storage: {{ int .Values.mariadb.stagingGi }}Gi
limits:
  cpu: "1"
  memory: 1Gi
  ephemeral-storage: {{ int .Values.mariadb.stagingGi }}Gi
{{- end }}

{{/* The resources of the job that lays a backup on the volume of a new mariadb:
     the same room for the copies, and the CPU and memory of the database. That
     job is the first pod that uses the volume. On storage that a machine holds
     the volume is made where the job runs, and the database can run nowhere
     else: with less to ask for, the job went to a machine that had no room for
     the database, which then waited for ever. Only resources are here: the
     operator (26.10.2, BuildPhysicalBackupRestoreJob) gives this job the node
     selector, the tolerations and the affinity of the MariaDB, and does not
     read the ones that restoreJob can have.
     Not for a replica that is made again: its volume and its pod are on their
     machine already, the pod keeps its room there while it waits for the job,
     and a job of that size beside it would need the room twice. */}}
{{- define "database-cluster.mariadbRestoreResources" -}}
{{- $resources := fromYaml (include "database-cluster.resources" .) -}}
{{- range $r := $resources }}
{{- $_ := set $r "ephemeral-storage" (printf "%dGi" (int $.Values.mariadb.stagingGi)) }}
{{- end }}
{{- toYaml $resources }}
{{- end }}

{{/* What the two PhysicalBackups of a mariadb have in common.
     Called with (dict "root" . "percent" 45). */}}
{{- define "database-cluster.mariadbBackupSpec" -}}
mariaDbRef:
  name: {{ include "database-cluster.name" .root }}
{{/*
target defaults to "Replica" — "physical backups will only be taken in ready
replicas". A single-instance database HAS no replica, so the default would
quietly never produce a backup. PreferReplica keeps the load off the primary
when a replica exists and falls back to it when one does not.
*/ -}}
target: PreferReplica
{{/* gzip, not bzip2: the enum offers none|bzip2|gzip and bzip2 costs several
     times the CPU for a few percent of size — the wrong trade for something
     that runs unattended and is read under pressure. */ -}}
compression: gzip
{{- with include "database-cluster.backupRetentionHours" .root }}
{{- /* Go duration — days are not a unit here, see the helper. */}}
maxRetention: {{ . }}
{{- end }}
{{- /* From the moment the job is made, so the wait for a machine with room counts. The default, one hour, stops the copy
     of a large database. */}}
timeout: 12h
{{- with .root.Values.scheduling.tolerations }}
{{- /* The job runs on the machine of the instance it reads, so it needs what lets the instance onto it. The operator takes
     them from here alone, also for the backup that a replica is made again from. */}}
tolerations:
  {{- toYaml . | nindent 2 }}
{{- end }}
{{- /* The operator has mariadb-backup stop the SQL thread of the replica that it reads (--safe-slave-backup). A job that is killed
     leaves it stopped, and nothing starts it again: the replica reads as not ready without an error, and no repair begins.
     The last one of the two counts. What it is for is open temporary tables in statements of the binary log: a replica made from
     such a copy can stop at a table it does not have, which is an error, and an error is repaired. */}}
args: ["--skip-safe-slave-backup"]
resources:
  {{- include "database-cluster.mariadbJobResources" .root | nindent 2 }}
stagingStorage:
  {{- include "database-cluster.mariadbStagingStorage" . | nindent 2 }}
storage:
  {{- include "database-cluster.mariadbBackupStorage" .root | nindent 2 }}
{{- end }}

{{/* The names of the two PhysicalBackups of a mariadb: <id>-b-<hash>, which
     takes the backups, and <id>-r-<hash>, the template for the copy of a
     replica. The hash is of the fields the operator's webhook holds immutable:
     schedule.cron (the template has none), storage and stagingStorage. Anything
     else in it would take a full backup whenever it changes. */}}
{{- define "database-cluster.mariadbBackupName" -}}
{{- $held := printf "%s\n%s" (include "database-cluster.mariadbBackupStorage" .) (include "database-cluster.mariadbStagingStorage" (dict "root" . "percent" 45)) -}}
{{- printf "%s-b-%s" (include "database-cluster.name" .) (printf "%s\n%s" .Values.backup.schedule $held | sha256sum | trunc 8) -}}
{{- end }}
{{- define "database-cluster.mariadbReplicaTemplateName" -}}
{{- $held := printf "%s\n%s" (include "database-cluster.mariadbBackupStorage" .) (include "database-cluster.mariadbStagingStorage" (dict "root" . "percent" 100)) -}}
{{- printf "%s-r-%s" (include "database-cluster.name" .) ($held | sha256sum | trunc 8) -}}
{{- end }}
