### Fixed

- **A server create waits out the template's clone lock, and a create that ends after its project started its
  deletion is undone** (closes #595, `internal/cloud/pve/write.go`, `internal/platform/project/cloud_writes_pve.go`).
  Proxmox clones one template at a time and refuses a clone asked for meanwhile with `can't lock file`. A create, and a
  rebuild's donor clone, asked again three times within about 3 seconds, so in a burst of creates on one template the
  fourth failed while the first clone still copied its disk. Both now ask again after a wait that doubles from 0.5 s
  up to 15 s, drawn between half and all of it so the burst does not ask in step, until the create's own 15 minutes
  run out. Separately, the project's gate (deleting or suspended) was asked only when the request came in, and a
  create runs for minutes: one that finished after the project's teardown had read its pool left a server there.
  The gate is now asked once more, on the project as it is then, just before the build gets its name; a project that
  is deleting, suspended or gone by then undoes the create (the VM is destroyed, its address and seed released, no
  row written) and the answer is the gate's (`409` "This project is being deleted"). The per-server lock the issue
  also proposed is not added: the project lease that resize, delete and (since #616) rebuild hold covers the unsafe
  case.
- **Liveness asks the API port** (`internal/health/health.go`, `cmd/api/main.go`). `GET /actuator/health` on the
  management port answered `UP` for as long as that port answered, so an API port that took connections and never
  answered was not restarted. Liveness now asks the API port for `/openapi.json` (a static route: no database, no
  authentication) on a new connection and answers `503 DOWN` when it does not answer within the probe's time; the
  database stays a readiness check only, so its outage restarts nothing. While the pod drains liveness stays `UP`:
  the API port closes first on purpose. Each probe adds one access log line for `GET /openapi.json` (every 10 s).
