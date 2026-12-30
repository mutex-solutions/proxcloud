## 2026-12-29: Select a healthy management server for installer work

**What changed:** The installer separates the server it uses from the addresses it publishes. It checks live VM failure domains and guest clocks and rolls out k3s config changes one server at a time, never one whose restart would cost etcd its quorum.

**Why:** Maintenance should use a surviving member without accidentally bootstrapping a separate cluster or moving the addresses existing callers use.

**Diagrams updated:** None. The installer entry in the [container table](c2-containers.md#container-table) describes these rules.
