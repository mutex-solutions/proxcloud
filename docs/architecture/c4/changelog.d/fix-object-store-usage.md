## 2026-12-26: The object stores of a platform have a place for temporary files

**What changed**
- Platform BOM: the two object stores can have `tmpDir` (`bom.go`), which their pods get as `TMPDIR`
  (`objectstore_run.go`: `storeChartValues`). It is `/data/.rustfs.sys/tmp`, on the data volume. The plan has the row
  `objectstore.tmpDir` (`plan.go`) where a run has begun to install the stores (`sandbox_functions.go`: `featureRows`).
- RustFS backend (`objectstore_rustfs.go`): a bucket's count from before the last start of the store is unknown usage.

**Why**
- RustFS reads its saved count of a large bucket through a temporary file. The pods have a read-only root and no
  `/tmp`, so the sizes of all buckets stayed at an old count: too small after uploads, too large after deletions, and
  bills with them.
- The directory is one that RustFS makes at each start. An `emptyDir` would hold up a drain of the machine by hand,
  and with a size limit it could have the pod evicted.
- After a restart the store answers with its last count, without what was written and deleted since. The restart of the
  upgrade must not bill deleted objects again.
- It comes with the BOM, because it restarts the stores: an update of the portal must not.

**Diagrams updated:** none; no container, edge or protocol changes.
