### Upgrade notes

- **Load balancer addresses of the platform can move once in the platform upgrade** (#1202): tenant cluster APIs, databases
  and ArgoCD. The plan has the row `announcers` when they do. A connection open to an address that moves can be cut, and
  the client must open it again. How many requests fail then was not measured on a site: choose a quiet hour. With one
  machine in each of `system`, `kamaji` and `dbaas` nothing moves.
- **Give the group `system` two machines.** With one, the machines of `kamaji` and `dbaas` answer too where these groups have
  a fixed size, and a machine that joins them still disturbs the addresses. When both autoscale, the one `system` machine
  answers alone, and no address answers while it is away. The plan says so, also when `system` goes down to one machine later.
- **A later change of the groups can move addresses twice**, in stages 7 and 9, for example `system` from one machine to two.
  The row `announcers` says so, and warns when a machine is added to a group that answers.

### Fixed

- **A new machine of the platform cluster no longer disturbs every load balancer address** (#1202). MetalLB on a machine
  that joins answers for all addresses until it has found the other machines: on a test site a customer cluster with three
  control planes lost about 340 requests in 25 seconds, and none of its pods had moved. Now only the machines of `system`
  answer when it has two or more, so a machine that joins or leaves `kamaji`, `dbaas` or the sandbox group, also one the
  autoscaler adds, moves no address. A group that starts to autoscale stops answering before its first new machine can join.
  A machine added to `system` still can move addresses
  ([managed-services.md](docs/managed-services.md#which-machines-answer-for-the-addresses)).

### Changed

- The chart `proxcloud-platform` 0.1.5 takes `platform.metallb.nodeSelectors`, the machines that answer for the addresses.
  Empty, it renders what 0.1.4 rendered. The platform BOM names 0.1.5 on `capi`, `capi-tenant` and `platform`; the chart is
  published by its own tag.
- `status.clusters[].announcers` of an installation holds the groups a run named, `announcerMachines` the machines of each.
