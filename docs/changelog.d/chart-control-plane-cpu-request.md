### Upgrade notes

- **A services cluster that the installer built, with a sandbox cluster on it:** `make upgrade` moves the sandbox cluster to chart 0.3.2, whose
  control plane requests CPU, as `make install` does. Both leave an etcd that runs as it is, without a request. Keep this order: give etcd its
  request by hand ([how](docs/install.md#a-cpu-request-for-an-etcd-that-runs)), then `make services`, then `make upgrade`. When a running
  cluster takes that chart its API can fail for a minute or more: chart 0.2.2 brought the same request, and on test sites it was 10 to 79
  seconds. The APIs of customer clusters on the same machine can answer late meanwhile, because the installer does not keep the order in which
  the portal moves clusters. Run it at a quiet hour.

### Changed

- **The chart `proxmox-kamaji-cluster` (from 0.3.0 on) keeps the small CPU request of 0.2.2 for each container of a hosted control
  plane** (#1276), and the installer gives a new etcd 50m for each member. The platform BOM pins 0.3.2, so on a managed platform new
  clusters have the request, and existing ones get it with their platform update
  ([more](docs/managed-k8s.md#cpu-of-a-hosted-control-plane)).
