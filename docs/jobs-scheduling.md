# Jobs & Scheduling

How ProxCloud runs its background work — cron-scheduled jobs, the distributed lock
that limits duplicate cron dispatch, primary PostgreSQL durable native billing,
and the on-demand debug triggers.

This document is for contributors working in `internal/platform/scheduler`,
`internal/platform/lock`, `internal/platform/chargefanout`,
`internal/platform/billingjob`, and the job wiring in `cmd/api/main.go`.

---

## Why this design

The API is meant to run with **N replicas** behind a load balancer. Background
work must not multiply by the replica count — you do not want three pods each
charging every billing profile every minute. Two mechanisms make horizontal
scaling safe:

- **ShedLock** — a PostgreSQL-backed distributed lock. Every scheduled job runs
  under a named lock while that lease holds. It throttles duplicate dispatch, but a timed-out or uncooperative process is not proven stopped.
- **Durable competing workers** — native billing publishes a frozen original-cycle
  job per profile on the primary. Delivery is at least once; UUID owner + epoch +
  unexpired database-clock CAS fences completion/retry. The whole-profile financial
  receipt and queue acknowledgment commit with all service bill mutations.

```mermaid
flowchart TB
  subgraph pods["API replicas"]
    A[pod A cron fires]
    B[pod B cron fires]
    C[pod C cron fires]
  end
  A -->|Lock 'minutelyCharge'| L[("shedLock (PostgreSQL)<br/>_id, lockUntil, lockedAt, lockedBy")]
  B -->|Lock 'minutelyCharge'| L
  C -->|Lock 'minutelyCharge'| L
  L -->|acquired| RUN[one pod runs the job]
  L -.->|lockUntil in future = not acquired| SKIP[other pods skip]
```

---

## The scheduler

`internal/platform/scheduler/scheduler.go` wraps `robfig/cron/v3` in
**seconds-enabled** mode, so all cron specs are **6-field, seconds-first**
(`sec min hour dom month dow`).

A job is:

```go
type Job struct {
    Name       string        // the ShedLock name
    Spec       string        // 6-field cron expression
    AtMostFor  time.Duration
    AtLeastFor time.Duration
    Fn         func(ctx context.Context)
}
```

`Register` schedules the job; each fire calls `RunLocked`, which acquires the
job's ShedLock, runs `Fn` only if it acquired, and releases honoring
`AtLeastFor`:

```go
func (s *Scheduler) RunLocked(ctx, name, atMostFor, atLeastFor, now, fn) (bool, error) {
    ok, err := s.lock.Lock(ctx, name, atMostFor, now)
    if err != nil || !ok { return false, err }   // a fleet-mate holds it -> skip
    defer s.lock.Unlock(context.WithoutCancel(ctx), name, atLeastFor, now, s.lock.Now(ctx))
    runCtx, cancel := context.WithTimeout(ctx, runTimeout(atMostFor))
    defer cancel()
    fn(runCtx)
    return true, nil
}
```

**A run has a deadline.** `fn` gets a context that ends at `atMostFor` less a margin (10 seconds, or a tenth of
`atMostFor` when that is less): past `atMostFor` the lock is anyone's and a second pod would start the same job
beside this one. A run that is cut off logs `scheduled job hit its time limit and was cancelled` with the job's
name; what it did not get to waits for its next run. Before, a run had no deadline and ran on under a lock it no
longer held. The same context ends when the process is told to stop (`Scheduler.Shutdown`: running jobs get 30
seconds, then they are cancelled). The lock is released on a context of its own, so a run that was cut still frees
it.

The services sync also bounds each project (`PROXCLOUD_JOBS_SYNC_PROJECT_TIMEOUT`, 5 minutes) and starts its walk
one project further at every run, so the projects a short run leaves out are the first of the next. The walk gets 70 % of
the time the run has left, about 10 of the 14 minutes. The passes over each provider come after it and run also when the
walk was cut: the checks of the firewall and of network changes, the end of a dead seed claim, load balancers, isolation,
and the firewalls of Kubernetes workers and sandboxes. After a cut walk, what deletes because something is missing from a list
(start-up data of servers that are gone, old sandbox firewall groups) waits for a run that reached every project of the
provider. Such a run logs the warning `the run ended before every project was synced` and the error `services sync job`, and
its metric says `returned`. A sync that an operator starts has no such limit. The pass over the
platform addresses before that walk asks all providers at once and has the same limit in all. When a provider gives no
answer to a write, the rest of its changes waits for the next run.

A Proxmox cluster that does not answer costs a run one wait, not one for each project on it: at the first use of a
provider, before the time limit of the project it comes with starts, the run reads `/version` once, with the client's
own limits (5 seconds to connect, 30 for an answer, for each API address). When no address answers, the provider is
left out for the rest of the run, one error is logged and its rows stay as they are. A refusal is an answer. The next
run asks again. The minutely state sample (`pveStateSync`) makes the same read first, so a dead cluster costs it half
of what it did; the provider's incident reads unreachable as before, and its metering goes stale after 30 minutes
([billing.md](billing.md#metering-staleness)).

Runs, their outcomes and their duration are operator metrics: see [Monitoring](monitoring.md#jobs-charges-and-provider-metering).

`RunLocked` is exported with an injected `now` so the lock guard is
deterministically testable without waiting on the cron clock.

---

## ShedLock (the distributed lock)

`internal/platform/lock/shedlock.go`. One row per lock in the `shedLock`
table `(id text primary key, doc jsonb)`:

```text
{ _id: <lockName>, lockUntil: <time>, lockedAt: <time>, lockedBy: <hostname> }
```

**Acquire** — `Lock(name, atMostFor, now)` runs a single statement, and treats
`RowsAffected() > 0` as acquired:

```sql
INSERT INTO "shedLock" (id, doc)
VALUES (name, { lockUntil: now + atMostFor, lockedAt: now, lockedBy: host })
ON CONFLICT (id) DO UPDATE SET doc = EXCLUDED.doc
WHERE ("shedLock".doc->>'lockUntil')::timestamptz <= now;
```

- If no lock row exists, the `INSERT` creates it → **acquired**.
- If a row exists but its `lockUntil` is in the past, the `ON CONFLICT` arm's
  `WHERE` guard passes and the row is taken over → **acquired**.
- If a live lock is held (`lockUntil > now`), the `WHERE` guard fails, zero rows
  are affected → **not acquired** (returns `false`, no error).

**The clock is the database's.** The `now` a caller passes comes from `ShedLock.Now`: the pod's clock plus the
difference to the database's `clock_timestamp()`, measured once a minute and shared by every lock of the process.
Two pods whose own clocks differ no longer disagree on when a lock ends. A database that cannot be asked leaves
the last difference in place (zero at first).

`atMostFor` (ShedLock's `lockAtMostFor`) is the **safety ceiling**: if the
holder crashes without unlocking, the lock auto-frees after this long so the job
is not stuck forever.

**Release** — `Unlock(name, atLeastFor, acquiredAt, now)` sets `lockUntil` to
the later of `acquiredAt + atLeastFor` and `now`. `atLeastFor`
(`lockAtLeastFor`) is a **minimum hold**: a job that finished in milliseconds
still can't re-run before its minimum interval, which debounces a fast job whose
cron would otherwise fire it again immediately.

---

## Job catalog

These are the jobs registered in `registerJobs` (`cmd/api/main.go`), with the
cron specs from `scheduler.go`. All specs are 6-field seconds-first, UTC.

| Job (lock name) | Cron spec | Cadence | atMostFor / atLeastFor | What it does |
|---|---|---|---|---|
| `minutelyCharge` | `30 * * * * *` | every minute at :30 | 5m / 30s | Charge each ACTIVE billing profile for the `minute` time unit |
| `hourlyCharge` | `0 0 * * * *` | top of every hour | 5m / 30s | Charge each ACTIVE profile for the `hour` time unit |
| `monthlyCharge` | `0 0 * * * *` | top of every hour | 5m / 30s | Charge each ACTIVE profile for the `month` time unit (shares the hourly spec; the charge filters rules by exact time unit) |
| `usageMetricsFetch` | `0 0 * * * *` | top of every hour | 10m / 30s | Ingest per-VM network-traffic usage into `usageMetrics` from `config.metrics.source` (`pve`, `prometheus` or `none`; see `pveTrafficSample` for the per-minute Proxmox pass) |
| `savingsContractExpiration` | `0 0 0 * * *` | daily 00:00 | 10m / 30s | Expire savings contracts past their end date |
| `savingsContractExpiryReminders` | `0 0 0 * * *` | daily 00:00 | 10m / 30s | Schedule reminder docs for ACTIVE contracts nearing expiry |
| `reminderNotifications` | `0 0 * * * *` | top of every hour | 10m / 30s | Dispatch the due scheduled reminders (re-evaluates days-until-expiry each run) |
| `paymentGatewayTransactionScanning` | `0 */20 * * * *` | every 20 minutes | 10m / 30s | Reconcile stuck PENDING payment transactions (deposits/collects) |
| `autoSuspensionJob` | `0 */30 * * * *` | every 30 minutes | 20m / 5m | Walk every `SUSPENDED` profile again (finishes a failed or partial suspension), retry the resume of every VM a suspension paused in a project no longer held, then run dunning → auto-suspend delinquent billing profiles |
| `s3PeriodPosting` | `0 10 * * * *` | hourly at :10 | 50m / 30s | Only with `PROXCLOUD_S3_PERIOD_POSTING_ENABLED=true` and native billing. Posts the verified S3 periods an operator approved onto their original open bill ([s3-verified-periods.md](s3-verified-periods.md#approve-and-let-the-portal-post)). |
| `monthlyBill` | `0 30 0 * * *` | daily 00:30 | 1h / 30s | Finalize each profile's previous-month OPEN bill (OPEN → SENT/PAID) so it becomes collectable + dunnable; after the passes that bill the month's last hour and minute onto it |
| `monthlyCollect` | `0 0 7 1,5,9,13,16 * *` | 07:00 on the 1st/5th/9th/13th/16th | 1h / 30s | Collect SENT bills via the stored card |
| `servicesSync` | `0 */15 * * * *` | every 15 minutes | 14m / 30s | Sync every ENABLED project's cloud resources into the cache. Kubernetes clusters of DISABLED projects, and of a location whose `kubernetes` service toggle is off, are reconciled too: they keep running, so a deleted cluster's row and an obsolete MachineDeployment must not wait for a read. On Proxmox it also ends a dead [seed claim](server-seed-safety.md) and starts a server that an interrupted restore, rollback or resize left off. Before that, bring the [platform addresses](configuration.md#cloud-providers) to every restricted database and Kubernetes cluster, also of DISABLED projects. A provider whose data a finished Remove, or an apply that switched object storage off, has deleted is not asked ([managed-services.md](managed-services.md#what-a-remove-ends)) |
| `databaseDisks` | `35 2/5 * * * *` | every 5 minutes, at :35 of minute 2, 7, … | 4m / 30s | Managed databases (none: one query per provider): how full the disk of each instance is, into the databases' rows. The volumes are read once per provider, in at most 20 s; what cannot be read is `unknown` on the row ([managed-dbaas.md](managed-dbaas.md#how-full-the-disk-is)) |
| `pveStateSync` | `15 * * * * *` | every minute at :15 | 2m / 30s | Proxmox: SERVER, IMAGE and FLOATING_IP rows of every project off one `/cluster/resources` page per provider; heartbeat and staleness alert; for some minutes after a network apply, whether the workers of tenant clusters still report to their API servers (`config.tenantPath`); with [project metrics](api.md#project-metrics) on, CPU, memory and uptime of the running servers off the same page, saved last, in at most 5 seconds and not in the last 5 before the next run |
| `sandboxStateSync` | `10 * * * * *` | every minute at :10 | 2m / 30s | Sandboxes: every enabled project's SANDBOX rows off the sandbox cluster before the minutely charge (pins each start, ends each vanished row). A disabled provider is read for the projects that still have a row on it. On a provider with no placement (sandboxes switched off) the rows that are left are ended and no cluster is asked. A failing read is one log line per provider and run |
| `sandboxTemplateAdopt` | `0 */5 * * * *` | every 5 minutes | 10m / 1m | Sandboxes: a built-in template moves to the digest the prepull DaemonSet runs once every Ready node has pulled it; only for providers with `imageAdoption` `on` (`dry-run` logs) (docs/managed-sandbox.md §6) |
| `sandboxBuildSync` | `40 * * * * *` | every minute at :40 | 10m / 20s | Sandboxes: record the result of custom template builds nobody polls, before the build pod is cleaned up. Writes the sandbox provider into API keys and templates that name none ([managed-sandbox.md](managed-sandbox.md#51-keys)) |
| `sandboxAbuse` | `0 * * * * *` | every minute at :00 | 10m / 20s | Sandboxes: one abuse sampling pass for each provider that has not turned it off ([managed-sandbox.md](managed-sandbox.md)) |
| `sandboxRotation` | `0 */5 * * * *` | every 5 minutes | 4m / 1m | Sandboxes: one worker rotation pass for each provider that has it on (off by default), within its interval and scope ([managed-sandbox.md](managed-sandbox.md)) |
| `sandboxAutoPause` | `5 * * * * *` | every minute at :05 | 30m / 20s | Registered, but skips managed saved-lifecycle work while the fixed capability is false; no AutoPause enable flag |
| `functionReaper` | `*/15 * * * * *` | every 15 seconds | 5m / 10s | Functions: an idle function goes down to its floor (usually zero), one below its floor up to it, and every function of a provider that no longer offers functions, or of a project that cannot be billed, to zero. An idle function is ended at the moment its idle time ran out, not at the moment of the run; the first run after a gap of 45 seconds or more stops nothing for being idle. A stop of a start nobody has stamped ready asks the cluster first: with a ready instance it is billed, with none it is void and bills nothing. The lock is held 10 seconds at least, under the 15 second period ([managed-functions.md](managed-functions.md)) |
| `functionDeploySync` | `20 * * * * *` | every minute at :20 | 10m / 20s | Functions, after the sandbox read at :10 and before the charge at :30: settles a rollout whose API process ended, or starts it again once when the cluster does not have it; rewrites a cloud row that no longer says what its record says and archives one whose record is gone; scales a Deployment to the recorded count, deletes one without a record and applies one that is missing again; stamps `readyAt` on a running interval with a ready instance and ends one that has none on two runs in a row; deletes a function namespace nothing on record needs; forgets `sandbox-proxy` replicas not heard from for 90 seconds; stamps the provider's meter heartbeat after a good list of its Deployments |
| `functionFollow` | `25,55 * * * * *` | every 30 seconds, at :25 and :55 | 5m / 10s | Functions that follow an image tag (none until a member chooses one with `imageFollow`, and a run is then one query): reads the followed tags on `docker.io`, `ghcr.io` and `quay.io` without credentials and rolls a function out when its image is not the one the tag names. At most 100 functions, 20 images and 20 seconds per registry and run; a registry that answers 429 or 5xx is left alone from 1 minute up to 30, or as long as it asks, an hour at most ([managed-functions.md](managed-functions.md)) |
| `registryUsage` | `50 4/5 * * * *` | every 5 minutes, at :50 of minute 4, 9, … | 4m / 30s | Container registry (none: two queries): reads from each registry what every project has stored there into the projects' `REGISTRY` rows, for the page and the bill. The first bytes of a project make its row. A read that fails changes nothing, so the last value goes on. A registry that a finished Remove deleted is not asked. Then it goes on with the images whose last tag was deleted while the registry failed (`registry_cleanups`; those of a project that is being deleted are left to `executeProjectDeletion`), and takes away the tags that kept the images of functions' deployments that failed or are no longer listed |
| `sandboxRegistryPrune` | `0 17 * * * *` | every hour at :17 | 30m / 5m | `dry-run` previews old unreferenced candidates; configured `on` deletes nothing and logs the physical-delete HOLD. The deletion of a project goes on and leaves its images |
| `pveTaskPoll` | `*/20 * * * * *` | every 20 seconds | 1m / 10s | Proxmox: finished VM tasks past each node's cursor; records them (`LIST_EVENTS`), audits the ones the platform did not run, re-syncs their project |
| `pveTrafficSample` | `45 * * * * *` | every minute at :45 | 2m / 30s | Proxmox: public-NIC counters of the VMs holding a public IP into `usageMetrics` |
| `executeProjectDeletion` | `30 * * * * *` | every minute at :30 | 30m / 30s | After the grace window, delete live cloud resources and then the project document, up to four projects at a time. While a teardown runs and a slot is free, check every 30 seconds for newly due projects. Failures wait for the next sweep. A warning logs the project ID if a teardown takes more than 10 minutes. |

Notes:

- `executeProjectDeletion` takes a second lock, `project-deletion-sweep`, for both
  scheduled and manual runs. The 30-minute cron lease limits the run, but an
  in-flight network change can finish after cancellation. The sweep renews its
  15-minute lease until all workers have returned, so no other sweep starts before
  that, also after a database restart or failover. A sweep that cannot renew the
  lease starts no more projects and cancels the running teardowns before the lease
  ends. If the API crashes during a sweep, the next one can wait up to 30 minutes
  for the cron lease; a manual run waits up to 15 minutes.
- `monthlyCharge` deliberately reuses the hourly spec. The charge step filters
  price-plan rules by the **exact** time unit, so a `month`-unit rule only
  accrues on the monthly charge even though it fires hourly.
- The `autoSuspensionJob` uses a longer `atLeastFor` (5m) because dunning + cloud
  suspend is heavier and should not re-fire back-to-back.
- Every job body logs-and-continues on error; the scheduler never crashes on a
  job failure.

### Maintenance jobs

The scheduler above is off after an install, because turning it on also starts billing. What a site needs
whether it bills or not is registered in `registerMaintenance` instead, on a second scheduler with the same
locks:

| Job (lock name) | Cron spec | Cadence | atMostFor / atLeastFor | What it does |
|---|---|---|---|---|
| `dnsTokenCleanup` | `50 * * * * *` | every minute at :50 | 5m / 10s | Removes, by its exact value, a test record that the check of a DNS token wrote and could not remove (a crash, Cloudflare away). When the answer to the write was lost, it looks for the value for five minutes before it takes it for never written. After five refusals of one record it stops trying that one and the list of tokens names it as `leftover`; an outage or a missing encryption key is no refusal |
| `platformLostMachines` | `*/15 * * * * *` | every 15 seconds | 1m / 10s | Only with `PROXCLOUD_PLATFORM_ENABLED`. When a `system` machine of a managed platform from release 0.18.0 on is lost and Proxmox says that its VM is stopped, lets Kubernetes move its pods and volumes at once, and takes that back when the VM runs again ([managed-services.md](managed-services.md#a-system-machine-that-is-off)). While all machines answer it reads the platform cluster's kubeconfig from the seed and its list of nodes, and asks Proxmox nothing. About once a minute it also checks for [a missed Kubernetes version change](managed-k8s.md#a-kubernetes-version-change-stays-at-updating) with the same client. The platforms are looked at side by side, 20 seconds each at most: one that does not answer holds up no other |
| `dnsNames` | `10 * * * * *` | every minute at :10 | 5m / 10s | Goes on with DNS records that the portal wants and that do not stand yet: one the DNS server did not take, one that waits for a person to add it where the domain is served, one to be taken out, also a value whose write had no answer and that may still arrive. After a day it looks at such a to-do every ten minutes only. Once an hour it looks whether the others still stand and writes one that is gone again; one that somebody changed stays as he left it. It takes the names in zones at Cloudflare and those that lie elsewhere, 500 in a run at most. With no row in `dns_name` it asks no DNS server. After a restore of an old database, start the API without the maintenance jobs (the switch is below) to look first: names that were released since the backup would come back |
| `dnsNamesPowerDNS` | `10 * * * * *` | every minute at :10 | 5m / 10s | The same for the names in zones on PowerDNS servers, with 500 names and a lock of its own. So a PowerDNS server that hangs keeps no name at Cloudflare waiting, nor the other way round. A name that moves to a zone of the other job is written by that one, a minute later at most |
| `reverseNames` | `50 * * * * *` | every minute at :50 | 5m / 10s | Checks forward records, publishes or removes PTRs and releases holds after DNS confirmation and TTL expiry. Processes up to 200 due names, oldest first: every minute on the first day or after a failure, then every ten minutes, or hourly for active names. Also checks [reverse zones](cloud-integration.md#reverse-zones) every ten minutes while waiting for delegation and hourly once live. Makes no DNS queries with no names or zones |
| `certificates` | `20 * * * * *` | every minute at :20 | 5m / 10s | Certificates the portal gets by itself ([how to turn that on](configuration.md#certificates-the-portal-gets)). Orders what was asked for, and renews at one third of a certificate's lifetime before its end or earlier, when the authority asks for it: that is asked every six hours, and the moment in its window is picked once. One that was got within the last sixth of a lifetime is not renewed again, except when the authority's window is past, as for a revoked one, and then twice in 24 hours at most. Ends orders nobody wants any more. Asks the authority to revoke what somebody asked to have revoked, once nothing serves it any more or 24 hours after the request, again after 1, 2, 4 minutes and so on, then every hour, until it is done ([certificates.md](certificates.md#revoke)). The orders themselves run in the API's own runner ([durable-jobs.md](durable-jobs.md)), which stands still with these jobs. Keeps the alarms: a renewal that has not come through for three days, 7, 3 and 1 days before the end (30, 14, 7 and 1 for an upload), and a place that is behind for a day; each is one mail to every owner the project has by then, tried again every hour until it went out. **After a restore** of a copy that is more than an hour old, or after the portal was away for that long, no certificate the portal got goes to any place before the authority was asked about it once. One that is due is renewed first, or tried once. One that the authority wants replaced at once, as it does with a revoked one, goes nowhere until the new one is there, whatever that waits for; only when the authority answers neither the question nor the order, or is offered no more, does one try let it go. One whose end is past goes nowhere, ever, and neither does one that this database knows to be revoked; one that somebody only asked to have revoked waits for its successor there. The job knows by the time it writes into `certificateWatch` every minute. A suspended project's certificates are renewed and not delivered; those of a project that is being deleted are neither. On a site without an authority that never had one it does nothing |
| `certificatePlaces` | `35 * * * * *` | every minute at :35 | 5m / 10s | Compares the content each certificate has now with the one each place was last seen with, and asks the places that are behind again: a load balancer every five minutes (each replica of the API counts for itself, so with three of them it may be three times), any other place every minute. Up to eight load balancers and eight other places are asked side by side. A run ends when all it asked have answered, three minutes at most for one load balancer, and the next one begins after that. So a certificate that was replaced arrives also when the portal stopped in between or an appliance could not take it for the two minutes after the change. It looks at nothing but certificates: a load balancer that has those of now gets no call, whatever else is wrong with it (looked at again once its lock is free, since another replica may have brought them), and neither has one whose certificates are from before 0.18. Bringing one starts an appliance that is stopped; one of a pair is then looked at again every 20 seconds until the pair is whole, six times at most. A project that is not enabled gets nothing until it is. A certificate that was made for an owner and has no use left is deleted. **After a restore** of a copy that was taken while a load balancer was behind on an uploaded certificate, this brings the certificate of then: start such a copy with this switch off and compare first. One that the portal got waits for the job `certificates`. Then each place of it is looked at once more, since what the database says of it is of before: a load balancer that serves it gets no push |
| `loadBalancerResume` | `25,55 * * * * *` | every 30 seconds, at :25 and :55 | 1m / 10s | Goes on with load balancers that a stopped portal was bringing in line: a new one before its first configuration, a stored change that an appliance did not take yet, a replace that was cut off. It reads the rows and starts the platform's own retries for those that wait, in the replica that runs the job ([cloud-integration.md](cloud-integration.md)). For the load balancers of Kubernetes clusters it only ends the early removal of a worker that ran out |
| `functionDomains` | `42 * * * * *` | every minute at :42 | 5m / 10s | Refreshes traffic CNAME proof and publishes a short-lived TLS snapshot on each applied public function edge. Releases retiring names and their certificate places after the expiry fence, even when the edge cannot be reached. |
| `databaseSweep` | `5 4/15 * * * *` | every 15 minutes, at :04 | 14m / 30s | Finishes the deletes of managed databases: once a database's Application and load balancer are gone and its last pod has stopped (a MariaDB's volumes go before that), the volumes of a MariaDB database, its secrets and, after the last one, the project's namespace on the database cluster, and the day on which its backups leave the platform's own store. Also puts back the password of a MariaDB reset that nobody finished ([managed-dbaas.md](managed-dbaas.md)). Until v0.18.0 the services sync did this, so on a site with the scheduler off nothing did |
| `databaseUsers` | `50 * * * * *` | every minute at :50 | 5m / 10s | Goes on with the users that were removed from managed PostgreSQL databases: locks out one whose removal was interrupted, takes a user out of the list of CloudNativePG once the server has the change, then takes the login of the role away and ends its open connections with SQL, where the portal reaches the database ([managed-dbaas.md](managed-dbaas.md#a-removed-postgresql-user)). Without a removed user it only lists the databases |
| `backupExpiry` | `5 9/15 * * * *` | every 15 minutes, at :09 | 14m / 30s | Gives every project's backup bucket on the platform's own store the lifecycle rules that end deleted files, and takes back those of deleted databases whose files are gone ([managed-dbaas.md](managed-dbaas.md#when-backup-files-leave-the-store)). It writes only where something is missing or over, two minutes at most for each provider, in a new order each time. On an operator's store with `config.database.backup.adminApiUrl` it keeps one backup user for each project and that project's key in the Secrets of its databases instead, five minutes at most for each provider ([managed-dbaas.md](managed-dbaas.md#one-key-for-each-project-on-an-operators-store)). Any other store of the operator's own gets no request |
| `gpuQuotaHolds` | `40 3/5 * * * *` | every 5 minutes, starting at :03 | 5m / 10s | Gives back the part of a project's GPU quota that the failed or interrupted create of a Kubernetes cluster still holds, once the management cluster says that there is no such cluster, or the cluster counts by itself. Gives back the GPUs that the failed create of a server still holds, once Proxmox VE says that its VM is gone, or the VM counts as a server ([gpu-quota-claims.md](gpu-quota-claims.md)). Without such a hold it asks no cluster |
| `clusterAPIAccess` | `55 * * * * *` | every minute at :55 | 2m / 10s | Lets Cluster API reach the API of Kubernetes clusters that have **Allowed API CIDRs**, new ones as soon as their API has an address ([managed-k8s.md](managed-k8s.md#kubernetes-api-access)). Without it such a cluster gets no worker. It reads the list of control planes once for each Kubernetes provider, and writes only where something is missing |
| `networkPeerings` | `45 * * * * *` | every minute at :45 | 5m / 10s | Expires unanswered requests, applies and repairs peering rules, and withdraws ended connections even for suspended projects. Network changes stay blocked until withdrawal is confirmed at every location. For same-location peerings, project teardown confirms withdrawal before freeing its ranges. The job removes the cleanup markers after three minutes |
| `vaultSnapshots` | `5 12/15 * * * *` | every 15 minutes, starting at :12 | 50m / 30s | Only on a managed-services portal. Resumes interrupted journal changes (logins and forgotten secret paths), checks recorded Vault installations for six-hour backup deadlines and reports critical at twelve hours or when no verified receipt exists. With verified runtime and capacity, captures snapshots and expires eligible versions and abandoned uploads. A recovery fence stops both capture and expiry |
| `vaultPending` | `20 */5 * * * *` | every 5 minutes at second :20 | 4m / 10s | On managed-services portals, reconcile pending Vault quota slots from verified metadata whether or not billing is enabled. A confirmed absence releases the slot only after at least one minute. |
| `vaultRevocations` | `25 * * * * *` | every minute at :25 | 1m / 10s | Only on a managed-services portal. Retries blocked Vault sessions and logins independently of snapshots. Each pass tries up to 100 sessions and 32 logins, least recently attempted first |
| `vaultReminders` | `15 8 * * * *` | every hour at :08 | 10m / 30s | Only on a managed-services portal. Queues one mail for each member who administers Vault in a project (`vault:admin`), 14 days and 1 day before one of its application logins expires, and delivers the queued ones. Right before a mail goes out it checks again that the login is active and not replaced, that the project has not been transferred, and that the recipient still administers it. It needs the mail server of the portal and an encryption key of 32 characters or more; until both are there nothing is queued. A mail the server refuses for now is tried again an hour later, eight times at most ([mail-outbox-safety-limits.md](mail-outbox-safety-limits.md#vault-login-reminders)) |
| `vaultRemovals` | `40 * * * * *` | every minute at :40 | 50m / 10s | Only on a managed-services portal. Ends the project Vault removals that were confirmed, and those of projects whose deletion has begun: takes a snapshot when the Vault held data, writes the deletion into the journal, deletes the one recorded namespace and waits until OpenBao no longer has it. An interrupted removal goes on where it stopped. A namespace that is missing or has another ID before its deletion was recorded is left alone and logged |
| `jobCleanup` | `45 1/5 * * * *` | every 5 minutes, at :45 of minute 1, 6, … | 4m / 10s | Deletes finished charges (and self-tests) from the job queue 24 hours after they ended, 500 at a time until none is due. Each charge keeps its receipt, which is what stops a second one. Finished jobs of the other kinds go after 7 days, except updates of sandbox templates. Jobs that gave up stay ([durable-jobs.md](durable-jobs.md#attempts-retention-and-vacuum)) |

- **It always starts**, with `PROXCLOUD_JOBS_SCHEDULER_ENABLED` on or off, and at a stop its runs get the same
  30 seconds as those of the other one. A job belongs here only if it charges nothing and starts no charge.
- **One switch turns it off**: `PROXCLOUD_JOBS_MAINTENANCE_ENABLED=false` (`./proxcloud-up.sh install
  --no-maintenance`, `api.jobs.maintenanceEnabled: false` in the chart, `jobs.maintenance_enabled: false` in the
  installer's configuration). Every page of the operator console says so in red until it is on again. What deleted databases leave behind
  stays, new backup buckets get no rules, and GPU quota that an interrupted create of a cluster holds stays taken. A new Kubernetes cluster with Allowed API CIDRs gets no worker. No certificate is
  renewed then, none that the portal got is brought anywhere once the jobs were off for an hour, and a load balancer that
  uses such a one takes no change.
- **A restored database without new timed jobs** needs both switches off, this one and the scheduler's. That is not a
  read-only start: the API's job worker and its runners take up what is already queued in the database, so bills can be
  written and server builds go on. To read the data before anything is written, keep the API stopped and query the
  database. Afterwards turn this switch on again, and the scheduler too if it was on before the restore.
- **Two more are registered beside the table.** `pausedServers` (`40 * * * * *`, 5m / 10s) resumes the servers that are still
  paused in an enabled project, because the portal stopped while it resumed them after an operator's enable. Before
  v0.20.0 they waited for the `autoSuspensionJob`, up to 30 minutes, and where billing is external for ever. `vaultUsage` runs
  only with Vault metering.
- The update check is not one of them; it has [a switch of its own](update-check.md).

#### Managed Vault backup retention

At the first capture, Vault saves the longest retention window that fits: one
through seven days, at four scheduled snapshots per day plus room for an
in-flight copy and a pre-change copy. Before a snapshot has been measured, size
for the Raft disk (capped at the snapshot transfer limit). A 16 GiB Raft disk
needs at least **96 GiB of unused snapshot budget**; seven days needs 480 GiB.
The internal store also needs that much free physical space beyond its 15%
floor and WAL reserve (10% of capacity or 4 GiB, whichever is larger). Existing
filesystem use, including database backups and unfinished uploads, counts
against the configured budget. The job checks space again before each part.

Expiry runs in bounded batches before capture. It deletes only recorded, exact
S3 versions older than the saved window, and only if the last verified copy
is still present. A version that failed its check after the upload is no
usable backup: it goes 46 minutes after its attempt began, also when no copy
was verified yet. Expiry also aborts multipart uploads of that age at keys
reserved by an interrupted capture. It never touches the fence journal or runs during
recovery. A completed object whose exact version was never recorded is not
safe to delete automatically. Backups are versioned, not immutable; keep a
verified export off the site for disaster recovery.

### The charge job specifically

`internal/platform/billingjob/billingjob.go` is the rating driver. `Charge(ctx,
timeUnit, now)`:

1. gates on `billingEnabled` (a `billingConfiguration` document exists);
2. loads all **ACTIVE** billing profiles + every external service;
3. for each profile, gathers the project-scoped cached resources per service,
   selects applicable price-plan rules for the time unit, and applies them to
   the profile's current bill (plus savings-contract discounts and
   price-adjustment rules).

Errors per profile are logged and skipped so one bad profile can't stall the
rest. Crucially, the charge reads **only** the PostgreSQL cache
(`cloudResource` + `usageMetrics` + price plans), never live cloud — the sync
and metrics jobs are what keep that cache truthful (see
`cloud-integration.md`).

---

## Primary durable native charge dispatch

Native billing always publishes through `chargefanout.Publish` to `durable_job`.
The message is a validated versioned `{version, profileId, timeUnit, cycleAt}`;
`cycleAt` is the canonical ORIGINAL producer cutoff, not processing time. One
unique key includes profile, cadence and that UTC cutoff. Re-publishing cannot
replace a frozen payload. Partial publishing can be retried for the same cycle.

Every API replica starts a bounded worker pool. `SELECT FOR UPDATE SKIP LOCKED`
selects due/expired work on the primary. Every acquisition gets a fresh UUID owner
and increasing epoch; renew/retry/complete require that acquisition and an unexpired
DB-clock lease, checked again after row-lock waits. A DB-only worker transaction
commits all provider charges, a profile-cycle receipt, optional transactional
outbox writes, and queue ACK together. A crash before commit rolls everything back;
a business commit without ACK is safe on retry because the independent financial
receipt survives completed queue-payload pruning. This is not exactly-once SMTP,
HTTP or gateway execution.

Original cutoff also pins monthly proration's per-call engine clock. Deleted
resources cannot rate after that cutoff or the original month's end; older cycles
cannot rewind newer watermarks. Resolution still reads CURRENT primary cache and
pricing configuration, not historical snapshots. Unknown/missing history cannot be
reconstructed by this queue. Issued SENT/PAID months never reopen: a late/missing
closing cycle requires explicit reconciliation and does not record success.
Invoice issuance defers while known pending/running/dead jobs cover its original
cycle; a publish arriving after issuance fails the issued-month guard instead.

External billing keeps its existing explicit HTTP provider: no native fallback and
no new automatic HTTP retries. Its worker only claims selftests; native backlog
stays untouched until the operator restores/drains the native mode. Do not mix
native/external producers or change providers with unreconciled work.

See [durable job operations](durable-jobs.md) for transactions, status/replay,
retention, migration, primary/read-pool boundaries, and exact regression commands.

---

## Manual triggers

Two ways to run a job on demand instead of waiting for its cron — useful for a
controlled first live run, or for driving a job deterministically in a drill. On a
production install use the operator job API; the debug triggers are for development
and lab installs.

### mgmt debug triggers

Exposed on the **management port** only when `PROXCLOUD_JOBS_DEBUG_TRIGGERS=true`
(`debugTriggers` in `cmd/api/main.go`, mounted by `server.MgmtRouter`). The
scheduler does **not** expose them. `run-project-deletion` and `run-network-peerings`
require a signed-in operator with the respective permission below. The remaining triggers have **no authentication**, and the management
port listens on every interface. Anything that reaches the pod or container can
run those jobs or mint an Admin API key. Turn them on
only on a development or lab install. Up to v0.6.0, turning the scheduler on
also exposed every trigger except `gen-hmac-key`.
Each is `POST /debug/<name>` and returns a small JSON result:

| Trigger | Runs |
|---|---|
| `run-sso-reconcile` | one per-organization SSO reconcile (404 when SSO is off) |
| `run-sync` | one cloud resource sync pass |
| `run-pve-state` | one Proxmox state sample |
| `run-network-peerings` | one network peering maintenance pass; requires an operator session with `admin:service:manage` |
| `run-sandbox-state` | one sandbox state read |
| `run-sandbox-builds` | record finished custom template builds |
| `run-sandbox-abuse` | one sandbox abuse sampling pass ([managed-sandbox.md](managed-sandbox.md)) |
| `run-sandbox-rotation` | one sandbox worker rotation pass, honouring its interval and scope |
| `run-sandbox-autopause` | invokes the same capability-gated runner; does not bypass the saved-lifecycle hold |
| `run-function-reaper` | one run of `functionReaper` |
| `run-function-deploy-sync` | one run of `functionDeploySync` |
| `run-registry-prune` | preview/HOLD as configured; `?grace=10m` lowers only the candidate age floor, never enables real DELETE |
| `run-pve-tasks` | one Proxmox task poll |
| `run-pve-traffic` | one Proxmox public-NIC sample |
| `run-metrics` | one metrics ingestion pass using each provider's configured source (`pve`, `prometheus` or `none`) |
| `run-charge?timeUnit=minute\|hour\|month` | one charge pass (defaults to `minute`) |
| `run-savings-expire` | expire savings contracts |
| `run-expiry-reminders` | schedule expiry reminder docs |
| `run-reminders` | dispatch due reminders |
| `run-txn-scan` | scan stuck PENDING transactions |
| `run-review` | re-evaluate every profile's suspension (resume path) |
| `run-dunning` | dunning → auto-suspend |
| `run-send-bills` | finalize previous-month OPEN bills |
| `run-collect` | collect SENT bills via card |
| `run-project-deletion` | Delete scheduled projects (⚠ live cloud deletes). Send the operator console bearer in `Authorization: Bearer …`. Requires `admin:project:delete`; an Admin API key is not enough. Returns `409` if another sweep is running. |
| `jobs-selftest` | isolated durable enqueue/claim/commit round-trip, no billing data |
| `jobs-status` | bounded lag-tolerant queue history and WAL replay metadata |
| `sse-emit` | push a synthetic SSE event to open streams |
| `send-test-mail` | render + send a system message template |
| `gen-hmac-key` | mint an Admin-API SigV4 access key pair |

### Operator job API

`internal/platform/job` also exposes `/api/v1/admin/job/*` on the app port,
reusing the **same** in-process job objects. It needs an admin credential (a SigV4
hmac key or an admin / admin-api realm bearer, see [auth.md](auth.md)); an operator's
[role](auth.md#operator-roles) must hold the permission in the table. It works
whatever the scheduler and debug trigger settings are. This is the supported way to
run a job on demand on a production install. Each `POST` runs the same function as
the trigger it replaces and returns `202` when it returned without error (for
`billing/rate` on the native provider that means the durable charge work was
accepted, as with `run-charge`), `500` with the error otherwise, which the API log holds too. Either way the
operator's audit log gets a `RUN` event of type `JOB` with the caller and the job, outcome `SUCCESS` or `FAILURE`:

| Endpoint | Debug trigger it replaces | Operator permission |
|---|---|---|
| `/api/v1/admin/job/billing/rate?timeUnit=minute\|hour\|month` | `run-charge` (`timeUnit` is required here) | `admin:bill:manage` |
| `/api/v1/admin/job/usage/metrics` | `run-metrics` | `admin:service:manage` |
| `/api/v1/admin/job/external-service/sync` | `run-sync` | `admin:service:manage` |
| `/api/v1/admin/job/collect` | `run-collect` | `admin:transaction:manage` |
| `/api/v1/admin/job/savings-contracts/expiry-check` | `run-savings-expire` | `admin:savings_plan:manage` |
| `/api/v1/admin/job/savings-contracts/reminder-check` | `run-expiry-reminders` | `admin:savings_plan:manage` |
| `/api/v1/admin/job/notifications/reminder` | `run-reminders` | `admin:savings_plan:manage` |
| `/api/v1/admin/job/transactions/sync` | `run-txn-scan` | `admin:transaction:manage` |

`GET /api/v1/admin/durable-jobs` (`admin:bill:read`) returns the same history as
`jobs-status` ([durable-jobs.md](durable-jobs.md)). The other triggers
(`run-send-bills`, `run-dunning`, `run-review`, `run-project-deletion`, `run-network-peerings`, the Proxmox
and sandbox jobs, `run-registry-prune`, `run-sso-reconcile`, `jobs-selftest`,
`sse-emit`, `send-test-mail`) have no admin endpoint: they need `PROXCLOUD_JOBS_DEBUG_TRIGGERS=true` (the scheduled
ones also run on their cron). `/api/v1/admin/job/send-bill` answers `202` without running anything. An
Admin API key is minted in the admin console or with `proxcloud-api admin-key create`
([auth.md](auth.md#hmac-keys)), not with `gen-hmac-key`.

---

## Wiring and startup gates (`cmd/api/main.go`)

Cron producers are **started only when enabled**. Workers always process already
accepted durable jobs, even with the scheduler off; a new empty deployment produces
no timed billing work:

```go
// startTimers
if cfg.Jobs.SchedulerEnabled {   // PROXCLOUD_JOBS_SCHEDULER_ENABLED
    sched.Start()                // crons begin firing
} else {
    // wired but dormant
}
if !cfg.Jobs.MaintenanceOff {    // PROXCLOUD_JOBS_MAINTENANCE_ENABLED, on by default
    maintenance.Start()
}
```

The runtime settings (`internal/config/config.go`):

| Env var | Default / effect |
|---|---|
| `PROXCLOUD_JOBS_SCHEDULER_ENABLED` | false; starts timed cron producers |
| `PROXCLOUD_JOBS_MAINTENANCE_ENABLED` | true; the [maintenance jobs](#maintenance-jobs), which charge nothing |
| `PROXCLOUD_JOBS_DEBUG_TRIGGERS` | false; expose management debug triggers (most unauthenticated, development and lab only) |
| `PROXCLOUD_JOBS_WORKER_CONCURRENCY` | 2 per API replica; 1..16 |
| `PROXCLOUD_JOBS_POLL_INTERVAL` | 1s; 100ms..1m, jittered empty/error polling |
| `PROXCLOUD_JOBS_LEASE_DURATION` | 1m; 10s..10m; DB-only transaction deadline is 3/4 of lease |
| `PROXCLOUD_DB_URL` | writable PRIMARY only; every new connection rejects recovery/read-only |
| `PROXCLOUD_DB_READ_URL` | optional read-only HISTORY/metrics; empty uses primary for history |
| `PROXCLOUD_JOBS_RABBIT_FANOUT=true` | startup migration error: drain/reconcile old queue and clear flag |

On the Docker Compose install (`deploy/compose`) the scheduler variable is set by
`./proxcloud-up.sh install --scheduler` and cleared by `--no-scheduler`; what it needs on one host is
in [deploy/compose/README.md](../deploy/compose/README.md#optional-features).

An explicitly configured unavailable history pool returns a stats error; it does
not redirect claims, auth, business reads or writes there. History is always
marked lag-tolerant and never drives replay or financial decisions. No physical
replication is provisioned by the runtime setting.

## Scaling and boundaries

Cron ShedLock is a dispatch throttle, not a promise that a timed-out process stops.
Durable original-cycle identity and the financial receipt make duplicate native
dispatch safe. Workers are bounded per process and claim one job at a time; cancellation
rolls back SQL and leaves claims to DB-clock expiry recovery. Retrying poison is
bounded with exponential backoff/jitter and visible dead letters.

SSE remains an in-memory pool **per API pod**. Competing queue workers are NOT a
broadcast mechanism and this phase adds no event-stream fan-out. The native billing
queue does not automatically make cloud/gateway calls or every email durable.
Separate bounded mail-outbox and invitation composition/status machinery now exists,
with explicit reminder queue-only opt-in and conservative unknown-SMTP outcomes;
there is no blanket production SMTP dispatcher/recipient rollout or legacy fallback.
Read [mail outbox safety limits](mail-outbox-safety-limits.md) before enabling any
producer. Other legacy mail callers retain their documented best-effort behavior.

---

## Source files

- `internal/platform/scheduler/scheduler.go` — cron specs, `Job`, `Register`, `RunLocked`
- `internal/platform/lock/shedlock.go` — the PostgreSQL distributed lock (acquire/release)
- `internal/platform/chargefanout/chargefanout.go` — frozen original-cycle enqueue + finite billing/selftest handlers
- `internal/platform/billingjob/billingjob.go` — the charge/rating driver (`Charge`, `ChargeProfileByID`, `ActiveProfileIDs`)
- `internal/cloud/syncjob/job.go` — the `servicesSync` job
- `internal/cloud/syncjob/pve_meter.go` — the Proxmox sampler and task poller
- `internal/cloud/metricsjob/job.go` — the `usageMetricsFetch` job
- `internal/platform/job/*` — the `/api/v1/admin/job/*` operator API
- `internal/config/config.go` — the `PROXCLOUD_JOBS_*` env gates
- `cmd/api/main.go` — `registerJobs`, `chargeDispatch`, primary worker pool, the mgmt debug triggers, and the enable/start gating

- `internal/durablejobs/` — primary SQL job/outbox store, fenced transitions, bounded workers, lag-tolerant history
- `internal/platform/pricing/receipt.go` — whole-profile atomic receipt; independent of queue payload retention
