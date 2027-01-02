## 2026-12-31: Peering lock contention and project deletion during domain retirement

`SweepPeerings` gives other callers time to acquire `sdn-apply` between rows. A pass remembers unavailable locations, not successful withdrawals. It still checks the other side and rereads each row under the lock before acting.

`TeardownProject` now defers only zone, certificate and DNS credential cleanup for retiring function domains. The existing deletion wait keeps the project in `DELETE_IN_PROGRESS` without delaying unrelated resources or hiding a failed deletion.
