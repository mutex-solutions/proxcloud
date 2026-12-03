### Changed

- **A server create on Proxmox answers `202 Accepted` and builds in a durable job** (#591,
  `internal/platform/project/cloud_server_job_pve.go`, `cloud_writes_pve.go`, `internal/cloud/pve/{write,building}.go`,
  job kind `pve.server.create/v1`). **An API change for clients:** `POST /project/{id}/cloud` with type `SERVER` still
  checks the request, places the server and holds the quota, and answers every refusal at once (`400`, `409`, `503`);
  then it writes the server's row in `BUILD` and answers `202` with it instead of `200` with the built server (about
  40 s, up to 15 minutes). A client that read the server from the create's answer has to read the row again until it
  leaves `BUILD` ([api.md](docs/api.md#a-server-create-answers-202-proxmox)); a refusal the build meets (no capacity left
  on the node, a privilege the provider's token lacks) arrives as the row's `ERROR` with `data.server.fault.message`, no
  longer as the create's status. The row it answered with becomes the server's: its `externalId` is a build name
  (`pc-build-…`) until the server exists, then the vmid. A build that fails releases the quota and frees the
  `Idempotency-Key` (also when it fails before the request's key is settled); delete the row and create again. A job
  that any API process takes builds the server: a process that stops in the middle is not waited for, and once its
  lease has run out (a minute) another process removes a clone still under its build name, with its address and seed,
  and builds again, or takes a server that already has its name, without a second clone. A job that dies without
  ending its create is ended by the runner's dead-job pass, and a project that no longer exists fails its create at
  once. Before each clone the job resolves the image again and clones only its template: an image deleted while the
  create waited fails the create ("Image … is no longer available"), and its freed vmid, which Proxmox gives to the
  next VM, maybe another project's, is never cloned. The quota reservation (and a GPU create's PCI mappings) is held
  for as long as the row may stay pending, 24 hours at most, not 25 minutes, so a create that waits in the queue, on a
  busy clone or for the next process keeps its quota. Until it exists, a server's row is not billed (billing starts
  when the server is there, as before), counts in the quota through its reservation only, and answers `409` to
  actions; the sync keeps it for up to 24 hours. The password reaches the job only as its bcrypt hash, also for PVE's
  `cipassword`; user data is stored encrypted, as in the seed. **The console** goes to Servers as soon as the create
  is accepted; the server list and the server page refresh every 5 s while a server is in `BUILD`, and the server page
  shows why a create failed. The MCP tool `create_server` tells an agent to read the row until it leaves `BUILD`, for
  `ACTIVE` or `ERROR` with its reason, not to wait for `ACTIVE` alone. The shutdown grace stays 16 minutes
  (`PROXCLOUD_SERVER_SHUTDOWN_GRACE`, chart `api.shutdown.graceSeconds: 960`, Compose `stop_grace_period: 17m`): a rebuild, an image made from a server and a
  load balancer create still run inside their request, and a rebuild cut half way can leave its server without a boot
  disk. `test/e2e/iaas_parity.py` reads a server create's `202` and its row's fault. Tested against a fake cluster
  (`TestServerCreateJobResumesAfterTheProcessStops`: a process stopped during the clone and one stopped after the
  rename; `TestServerCreateJobFailures`: a source that is no longer the template, the quota held past 25 minutes, a
  project gone, a dead job, a key settled after the build failed) and `test/e2e/test_iaas_parity.py` against a fake
  API; not run on a lab.
