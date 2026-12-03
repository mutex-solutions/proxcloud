## 2026-12-01: node visibility of the PVE incident observer on the documented grants (one table row)

**What changed:** no container, component or relation. `pve.ObserveNodes` (through `nodeAuthority`) no longer
reads `Sys.Audit` on `/access` and the ACL list; it proves the token's own `Sys.Audit` on `/` and on
`/nodes/<node>` for every member of `/cluster/status`, before and after the census as before. A privilege the
token's own permissions do not show is a typed error (`missingPrivilegeError` in `vm_inventory.go`) that the
observer maps to `VISIBILITY_UNTRUSTED`; unreadable permission data stays `MALFORMED`.

**Why:** the documented grants (docs/proxmox-permissions.md) give nothing on `/access`, so on a site set up as
documented the observer opened a permanent `VISIBILITY_WARNING` with evidence `MALFORMED` (site check of
2026-12-01, finding 1).

**Diagrams updated:** `c4-code.md`, "Operator PVE incident observations": the row `pve.ObserveNodes`. No element
or relation is added.
