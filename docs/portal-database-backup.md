# Back up and restore the portal database

Use `cnpg.backup` in the `proxcloud` chart to send physical PostgreSQL base backups and continuous WAL to S3. This is off by default, works only with the chart's CloudNativePG database, and is not failover. Keep the bucket outside the database's failure domain or make a separate off-site copy.

## Enable backups

Use a published `proxcloud` chart at 0.20.0 or later, or build from a checkout that includes `deploy/charts/proxcloud/templates/cnpg/backup.yaml`. The published 0.19.1 chart and the v0.19.1 tag silently ignore `cnpg.backup`. Render the exact target chart with your backup values before applying it. Expect an `ObjectStore`, the Barman plugin with `isWALArchiver: true` in the CNPG `Cluster`, and a `ScheduledBackup` unless `schedule` is empty.

1. Give this portal its own S3 bucket or prefix and a key that can list that location and read, write and delete its objects (Barman enforces retention). On a versioned bucket, such a delete only hides a file: set a lifecycle rule that expires noncurrent versions and expired delete markers there, or the store grows for good. To use the installer's `cnpg-backups` bucket, see [the installer's bucket](#the-installers-bucket).
2. In the portal database namespace on the **management cluster**, pre-create a credentials Secret with keys `ACCESS_KEY_ID` and `ACCESS_SECRET_KEY`. For a private HTTPS CA, pre-create a separate Secret with key `ca.crt` in the same namespace. Only Secret names go in values. The endpoint may be omitted for AWS S3; omit `caCertSecret` if using a public CA. For an endpoint that requires path-style addressing, set `pathStyle: true`. Backups and WAL are not encrypted before transmission. Use HTTPS; opt into `s3.allowInsecureEndpoint: true` only on a trusted network if the store serves plain HTTP.
3. For an **installer** site, put the following in the site's group variables. For a **Helm-only** site, put the same `backup` mapping under `cnpg` in the release values instead. For an existing database, set `schedule: ""` on the first reconcile. If backups are already running, copy the existing settings, including their schedule; don't start over.

   ```yaml
   proxcloud:
     database:
       backup:
         enabled: true
         schedule: "" # Once WAL is verified, e.g. "0 0 2 * * *" for 02:00 (seconds first)
         retentionDays: 30
         s3:
           destinationPath: s3://cnpg-backups/portal/example-site
           endpoint: https://s3.example.com
           credsSecret: portal-backup-writer
           caCertSecret: s3-ca
           pathStyle: true
   ```

4. At an installer site, run `make upgrade` (or `make install` for a new site using an existing external bucket and Secrets). Stage 40 installs the pinned Barman Cloud chart on the management cluster and waits for its deployment and `objectstores.barmancloud.cnpg.io` before applying the portal. It refuses values that the chart would refuse, and after applying it waits for the `ObjectStore` and the `ScheduledBackup`. If you already installed Barman by hand, check ownership of its resources before adopting the installer Application. Do not uninstall a release that owns a live CRD or run two competing reconcilers. For a Helm-only release, install Barman Cloud yourself in the CloudNativePG operator namespace after cert-manager. Use the `plugin-barman-cloud` pin from the [platform BOM](../deploy/platform/platform-bom.yaml) and wait for its deployment and CRD before reconciling the portal chart.

Enabling or disabling backups rolls the database pods to add or remove the backup sidecar. Allow for an interruption on a single-instance database. An empty schedule prevents new base-backup requests before the sidecar rolls out. Confirm the primary has the sidecar and [verify WAL in the bucket](#verify-the-first-backup-and-monitor-freshness), then set the schedule and reconcile again. With `immediate: true`, confirm the first base backup completes rather than waiting for the next scheduled run.

Barman retains a recovery window and can keep a base backup older than the window if it is needed to recover within it. Object Lock and versioning can preserve objects longer; do not expire live base backups or WAL ahead of Barman.

### The installer's bucket

On a site whose object store the installer runs (`vm` or `truenas-app`), stage 45 makes a key for the portal database:

- user `cnpg-backups-portal`, secret in `inventory/<site>/generated/rustfs-portal-secret`. These two are `ACCESS_KEY_ID` and `ACCESS_SECRET_KEY` of step 2. The key reads and writes only below the folder `portal/` of `cnpg-backups`, so `destinationPath` must start with `s3://cnpg-backups/portal/`. A listing without a prefix also shows the names (not the contents) of the other files in the bucket. Do not use `cnpg-backups-svc`.
- the lifecycle rule `portal-old-versions` on `portal/`. The bucket has an Object Lock of 30 days: a file that Barman deleted leaves the store once its lock has ended, a day or two later at the earliest. Plan the space for your `retentionDays` or 30 days, whichever is longer.

Stage 45 runs after stage 40, so finish the first install before you configure backups. On a site that was installed before v0.20.0, run `make install` once: `make upgrade` does not run stage 45. The stage adds the rule only to a bucket that has no lifecycle rule at all, and never changes one. If you have set rules there yourself, make sure that they also expire noncurrent versions below `portal/`:

```sh
aws --endpoint-url https://s3.<domain> s3api get-bucket-lifecycle-configuration --bucket cnpg-backups # with the store's root key
```

If split-mode databases used the shared key in v0.19.0 or earlier, [change the old bucket key](install.md#the-key-of-the-backup-bucket) first.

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
triggers `ProxCloudPortalBackupFailed` after ten minutes. More than 32 WAL files
waiting to be archived (the CNPG metric `cnpg_collector_pg_wal_archive_status`)
for fifteen minutes triggers `ProxCloudPortalWalArchiveBehind`: see
[when WAL archiving fails](#when-wal-archiving-fails). Confirm the selected
series in Prometheus; another database must not satisfy these checks. No alert
proves PITR is possible.

### When WAL archiving fails

**A failing archive can stop the portal.** PostgreSQL keeps every WAL file it has not archived, 16 MB each, on the database volume (10Gi by default). With a revoked key or a store that is away, the volume fills, and then the database stops. Look at the sidecar's log (`kubectl -n proxcloud logs <primary> -c plugin-barman-cloud`), and at `SELECT last_archived_time, last_failed_time FROM pg_stat_archiver;`.

Repair the store or the key: PostgreSQL then archives the waiting files by itself and frees the space. If the volume is full or nearly so, make it larger first, if its StorageClass allows that: `kubectl -n proxcloud patch pvc <instance> -p '{"spec":{"resources":{"requests":{"storage":"20Gi"}}}}'` for each instance's volume, and on a Helm-only site set `cnpg.storage.size` to the same value. Never delete files in `pg_wal`: the database may not start again, and the backup has a gap.

## Intentionally disable backups

Verify the archive and preserve the restore credentials before stopping backups. On installer sites, leave `proxcloud.database.backup.enabled: false` explicitly in inventory and reconcile using the backup-capable chart. On Helm-only sites, set `cnpg.backup.enabled: false`. Check that the schedule and archiving plugin are gone from the portal database. This stops new backups and WAL archiving; it does not remove the management Barman Application or clean up historical S3 objects. Do not remove the plugin or its CRD while any database uses it. Preserve the backup archive and credentials for as long as recovery is required.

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
4. Stop here and delete the recovery cluster when you are done. **Do not start an API or Keycloak on this copy, and do not point the original portal at it.** Its pending jobs may have finished on the original portal since and would run a second time, and bills or payments written since would be missing. Moving a portal to a restored database needs a plan of its own, of which this page gives only [the part after the start](#after-a-restore-of-an-older-database): writes on the original stopped before the last WAL is archived, or the gap identified and reconciled if the original is lost; and every address of the old database changed, including those in the API's Secret and in Keycloak's settings. With physical servers, start it with the maintenance jobs off until an operator [has compared the records](metal-delivery.md#when-the-engine-or-the-portal-lost-its-database).

## After a restore of an older database

A portal that starts on an older copy of its database does not know what was made since. The machines and data stay where they are, on Proxmox, on the management cluster and in the object store. The portal finds most of it again with the services sync, which runs every 15 minutes while the job scheduler is on.

**Until the first full sync has ended, let no timed job and no customer write run.** Start the API with the scheduler and the maintenance jobs off (`--no-scheduler --no-maintenance` with Compose, `api.jobs.schedulerEnabled: false` and `api.jobs.maintenanceEnabled: false` with the chart), and keep customers out in front of the portal, for example by closing its address to everybody but the operators. The portal has no switch of its own that refuses customer creates. Work that was already queued in the copy still runs.

**Before the first API replica starts, put the load balancers on hold and compare them**: [load balancers after a restore](#load-balancers-after-a-restore). The first sync could otherwise remove the VMs of a balancer that were replaced after the backup, and the clusters' controllers reach the portal as soon as it runs, also while its address is closed to customers. Then:

1. Start one sync by hand: `POST /api/v1/admin/job/external-service/sync` ([operator job API](jobs-scheduling.md#operator-job-api)). It works with the scheduler off, and answers when it has gone through every project.
2. Look at the API log for projects it could not read (`provider inventory unverified`) and for `alert=pve_address_conflict`, or for `ADDRESS_CONFLICT` in the audit log. Repair those first ([addresses that two servers claim](vm-inventory-safety.md#an-address-that-two-servers-claim)), and run the sync again.
3. With physical servers or [new Proxmox servers](metal-hosts.md#after-a-restored-database), check first what their saved work [would do](metal-delivery.md#when-the-engine-or-the-portal-lost-its-database): with the maintenance jobs it can go on at once, and switch a machine off that is in use.
4. Compare the list below, and find [what was deleted after the backup](#what-was-deleted-after-the-backup). Customers stay out.
5. End the hold of the [clusters' load balancers](#clusters-on-hold), and run the sync again.
6. Turn the jobs on again, and at once delete the projects of step 4 again. The portal refuses to delete a project while the scheduler is off, and cannot delete one that has a load balancer on hold.
7. Let the customers in.

| Made after the backup | After the first sync |
|---|---|
| Servers, their volumes, networks, security groups and images of a project the copy knows | Listed again, from Proxmox. Restoring the portal does not eject ISOs or change boot order. [Check servers that still boot from ISO on 0.19](customer-iso.md#going-back-to-019) |
| Public and private addresses of these servers, and the public address of a load balancer pair | Allocated to the server or balancer that has them again. An address outside the ranges of the public network is not |
| Kubernetes clusters | Listed again with the addresses they reserved, from their Argo CD Applications. Not one that was created on a provider with `lifecycle` set: it runs on, and the portal does not list it |
| Managed databases | Listed again, from their Argo CD Applications |
| Load balancers | One that the copy knows can have other VMs by now: [compare it first](#load-balancers-after-a-restore). One that the copy does not know is not listed. Its VMs come back as servers. The public address of a pair stays allocated to it, and the project is charged for the servers and the address: see [below](#a-load-balancer-that-is-no-longer-listed) |
| Projects, organizations, users and memberships | Not brought back. The machines of such a project stay on Proxmox in a pool that no project names |
| API keys, access tokens, and settings that only the portal keeps, such as quotas and prices | Not brought back. An API key that was revoked after the backup works again: revoke it once more |
| Bills, charges and payments | Not brought back. Compare them with the payment provider. What the sync lists again is charged from then on and not for the time before |
| Rented physical servers and GitHub runners | Not brought back; for physical servers see [when the portal lost its database](metal-delivery.md#when-the-engine-or-the-portal-lost-its-database) |

If an app install stopped while attaching its public address, run the full sync before retrying. The sync checks the server's VM number and UUID and reads its network cards again. **Try again** can reuse the address on the original server, but not an allocation known only by VM number.

Also without a sync, the portal gives out no address that a VM has: before it allocates one, it reads the addresses of the VMs on that network from Proxmox and skips those in use. It cannot see an address that is set only inside a guest, that of an LXC container, or that of a VM on a node that is down or outside the rights of the portal's token.

### What was deleted after the backup

It is in the copy still, and the portal charges for what it lists. The sync takes a resource out of the lists once the provider proves that it is gone:

- **Servers, volumes and images** go when no VM of the cluster has their number any more, also when the project's whole pool is gone. If the sync cannot prove that, the log of step 2 names the VM: see [a VM the portal cannot see](vm-inventory-safety.md#a-vm-the-portal-cannot-see).
- **A project that was deleted** is active again. The sync takes its servers, volumes and images out. Its networks, security groups, public addresses and load balancers can stay, and some of them cost money. So delete the project again.
- **A managed database whose deletion was under way** at the time of the restore can stop with `database cleanup does not match its archive`, and then its project cannot be deleted either: see [its repair](managed-dbaas.md#a-deleted-database-after-a-restore-of-the-portal).

To find these projects, list the pools of each Proxmox provider, as root on a node with `pvesh get /pools`, and compare them with the projects in the operator console. A project that is attached to the provider has the pool `pc-<project id>` there. One without it was most likely deleted after the backup. Make sure before you delete it: ask its owner, or look in the audit log of the database that you replaced, if you still have it. Then choose **Delete now** in the operator console, or send `DELETE /api/v1/admin/project/{id}/now`, and wait until the project is gone.

Compare the open bills of these projects, and of customers who deleted single servers, with the time of the real deletion, and correct the difference. What was used between the backup and the deletion may be missing, and some time after the deletion may have been charged.

### Load balancers after a restore

The portal keeps the numbers of a balancer's VMs in its database. It takes a VM with the balancer's tag that is not in the record for the rest of a broken build and removes it, and it builds a VM that the record lacks. A record from before the VMs were replaced is wrong in both ways. This is true for a restore within one version and for going back to an older one. A portal from 0.20.0 on keeps such VMs while a VM that the record of a pair names is gone, but not in every case, and older ones never do. So compare the records while **every API replica is stopped**.

1. Put every balancer on hold. The script holds the portal's own locks on them, so that neither the sync nor a cluster's controller changes one. What runs goes on serving. For a database outside the chart, run the same scripts with `psql` there.

   ```sh
   pg=$(kubectl -n proxcloud get cluster.postgresql.cnpg.io proxcloud-pg -o jsonpath='{.status.currentPrimary}')
   sql() { kubectl -n proxcloud exec -i "$pg" -c postgres -- psql -d proxcloud -v ON_ERROR_STOP=1 "$@"; }
   release() { echo "DELETE FROM \"shedLock\" WHERE doc->>'lockedBy' = 'restored-dump' AND doc->>'balancer' = :'lb';" | sql -v lb="$1"; }
   sql < deploy/scripts/hold-load-balancers-of-restored-dump.sql
   ```

   It prints each balancer with its project, its cluster if it belongs to one, and the number and private address of each VM in its record.
2. List the VMs that there are, as root on a node of each Proxmox cluster. The tag is `pc-lb-` and the balancer's name without `lb-`, and the address is that of `ipconfig0`. A VM counts only when it is in the pool of the balancer's project (`pvesh get /pools/pc-<project id>`).

   ```sh
   grep -l '^tags:.*pc-lb-' /etc/pve/nodes/*/qemu-server/*.conf | xargs -r grep -HE '^(name|tags|ipconfig0):'
   ```

3. Compare number **and** address. Proxmox gives the number of a removed VM out again, so the same number can be a new VM with another address.

   | The record and Proxmox | What to do |
   |---|---|
   | Both have the same VMs, two for a `pair` and one for `one VM` | Nothing to correct |
   | A `pair` whose record names a VM that is gone, has another address, or is missing in the record, while two VMs carry its tag | Correct the record as below, once for each wrong VM |
   | No VM has the tag, and the record names two (`pair`) or one | It was deleted after the backup. Nothing to correct: delete it again in the portal after the first sync |
   | `being built` | Its create was open in the backup and goes on as soon as the hold ends: it can build a VM again, or remove one that serves by now. **Leave it on hold**, also when its VMs look right. Let the customer make a new one and move to it. Then end the hold, wait until the portal no longer shows it as being built, and delete it |
   | `no record` with a cluster | VMs with the tag: the cluster got its first load balancer after the backup, see [below](#clusters-on-hold). None: the cluster has no load balancer |
   | Anything else, such as more than two VMs, another pool, or a record that names fewer VMs than it should and no second VM | **Leave it on hold.** It goes on serving. Let the customer make a new one, move to it, and only then end the hold and delete the old one. For a cluster's, see [below](#clusters-on-hold) |

   Before you correct a record, look in the database that you replaced, if you still have it: its record has to name the same VMs. Without it, look at the two VMs: both have to run, with HAProxy and keepalived. Then, for each wrong VM (`old` is empty when the record lacks one, and the same as `new` when only the address is wrong):

   ```sh
   sql -v lb=lb-0123456789ab -v old=101 -v new=103 -v node=pve1 -v ip=10.100.1.9 < deploy/scripts/name-load-balancer-vm.sql
   ```

   It has to print one row with the VMs of the pair. No row: nothing was changed.
4. Run the first script again and compare once more. Then end the hold of each balancer **without a cluster** that needs no correction any more: `release lb-0123456789ab`. Each one that stays on hold makes every sync half a minute longer.

After the first sync the balancers have the listeners and members of the backup again. Tell customers who changed theirs since.

#### Clusters on hold

Keep the balancers of clusters on hold until the API runs and the first sync has ended. Their controllers send the Services of today every 30 seconds. The portal stores them and, while the hold lasts, gives out no address and builds nothing. Without that, the portal would bring the Services of the backup to the VMs, with public addresses that somebody else may have by now.

End the hold of a cluster's balancer with `release` when all of this is true, and run the sync again:

- Its state is newer than the start of the API. A cluster that is off, or that cannot reach the portal, sends none: leave it on hold. Only for a cluster that was deleted after the backup, end the hold just before you delete it or its project again.

  ```sh
  echo "SELECT id AS cluster, doc->>'updatedAt' AS sent FROM \"lbGatewayState\" ORDER BY 2;" | sql
  ```

- On a portal before 0.20.0: every public address that is missing in the restored table is [excluded](../deploy/charts/proxcloud/README.md#addresses-after-going-back).
- On a portal before 0.20.0, if the record names fewer than two VMs: no private address of the cluster's network is missing in the restored table either. The portal builds the missing VM at once, and would take one that is in use.

A Service that is newer than the backup can get another public address. A cluster with `no record` whose VMs carry the tag gets **new VMs and new addresses**: the portal removes the old ones first, and its Services are away for some minutes. Agree on a time with the customer.

At the end this has to show no balancer that you do not keep on hold on purpose:

```sh
echo "SELECT DISTINCT doc->>'balancer', doc->>'project', doc->>'cluster' FROM \"shedLock\" WHERE doc->>'lockedBy' = 'restored-dump';" | sql
```

The scripts are tested on PostgreSQL with a fake Proxmox API, on this version and on 0.19.1, and not on a live portal.

### A load balancer that is no longer listed

Its VMs go on serving with the last configuration, but nobody can change it in the portal. To end it and its charges, make a new load balancer if the project still needs one, then:

1. Delete its servers in the portal. The **Servers** page does not list them: open the network they are on, then its
   **Servers** tab.
2. If it was a pair, its public address is still allocated and charged. The consoles have no button for it: find the row with `POST /api/v1/project/{id}/resource?type=FLOATING_IP` (its `data.floatingIp.server_id` starts with `lb:`) and send `DELETE /api/v1/project/{id}/cloud/{resourceId}?type=FLOATING_IP` with the row's `id`. The answer is `409` while one of the servers is still there, and names it. With several addresses, delete each.

The address of a load balancer with one VM goes with its server.

## What the backup does not include

This is a physical backup of the CNPG PostgreSQL cluster. It includes Keycloak data only if Keycloak has a database in that cluster. It does not copy Kubernetes Secrets or configuration, external databases, provider-side resources, or tenant volumes, buckets or registry contents.

Keep a manual, encrypted copy of the installer's `inventory/<site>/generated/` off-cluster. In particular, `generated/encryption-key` (the API Secret's `encryption-key`) is **not** in PostgreSQL. Do not let the installer generate a replacement: without the original key the restored provider credentials cannot be decrypted. For Helm-only installs, vault the same key and other required Secrets and keep a copy of the secret-free release values. Keep the PostgreSQL settings from step 2 of the restore there too.
