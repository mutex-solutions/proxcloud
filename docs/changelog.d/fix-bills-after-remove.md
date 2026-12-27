### Upgrade notes

- **An upgrade does not end charges for data an earlier release deleted.**
  - If you switched off object storage with its data and the platform still runs, leave storage off. Start another apply with
    `deleteData: "delete the data"`. You cannot switch the stores back on there.
  - If you removed managed services, check the old providers before you install again. The Remove erased the keys.
    Confirm each deleted store or registry by provider id through the API. This also works if you disabled the provider
    or switched off storage first. A repeat Remove alone cannot end those charges.
  - There is no automatic refund. Check the bills since the first run against the provider ids and row counts in the API log
    ([What a Remove ends](docs/managed-services.md#what-a-remove-ends)).
- **You cannot switch on or repoint a store or registry while a run removes it or after the data is gone** (`409`).
  Add a new provider for a cluster or store of your own.
- **A Remove leaves a provider you pointed at your own cluster or store in use**, with its customers' resources and bills.
  Rename it if the next install stops with `provider_conflict` instead of overwriting its connection. **Sandboxes are different:**
  the first Remove disables the sandbox provider wherever it points. If you give it another kubeconfig and switch it on after
  the Remove, repeating that Remove leaves it on
  ([details](docs/managed-services.md#a-provider-that-you-pointed-at-your-own-cluster-or-store)).
- **A bucket cannot be created on a disabled object storage provider** any more (`409`). The console did not offer it.
- The upgrade itself changes no provider, resource or bill.

### Fixed

- **What a Remove of managed services deleted is no longer billed** (`internal/platformlife/runner.go`,
  `internal/platform/admin/platform.go`). The images in the container registry and the buckets of the managed store were deleted, and
  every project went on paying for them at the size that was read last, for good. Their rows now end in the write that wipes the
  records of the platform, the last step of the Remove, and so do those of clusters and databases that were lost with it. The hour
  in which it ended is the last one billed. A Remove that failed or was cancelled before it ends nothing, and neither does an outage
  ([What a Remove ends](docs/managed-services.md#what-a-remove-ends)).
- **The same for the buckets when object storage alone is switched off with its data** (`internal/platformlife/objectstore_off.go`).
  The apply also disables the object storage provider now, before it deletes anything.
- **A project can be deleted after a Remove or a switch-off** (`internal/platform/project/teardown.go`). Its deletion waited without
  end for a registry, a store or a cluster that was gone, or for its backup user on the internal store. While they are only away it
  still waits.
- **A late reply from a store cannot restart charges** after removal or put an old bucket on the next store. If the store
  changes during bucket creation, check the bucket list before trying again (`409`).
- **A save of a provider no longer undoes a concurrent switch-off** (`internal/platform/admin/externalservicemut.go`).
  A conflicting backup edit returns `409`. After switch-off you can save an external backup destination.
