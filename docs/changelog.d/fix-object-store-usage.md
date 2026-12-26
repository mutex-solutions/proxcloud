### Upgrade notes

- **Where object storage runs, the upgrade of the platform to this release restarts both object stores once.** Object
  storage was away for 13.3 to 14.0 seconds in six restarts on a test cluster of one machine. It takes longer when a pod
  comes back on another machine: not measured. A transfer that is open is cut, and a database backup that runs meanwhile
  can fail and must be started again. The plan names it in the row `objectstore.tmpDir`.
- **After it the sizes of buckets on bills can change, and rise a lot.** Up to platform release 0.17.1 a store stopped
  counting once one of its buckets had several thousand folders. From then on its buckets could be billed at an old size:
  too small after uploads, too large after deletions. After the restart a store counts all its buckets again, and bills
  use the counted sizes from the first sync that reads them. Tell customers with much data before the upgrade. Quotas of
  buckets were not affected.
- **The count takes minutes, and hours on a large store.** RustFS cuts one count after 30 minutes and goes on in a later
  one. On test machines the sizes of buckets to which nothing was written meanwhile were right 16 minutes after the start
  with 180,000 objects, and 109 minutes after it with 500,000. The line `Scanner cycle deadline expired` in the log of the
  store is no fault: the count is still under way.
- **Until then all buckets of the store have the size of its last count from before the restart, changed by what is written
  and deleted after it, and each hourly charge uses it. A bucket that was emptied shortly before the upgrade can be
  charged at its old size for these hours**, and on a store that had stopped counting also one that was emptied long
  before. With a price by the month the running month is charged at that size. Nothing of it is taken off later.
- **A bucket that is written to all the time can stay wrong after the count too, and is charged so**, until the store counts
  it in a pause of its writes.
- **With the built-in billing no hour before the count is billed at the counted size, and nothing billed before is
  changed**, also not where the size was too large. With a price by the month the running month is charged at a larger
  size, and a smaller one takes nothing off. A separate rating service (`PROXCLOUD_BILLING_PROVIDER=external`) must honor
  the sizes of the past that it is sent. One that does not bills all hours since its last charge at the new size
  ([details](docs/billing.md#resources-whose-values-change)).
- **An update of the portal alone does not repair it**, nor does an apply on an older platform release: no store
  restarts, and the sizes stay wrong until the platform is upgraded ([how to see whether a store is
  affected](docs/managed-object-storage.md#the-size-of-a-large-bucket)). A RustFS VM of the Ansible installer does not
  have the fault.

### Fixed

- **The object stores of a managed platform count large buckets again** (`internal/platformlife/objectstore_run.go`,
  `deploy/platform/platform-bom.yaml`). RustFS reads its last count of a large bucket through a temporary file, and
  its pods had no place for one: each count failed with `Read-only file system (os error 30)`. The sizes of all
  buckets of the store then stayed at an old count. The platform BOM gives both stores a directory on their data
  volume for it.
- **The plan of an upgrade no longer announces an interruption of object storage that does not exist yet**
  (`internal/platformlife/sandbox_functions.go`, `internal/platformlife/autoscale.go`). An apply that upgraded the platform
  and asked for object storage for the first time had the row of the gateway's move and the warning that transfers are cut.
  One that also turned on autoscaling of the group `system` said that both object stores restart.
