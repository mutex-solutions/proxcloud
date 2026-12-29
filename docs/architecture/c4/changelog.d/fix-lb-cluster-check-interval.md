## 2026-12-29: a cluster's balancer checks its workers every second

**What changed:** The HAProxy configuration of a Kubernetes cluster's balancer has one more line, `default-server inter 1s fall 3`. Balancers of servers and the mark that the prepared images look for are as before.

**Why:** HAProxy takes a new member for healthy until its first check fails. A new worker's node ports can stay silent for some seconds after its Node is Ready.

**Diagrams updated:** None.
