## 2026-12-25: the platform BOM pins the charts of 0.18.0

**What changed**
- `deploy/platform/platform-bom.yaml`: `proxmox-kamaji-cluster` 0.3.1 for customer clusters, `database-cluster` 0.6.4 and `proxcloud-platform` 0.1.7. The platform
  cluster stays on `proxmox-kamaji-cluster` 0.2.1.
- The customers' etcd requests CPU from this BOM on, so the upgrade from 0.17.x replaces its members (`etcd.cpu` in the plan).
- The plan, stage 1 and stage 9 look for a machine with room for that request before a member is replaced (`etcdRoom` in `internal/platformlife`).
- **Bump all** moves no cluster with several API servers after one with a single API server that could not be moved.
- The plan's effects and the page of the Kubernetes provider ask for a bump of all clusters afterwards.

**Why**
- New clusters request CPU and running ones do not until their platform update. Every API server that starts then takes the CPU from those without.

**Diagrams updated:** none, as no container and no edge changes. `c2-containers.md`: the rows of the charts `proxcloud-platform` and `proxmox-kamaji-cluster`.
