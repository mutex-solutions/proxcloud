## 2026-12-31: long sandbox and runner work holds a lease row

- The capture lock of a sandbox (command, pause, snapshot, automatic action) and the listener lock of a runner pool are
  renewed leases in `shedLock` (`lock.HoldWork`) and no longer PostgreSQL session locks, so they pin no connection of the
  eight that an API pod has for session locks. The work's context ends before another replica can take the lease.
