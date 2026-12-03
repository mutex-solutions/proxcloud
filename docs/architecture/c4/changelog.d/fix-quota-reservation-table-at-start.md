## 2026-12-03: a server create makes the quota reservation table until it exists (#637, refs #583, no new element)

**What changed:** no container, component or relation. `Handler.reservePVEServer`
(`internal/platform/project/cloud_quota_reserve_pve.go`) creates the `pveQuotaReservation` table (and reads the
project's rows, which creates theirs) before its transaction until that has worked once in the process; it was a
`sync.Once`, so a first attempt that failed was never repeated. `cloud.Repo.ensure` (`internal/cloud/repo.go`), the
same step for the cloud resource tables before a row write, kept its first error for good; it now tries again too.

**Why:** one failed first attempt (a short database outage) left the table missing, so the reservation inside the
transaction failed and every server create on that API pod answered 503 until the pod restarted.

**Diagrams updated:** none (the create-server sequence in `c4-code.md` is unchanged).
