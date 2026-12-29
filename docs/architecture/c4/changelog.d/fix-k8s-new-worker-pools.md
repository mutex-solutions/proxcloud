## 2026-12-29: new Kubernetes workers wait before they join Service pools

**What changed:** The portal keeps a worker it has just heard of out of a Service's pools for 15 seconds while another member serves, and a timer starts the pass that adds it. The state keeps the end of each wait in `State.Joining`, and only the final render leaves the worker out. The controller sends the existing drain hints for 30 seconds after a Node's Ready condition changes. The protocol has no new field.

**Why:** A new worker's node ports can stay silent for some seconds after Ready, and HAProxy sends connections to a new member until its first checks fail. The early removal of departing workers already narrows pools in the render, so the other end uses the same place: the config is still measured with every worker in, and a selector that a held TLS change keeps stays complete. See #1508.

**Diagrams updated:** none.
