## 2026-12-31: The customers' object store counts its buckets at a pace the platform sets

**What changed:** The platform BOM has `countIops` for the customers' object store (`bom.go`), and its pod gets it as the disk budget of RustFS's scanner (`objectstore_run.go`: `storeCountEnv`). The plan has the row `objectstore.countIops` for the restart. The services sync stores what a RustFS store does not say of the sizes of its buckets as `config.bucketSizes` of the provider, and the provider's page shows it.

**Why:** Left to itself the scanner takes 100 disk operations a second on a disk that calls itself rotational, as most virtual disks do. Beside 200,000 objects a new bucket had no size for hours, was billed at 0, and nothing said so.

**Diagrams updated:** none.
