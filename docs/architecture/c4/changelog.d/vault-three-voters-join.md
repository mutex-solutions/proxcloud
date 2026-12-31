## 2026-12-31: Three Vault voters join and restart one at a time

**What changed:** `platformlife/vault_ha.go` runs the chart stages `join-one` and `complete` in the phase `joining_voters`, reads the voters from the Raft configuration, the autopilot state and their pods, and restarts them after a chart change. Before a voter is rendered, the portal names a machine in its claim, so that the storage driver makes the disk, and checks disk and host. A restart is an eviction, and the pod template has a checksum of the server configuration. The commit of the third voter records its disk, the component and the phase `running` together. The evidence login may ask the active voter to step down, and the private edge has a route for it. The disruption budget renders only with three voters.

**Why:** A ready pod or a voter flag alone does not show that a voter has caught up, and OpenBao's own view of a stopped voter is up to ten seconds old. Both are checked, with 30 seconds after the start of a pod, before the next voter is touched. A drain can take a voter after that check, so Kubernetes counts it and the restart against one disruption budget. A voter that starts has joined Raft at once, so its disk is checked before.

**Diagrams updated:** none. Updated the code view.
