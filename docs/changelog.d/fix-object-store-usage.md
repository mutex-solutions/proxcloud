### Upgrade notes

- **Where object storage runs, the upgrade of the platform to this release restarts both object stores once.** Object
  storage was away for 13.3 to 14.0 seconds in six restarts on a test cluster of one machine. It takes longer when a pod
  comes back on another machine: not measured. A transfer that is open is cut, and a database backup that runs meanwhile
  can fail and must be started again. The plan names it in the row `objectstore.tmpDir`.
- **After it the sizes of buckets on bills can change, and rise a lot.** Up to platform release 0.17.1 a store stopped
  counting once one of its buckets had several thousand folders. From then on its buckets could be billed at an old size:
  too small after uploads, too large after deletions. The counted size is used from the first sync that reads it, some
  minutes after the restart (16 for a bucket of 180,000 objects on a test machine). Tell customers with much data before
  the upgrade. Quotas of buckets were not affected.
- **With the built-in billing no hour before that is billed at the new size, and nothing billed before is changed**, also
  not where the size was too large. With a price by the month the running month is charged at a larger size, and a
  smaller one takes nothing off. A separate rating service (`PROXCLOUD_BILLING_PROVIDER=external`) must honor the sizes of
  the past that it is sent. One that does not bills all hours since its last charge at the new size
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
- **A restart of a RustFS store no longer bills deleted objects again** (`internal/cloud/client/objectstore_rustfs.go`).
  Until it has counted anew the store answers with its last count, from before the restart. The portal took that for the
  size. It now keeps the size it had until the new count. Only a sync in the first minute after the start, and a bucket
  that is written to meanwhile, can still show the old count
  ([details](docs/managed-object-storage.md#the-size-of-a-large-bucket)).
- **The plan of an upgrade no longer announces an interruption of object storage that does not exist yet**
  (`internal/platformlife/sandbox_functions.go`). An apply that upgraded the platform and asked for object storage for the
  first time had the row of the gateway's move and the warning that transfers are cut.
