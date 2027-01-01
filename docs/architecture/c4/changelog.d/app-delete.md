## 2026-12-31: The end of an app

`pveDeleteResource` has a case for `APP` (`cloud_app_delete.go`). Under the app's lock it turns the run off, removes the DNS records of
both owners and asks the DNS engine what is still held, releases the certificates, and ends each server by its recorded UUID and its
exact address allocations. Each step may run again. A failed create is settled from `data.createBuild`, which `failServerJob` now keeps on the row
(`cloud_app_settle.go`): the clone under its build name and its recorded UUID, or the VM with that UUID, and nothing on a guess. When the
sync has let the row go, the row's archive says the same (`Repo.FindArchived`, `SetArchivedPending`).

`PublicIP.RowID` names the `SERVER` row an address was allocated for. An app's delete finds its addresses by it, whoever has the VM number
by then. `PublicIPRepo.release` and `ReleaseIfUnchanged` keep every allocation that an app has on record (`appHolds`); only `ReleaseExact`
and the project's teardown free those. Every release deletes the allocations it found first, by ID, project, server and creation time:
what gets the same VM number while the file share guard works stays.

`RemoveBuild`, `undoBuild` and `ResumedServer` go by the UUID in effect, not by one that waits for the next start. The next run of a server
or load balancer create removes only the clone with the UUID on its record. The project teardown also asks for the VMs in
`data.createBuild` (`appLeftVMs`) before it gives anything back.

The project teardown settles the apps first (`settleApps`), holds the Proxmox part back while a name is held, and deletes the
`app_instance` rows before the project is `DELETED`. A suspension waits for each app's lock (`WaitForApps`) beside those of the load
balancers.

**Why:** Proxmox gives the number of a deleted VM to the next one, and an address that a DNS record still names would send the
customer's visitors to somebody else.

**Diagrams updated:** None.
