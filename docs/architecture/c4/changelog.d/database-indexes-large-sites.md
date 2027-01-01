## 2026-12-31: Indexes for large tables, and finished charges leave the queue

**What changed:** `pgdoc.BuildIndexes` builds the indexes of `auditEvent` and `bill` with `CREATE INDEX CONCURRENTLY` in a goroutine of the API, started after the listeners. One replica builds under an advisory lock that the others only try for, and an index that a broken-off build left is dropped and built again, if it is on the same table with the same columns. Another index of that name stays and is reported. `cloudResource` gets three indexes with the start. A job claim reads the expired and the pending partial index one after the other and stops at the first free row. The maintenance job `jobCleanup` deletes succeeded charges after 24 hours. A customer's read of the audit log ends after 10 seconds; its indexes hold the timestamp, so a shorter period reads less.

**Why:** On a site with half a million audit events each search read the whole table and slowed every customer down. An ordinary index build would stop writes for its whole length, and building before the API answers would keep a large site down for minutes. A replica that waited for the lock would hold a snapshot that the build waits for, so the two would block each other.

**Diagrams updated:** none. The same API uses the same database.
