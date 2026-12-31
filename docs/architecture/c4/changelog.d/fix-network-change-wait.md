## 2026-12-31: network changes wait for the site's lock

- Every caller takes the `sdn-apply` lock through `project.HoldSDN`, which polls for a bounded time and keeps no database connection while it waits. Requests wait 20 seconds, a project's teardown 4 minutes, a scheduled provider sync 4 minutes for the whole run. A client that leaves ends its wait.
- What a request read before the wait is checked again under the lock: a network create asks whether the project is still active, a network delete reads its row again and looks there for a cluster that holds addresses on the network.
- `project.DeletionJob` tears down up to four projects at a time. The job's own lock still lets one replica sweep at a time.
