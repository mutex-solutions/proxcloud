## 2026-12-31: The project's holder lease is given in the order it was asked for

`lock.Leases.Acquire` keeps a place in the new table `operationLeaseQueue` for a try that finds the lease taken, and passes nobody who has an earlier live place, on any replica. A place lives 5 seconds after its last try, so a process that died holds nobody up for long. Waiting is still a short statement four times a second and holds no database connection. A replica of the version before does not look at the queue; the lease itself still admits one holder only.

**Diagrams updated:** None.
