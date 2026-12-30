## 2026-12-30: Project ISO URL staging and copy journal

**What changed:** The project API reserves disk quota and staging space in PostgreSQL before reading a URL body. It records the storage target before dispatch and retains a provider-wide upload hold if PVE's result is unknown. Delete checks project ownership, claims, task and storage evidence. Teardown uses the same path after removing VMs.

**Why:** Neither a disconnected client nor an expired lock proves that PVE has finished copying an ISO. Image and template uploads share the same spool disk.

**Diagrams updated:** C3 Proxmox provider components table. No S6 qualification, browser upload or VM attachment is implied.
