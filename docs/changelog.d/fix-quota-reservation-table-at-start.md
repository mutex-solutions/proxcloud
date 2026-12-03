### Fixed

- **Proxmox: one failed first server create no longer makes every later create on that API pod answer 503** (#637,
  refs #583, `internal/platform/project/cloud_quota_reserve_pve.go`). Since #583 a create holds its project's quota in
  the table `pveQuotaReservation`, which the first create of each pod made, once per process. When that failed (a
  short database outage, or a first create whose client had left), it was never tried again: the table stayed
  missing, the reservation inside the transaction failed, and every server create on the pod answered 503 until the
  pod restarted. A create now tries again until the table exists. The cache of cloud resources
  (`internal/cloud/repo.go`) had the same step for its own tables and kept the first failure for good: every row write
  of the pod (a built server's row, the sync) failed until a restart. It now tries again too. Checked with PostgreSQL
  by testcontainers: a first create and a first row write with their context already ended fail, and the next ones
  work (the test fails on the previous `main`). Not verified on a lab.
