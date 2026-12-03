## 2026-12-03: clone lock backoff, the create's gate asked again, liveness asks the API port (#644, closes #595, no new element)

**What changed:** no container or relation; two behaviour changes in components.

- Proxmox servers (`internal/cloud/pve/write.go`): `CreateServer` and `cloneRetry` retry a refused clone (`can't
  lock`, `already exists`) through `retryClone`: a jittered wait doubling from 0.5 s to 15 s, until the caller's
  context ends (was three tries within about 3 s). `CreateServerReq.StillWanted`, asked just before the build gets
  its name; an error goes through `undoCreate`.
- Project handlers (`internal/platform/project/cloud_writes_pve.go`): `stillWanted` reads the project again and runs
  `refuseNewUsage` on it, passed to every Proxmox server create (`pveBuildServer`, tenant servers and load balancer
  appliances).
- Health (`internal/health/health.go`, `cmd/api/main.go`): `Handler.Live` and `Answers`; liveness on the management
  port asks the API port (`127.0.0.1:<server.port>/openapi.json`, a new connection each time) and stays `UP` while
  draining.
- Diagrams: `c4-code.md` sequence (a) (the retry, the recheck and its undo), `c3-components.md` (Health row).
- Tests: `building_test.go`, `rebuild_test.go`, `drain_test.go`, `cloud_create_gate_integration_test.go` (in the
  project integration list of `test.yml`). Docs: `docs/cloud-integration.md`, `docs/architecture.md`, `CHANGELOG.md`.

**Why:** the post-merge triage of #583 and #585 on #595 left three items for after v0.13.0. A burst of creates on
one template failed on the template's clone lock while the first clone still copied its disk. A create that finished
after the project's teardown had read its pool left a server in a project on its way out, since the gate ran only at
the request. The probes reach the management port only, so an API port that stopped answering was never restarted.
