### Fixed

- **Proxmox: a server created with `egressPolicy: deny` keeps its record when a sync runs while it is being built**
  (#695, refs #690, `internal/platform/project/cloud_egress_pve.go`, `internal/platform/project/cloud_writes_pve.go`). A
  create that asks for `deny` writes the server's egress record before the build gets its name. The services sync looks
  each recorded server up, and the lookup refuses a VM that still carries a build name as "not in this project"; the
  sync's egress pass took that for a vmid in another project's pool and deleted the record. The VM kept `policy_out
  DROP`, the server's row read `egressPolicy: allow`, and no later pass checked or repaired that server's filter; only a
  new `SET_EGRESS_POLICY deny` wrote the record back. The pass now leaves a vmid whose VM is still being built alone:
  its record stays, nothing is written to the VM, and the pass reports no error. A vmid in another project's pool loses
  its record as before. A vmid that holds another VM (uuid) loses it once that VM has its name; while that VM is still
  being built the record now stays for that pass, where it was dropped before. By the same mistake the pass used to drop
  the record of a create that died after writing it (the process ended, or the create failed and its VM was not
  confirmed destroyed). That record now outlives the build; nothing reads it while no server holds the vmid. So that it
  is never read for the next server, a server create that gets the vmid forgets a record of that vmid older than itself
  before it writes the server's row: a server created with `allow` does not read `deny` from it once its create has
  answered. A `deny` create is not asked to forget anything: it already replaced an older record with its own. Not
  covered: a list read in the seconds between the new build getting its name and the create writing its row can still
  show `deny`; until that create ends, the answer of an outbound rule of a group the new server uses can count it among
  the servers the rule is enforced on; and a VM that takes the vmid without a server create (an image, a worker of a
  Kubernetes cluster) keeps the record until a sync pass sees the vmid hold another VM and drops it, without writing to
  that VM. A record dropped before this change is not restored. A server it happened to reads `egressPolicy: allow`
  while its VM's firewall options in Proxmox still have `policy_out DROP`: set it to `deny` again, or to `allow` to open
  it. Checked against PostgreSQL: the pass with a fake Proxmox API
  (`TestServerEgressSyncKeepsTheRecordOfAServerBeingBuilt`), and the create's step on the record store
  (`TestServerCreateForgetsAStaleEgressRecord`); each fails without its part of the change. The step is tested by
  itself: no test runs a whole server create. Not verified on a lab.
