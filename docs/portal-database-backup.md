# Back up and restore the portal database

Use `cnpg.backup` in the `proxcloud` chart to send physical PostgreSQL base backups and continuous WAL to S3. This is off by default, works only with the chart's CloudNativePG database, and is not failover. Keep the bucket outside the database's failure domain or make a separate off-site copy.

## Enable backups

**Check the chart before enabling backups or upgrading.** The published `proxcloud` chart 0.19.1 and the v0.19.1 tag silently ignore `cnpg.backup`. Switching to either can stop existing backups. For [installer sites](install.md#day-2), check `spec.source.repoURL` and `spec.source.targetRevision` on the `proxcloud` Application in `argocd`, not just the API image tag.

Render the exact target chart with your backup values before applying it. With `cnpg.backup.enabled: true`, expect an `ObjectStore`, the Barman plugin with `isWALArchiver: true` in the CNPG `Cluster`'s `spec.plugins`, and a `ScheduledBackup` unless `schedule` is empty. If anything is missing, stop. After each upgrade, [verify fresh WAL and a new completed base backup](#verify-the-first-backup-and-monitor-freshness).

If you reuse the installer's `cnpg-backups` bucket, give the portal a separate prefix and its own key, not `cnpg-backups-svc`. If split-mode databases used that shared key in v0.19.0 or earlier, [change the old bucket key](install.md#the-key-of-the-backup-bucket) before writing portal backups there.

1. On the **portal management cluster**, install the platform's Barman Cloud plugin (chart `plugin-barman-cloud` 0.8.1, plugin v0.15.1) in the CloudNativePG operator namespace. It requires cert-manager; wait until the plugin is ready and the `objectstores.barmancloud.cnpg.io` CRD is established. Use the pin in [the platform BOM](../deploy/platform/platform-bom.yaml), not a newer operator, sidecar or PostgreSQL image for this procedure.
2. Give this portal its own bucket or prefix. Provision an S3 key that can list that location and read, write and delete its objects (Barman enforces retention). Create a Secret in the portal database namespace with keys `ACCESS_KEY_ID` and `ACCESS_SECRET_KEY` from your vault. For a private HTTPS CA, create a separate Secret with key `ca.crt` in the same namespace. The backups are not encrypted before they are sent, so the chart refuses an `http://` endpoint: anyone on the path could read the whole portal database. Only for a store on a network you trust, set `cnpg.backup.s3.allowInsecureEndpoint: true`.
3. Add the following to your release values. **For an existing database, set `schedule: ""` on the first reconcile** (see below). Only Secret names go in values. The endpoint can be omitted for AWS S3; omit `caCertSecret` when using a public CA. Use `pathStyle` for endpoints that require it.

   ```yaml
   cnpg:
     backup:
       enabled: true
       schedule: "0 0 2 * * *" # CNPG uses six fields, seconds first; 02:00 in the operator's time zone
       retentionDays: 30
       s3:
         destinationPath: s3://cnpg-backups/portal/example-site
         endpoint: https://s3.example.com
         credsSecret: portal-backup-writer
         caCertSecret: s3-ca
         pathStyle: true
   ```

Reconcile the release. Enabling or disabling this rolls the database pods to add or remove the backup sidecar. Allow for an interruption on a single-instance database. An empty schedule keeps the old pods from receiving a backup request before the sidecar rolls out. Confirm the new primary has the sidecar and [verify WAL in the bucket](#verify-the-first-backup-and-monitor-freshness), then set the desired schedule and reconcile again. `immediate: true` schedules the first base backup when the schedule is created; don't wait for the next nightly run to check it.

Barman retains a recovery window and can keep a base backup older than the window if it is needed to recover within it. Object Lock and versioning can preserve objects longer; do not expire live base backups or WAL ahead of Barman.

### Verify the first backup and monitor freshness

Argo CD `Synced` does not prove that backups are running. Check the object store for **new WAL segments** under `<destinationPath>/<cluster-name>/wals/` (`s3://cnpg-backups/portal/example-site/proxcloud-pg/wals/` in this example). Confirm that new segments keep arriving as the portal writes data.

Once the schedule is set, check the CNPG status on the management cluster (here `proxcloud-pg` in namespace `proxcloud`):

```sh
kubectl -n proxcloud get backups.postgresql.cnpg.io -l cnpg.io/cluster=proxcloud-pg \
  --sort-by=.metadata.creationTimestamp -o custom-columns=NAME:.metadata.name,PHASE:.status.phase
kubectl -n proxcloud get objectstore proxcloud-pg-store \
  -o jsonpath='{.status.serverRecoveryWindow.proxcloud-pg}'
```

Confirm the new `Backup` reaches `completed`. A failed backup shows its phase and error on the `Backup`; use `kubectl describe backup` for events. If it failed before the sidecar rolled out, or after you fix an S3 error, take another now with `kubectl cnpg backup -n proxcloud proxcloud-pg --method=plugin --plugin-name=barman-cloud.cloudnative-pg.io`. A missing `lastSuccessfulBackupTime` or one older than your schedule plus grace (for example, 26 hours for daily backups) means the base backup is stale. A `lastFailedBackupTime` newer than the success is a failure even if the success is still recent. Check the database's `pg_stat_archiver` or the object store for WAL progress as well; a fresh base backup alone does not prove continuous archiving.

If you already scrape the CNPG Prometheus endpoint, use the plugin's `barman_cloud_cloudnative_pg_io_last_available_backup_timestamp` and `barman_cloud_cloudnative_pg_io_last_failed_backup_timestamp` in your existing alerts. Alert on missing/zero success, `time() - last_available > 93600` for the daily example, or `last_failed > last_available` (the short names here refer to those timestamp metrics). Don't make a running database or API unready just because backup storage is down.

### Optional Prometheus Operator alerts

When the schedule is active, set `cnpg.backup.alerts.enabled: true` to render a
`PrometheusRule`. This does not install monitoring, create a scrape target or
enable backups. Leave alerts off during WAL-only staging. Check that the site's
Prometheus selects rules in the release namespace, add its required metadata
labels under `cnpg.backup.alerts.labels`, and verify Alertmanager delivery.

Use a Prometheus scraping **one Kubernetes cluster** with `namespace` and `pod`
labels on the Barman metrics above. The rules take the latest timestamps across
the release's CNPG instance pods (`<cluster>-<number>`). A missing scrape, absent
or zero success timestamp, or success older than `cnpg.backup.alerts.maxAgeSeconds`
(default 93600) triggers `ProxCloudPortalBackupStale` after ten minutes. Adjust
that limit for the schedule plus grace. A failure newer than the last success
triggers `ProxCloudPortalBackupFailed` after ten minutes. Confirm the selected
series in Prometheus; another database must not satisfy these checks. Continue
checking WAL progress independently. Neither alert proves PITR is possible.

## Restore into a separate cluster

This procedure proves that a backup can be restored and lets you read the data in it. It ends with SQL checks and is **not a cutover**: the original portal can keep running and writing, so the copy misses everything written after the point it was restored to.

1. Use a **separate Kubernetes cluster** and an empty namespace/PVCs. Install the matching CNPG operator and Barman plugin there. Do not install the portal chart, its seed job or Keycloak. As a second barrier, block reachability to production Proxmox APIs and Keycloak peers (TCP 7800 and 57800), and publish no portal ingress. **Every API pod starts durable workers, even with scheduling and maintenance disabled.**
2. Re-create an S3 reader Secret (`ACCESS_KEY_ID`, `ACCESS_SECRET_KEY`) and the CA Secret if needed, in the recovery namespace. The key should only list and read the source backup and WAL. Reuse the source's destination, endpoint and addressing settings. Set `serverName` to the original CNPG Cluster name, not the new one. Use the exact source PostgreSQL image (including digest) and at least the source volume size. Set `postgresql.parameters` as described below the manifest. Apply only these resources, with the values adjusted for your site:

   ```yaml
   apiVersion: barmancloud.cnpg.io/v1
   kind: ObjectStore
   metadata:
     name: portal-restore-source
   spec:
     configuration:
       destinationPath: s3://cnpg-backups/portal/example-site
       endpointURL: https://s3.example.com
       endpointCA: {name: s3-ca, key: ca.crt} # omit for a public CA
       s3Credentials:
         accessKeyId: {name: portal-backup-reader, key: ACCESS_KEY_ID}
         secretAccessKey: {name: portal-backup-reader, key: ACCESS_SECRET_KEY}
       data:
         restoreAdditionalCommandArgs: ["--addressing-style=path"] # omit when not using path style
       wal:
         restoreAdditionalCommandArgs: ["--addressing-style=path"]
   ---
   apiVersion: postgresql.cnpg.io/v1
   kind: Cluster
   metadata:
     name: portal-restored
   spec:
     instances: 1
     imageName: "<exact source image from spec.imageName>"
     storage:
       size: 10Gi
     postgresql:
       parameters:
         max_connections: "300" # the highest value of the source since the base backup; values-ha.yaml sets 300
     bootstrap:
       recovery:
         source: portal-original
         # Omit recoveryTarget to replay all available WAL. For point-in-time recovery, choose a UTC time
         # within the verified recovery window and before the bad change:
         # recoveryTarget:
         #   targetTime: "2026-01-01T12:34:56Z"
     externalClusters:
       - name: portal-original
         plugin:
           name: barman-cloud.cloudnative-pg.io
           parameters:
             barmanObjectName: portal-restore-source
             serverName: proxcloud-pg
   ```

   PostgreSQL pauses recovery for good, and the cluster never becomes `Ready`, when the WAL says that the source allowed more than the new cluster does. This happens when a base backup is older than a raise, for example from the default of 100 connections to the 300 of `values-ha.yaml`. So set `max_connections` to at least the highest value that the source had at any time from the base backup to the point you restore to, also if it was lowered again since, and never below 100. The same goes for `max_worker_processes`, `max_wal_senders`, `max_prepared_transactions` and `max_locks_per_transaction` if you set them in `cnpg.parameters`. Read the present values with `kubectl -n proxcloud get cluster proxcloud-pg -o jsonpath='{.spec.postgresql.parameters}'` while the source exists, and keep them and each change with its date off-cluster. If a restore hangs on this, the log of its `-full-recovery-` pod says `recovery has paused` and names the setting and the value it needs: delete the new cluster and its volume, and restore again with that value.

   For example, use `kubectl --context recovery -n proxcloud apply -f restore.yaml`. The manifest deliberately has no archiving plugin or retention policy on the source store. Never write a recovery cluster's WAL into the source archive.
3. After bootstrap finishes, check **with SQL only**. Use established counts and known IDs from the chosen point in time; a `Ready` cluster with the wrong data is a failed restore. These queries assume the default app database and that all three tables existed in the source:

   ```sh
   kubectl --context recovery -n proxcloud wait --for=condition=Ready cluster/portal-restored --timeout=30m
   primary=$(kubectl --context recovery -n proxcloud get cluster portal-restored -o jsonpath='{.status.currentPrimary}')
   kubectl --context recovery -n proxcloud exec -i "$primary" -c postgres -- \
     psql -X -v ON_ERROR_STOP=1 -d proxcloud <<'SQL'
   BEGIN READ ONLY;
   SELECT pg_is_in_recovery(); -- expect false after promotion
   SELECT count(*) FROM project;
   SELECT count(*) FROM bill;
   SELECT state, count(*) FROM durable_job GROUP BY state ORDER BY state;
   COMMIT;
   SQL
   ```

   Check representative project and bill IDs and known writes after the base backup to verify WAL replay (and absence of known later writes for point-in-time recovery). If Keycloak used this same CNPG cluster, also check its database and expected realms; if not, it needs a restore of its own.
4. Stop here and delete the recovery cluster when you are done. **Do not start an API or Keycloak on this copy, and do not point the original portal at it.** Its pending jobs may have finished on the original portal since and would run a second time, and bills or payments written since would be missing. Moving a portal to a restored database needs a plan of its own, which this page does not give: writes on the original stopped before the last WAL is archived, or the gap identified and reconciled if the original is lost; and every address of the old database changed, including those in the API's Secret and in Keycloak's settings.

## What the backup does not include

This is a physical backup of the CNPG PostgreSQL cluster. It includes Keycloak data only if Keycloak has a database in that cluster. It does not copy Kubernetes Secrets or configuration, external databases, provider-side resources, or tenant volumes, buckets or registry contents.

Keep a manual, encrypted copy of the installer's `inventory/<site>/generated/` off-cluster. In particular, `generated/encryption-key` (the API Secret's `encryption-key`) is **not** in PostgreSQL. Do not let the installer generate a replacement: without the original key the restored provider credentials cannot be decrypted. For Helm-only installs, vault the same key and other required Secrets and keep a copy of the secret-free release values. Keep the PostgreSQL settings from step 2 of the restore there too.
