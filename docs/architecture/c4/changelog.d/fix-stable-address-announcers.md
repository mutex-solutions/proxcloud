## 2026-12-23: the machines that answer for the load balancer addresses

**What changed**
- The platform run names the node groups whose machines answer for the addresses of the platform cluster: the value
  `platform.metallb.nodeSelectors` of the chart `proxcloud-platform` 0.1.5, rendered into the L2Advertisement `services`.
  It is `system`, and with fewer than two machines there also `kamaji` and `dbaas` where they have a fixed size.
- Stage 7 takes a group that starts to autoscale off that list before it writes the group's new size. It renews
  the seed ArgoCD's token for the platform cluster first, as stage 8 does, because that sync needs it.
- New record: `status.clusters[].announcers` and `announcerMachines`. New plan row: `announcers`.

**Why**
- A MetalLB speaker that starts answers for every address until it has found the others, so every machine that joined
  `system`, `kamaji` or `dbaas` cut connections to all tenant cluster APIs and databases (#1202).

**Diagrams updated:** none: no container and no edge changes.
