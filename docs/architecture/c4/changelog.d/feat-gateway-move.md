## 2026-12-31: Move managed clusters between gateway addresses

**What changed:** An installer task changes the gateway address in the portal's Application, in each cluster's CSI controller Secret and in each cluster's Application (`loadBalancer.gatewayURL`), then waits for the controllers. A pod on the services cluster checks the new address against the authority that the cluster already trusts. An annotation on the Secret and on the controller's pods (`proxcloud.io/gateway-url`) shows a repeated run whether the restart is still owed.

**Why:** Clusters made before management HA kept calling the first management server, and those made after it would lose the gateway at a cutback.

**Diagrams updated:** none. The same controllers call the same gateway with the same credentials.
