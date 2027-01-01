## 2026-12-31: a cluster's new worker starts as down in its balancer

**What changed:** The script that applies an HAProxy configuration to an appliance adds a line for each new worker of a Kubernetes cluster to the saved member state that the reload reads (`haproxyNewDown`, `internal/cloud/pve/lb.go`). The line says that the worker is down. It is written only beside a worker of the same pool that is up and stays. If that worker leaves before the new one has its good checks, and the new one has failed no check, the line goes and the new one starts as up. After a failed check it counts as a worker that recovers and stays down until its good checks. On every balancer the script also takes the port of the health check out of the saved state. The configuration itself is as before.

**Why:** HAProxy before 3.1 takes a new member for healthy until its first check fails. A new worker's node ports can stay silent for some seconds after its Node is Ready, and a rolling upgrade lost a request there. HAProxy prefers a saved check port to the one of its configuration, so members were asked on the old port after a change of it.

**Diagrams updated:** None.
