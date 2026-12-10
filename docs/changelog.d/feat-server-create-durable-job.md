### Upgrade notes

- **A server create on Proxmox answers `202 Accepted`, before the server exists** (#642, refs #591,
  [api.md](docs/api.md#a-server-create-answers-202-proxmox)). A client that read the built server from the create's
  answer has to read the row again (`GET /api/v1/project/{id}/cloud/{resourceId}`) until `data.server.status` leaves
  `BUILD`; a refusal the build meets arrives as the row's `ERROR` with `data.server.fault.message`. Scripts and
  tools that expect `200` from a server create need that change before the upgrade. **Before going back to an
  earlier release**, let every server create end (no row in `BUILD`: `GET /api/v1/admin/durable-jobs` shows no
  `pve.server.create/v1` job pending or running) and delete the rows of failed creates (`ERROR`, `externalId`
  `pc-build-…`): an earlier release reads such a row as a server whose vmid it cannot parse, so its project's whole
  server inventory is held back, and it cannot delete the row.

### Changed

- **A server create on Proxmox answers `202 Accepted` and builds in a durable job** (#642, refs #591,
  `internal/platform/project/cloud_server_job_pve.go`, `cloud_writes_pve.go`, `internal/cloud/pve/{write,building}.go`,
  job kind `pve.server.create/v1`). `POST /project/{id}/cloud` with type `SERVER` still checks the request, places the
  server and holds the quota, and answers every refusal at once (`400`, `409`, `503`); then it writes the server's row
  in `BUILD` and answers `202` with it instead of `200` with the built server (about 40 s, up to 15 minutes). The row
  it answered with becomes the server's: its `externalId` is a build name (`pc-build-…`) until the server exists, then
  the vmid. A build that fails shows `ERROR` with the reason, releases the quota and frees the `Idempotency-Key`
  (written by the row's id, in one transaction with the key: a request's process whose clock runs ahead no longer
  keeps the row in `BUILD`); delete the row and create again. The create's audit event is written when its job ends,
  in the name of who asked: `SUCCESS` under the vmid, or `FAILURE` with the reason (it was a `SUCCESS` under the build
  name at the `202`). A job that any API process takes builds the server, with every step of a create in the request:
  the outbound filter (`egressPolicy: deny` and its record), the project's gate asked again before the rename
  (`StillWanted`), the security group members. A build stops before another process may take its job: when a renewal
  finds the lease lost, and two thirds of a lease after the last renewal that held, even while a renewal hangs; what
  it allocated for a clone it undid (address, seed, egress record) is given back all the same, so the server the next
  run builds holds one address. At a stop the API cancels its builds and waits, within the shutdown grace, for them
  to undo what they made; a seed write is never cut half way, so no seed claim is left on the provider. Once the lease
  has run out (a minute) another process removes a clone still under its build name, with its address, seed and
  egress record, and builds again, or takes a server that already has its name, without a second clone; it starts it
  only if the project still takes new usage, and waits (15 s at a time, up to an hour) for a clone or a server on a
  node that is down instead of cloning again. A job that dies without ending its create is ended by the runner's
  dead-job pass, and a project that no longer exists fails its create at once. Before each clone the job resolves the
  image again and clones only its template: an image deleted while the create waited fails the create ("Image … is no
  longer available"), and its freed vmid, which Proxmox gives to the next VM, maybe another project's, is never
  cloned. The placement counts the provider's queued creates on the node they were placed on (CPU, memory, spread
  group), so creates sent one after the other no longer all take the same node. The quota reservation (and a GPU
  create's PCI mappings) is held for as long as the row may stay pending, 24 hours at most. Until it exists, a
  server's row is not billed (billing starts when the server is there, as before), counts in the quota through its
  reservation only, and answers `409` with `Retry-After: 10` to actions, to a delete and to a volume create, an image
  or an attach that names it as `serverId` (no longer `404`); the sync keeps it for up to 24 hours. The password
  reaches the job only as its bcrypt hash, also for PVE's `cipassword`; user data is stored encrypted, as in the
  seed. **The console** goes to Servers as soon as the create is accepted; the server list and the server page refresh
  every 5 s while a server is in `BUILD`, and the server page shows why a create failed. The MCP tool `create_server`
  tells an agent to read the row until it leaves `BUILD`. The shutdown grace stays 16 minutes
  (`PROXCLOUD_SERVER_SHUTDOWN_GRACE`, chart `api.shutdown.graceSeconds: 960`, Compose `stop_grace_period: 17m`): a
  rebuild, an image made from a server and a load balancer create still run inside their request.
  `test/e2e/iaas_parity.py` reads a server create's `202` and its row's fault. Tested against a fake cluster
  (`TestServerCreateJobResumesAfterTheProcessStops`, `TestServerCreateJobFailures`, `TestServerCreateJobLeaseAndStop`,
  `TestResumedServer`, `TestRemoveBuild`, `TestWithLease`, `TestPendingServerRowAnswers`) and
  `test/e2e/test_iaas_parity.py` against a fake API; not run on a lab.
