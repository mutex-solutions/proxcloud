## 2026-12-25: the platform BOM pins the charts of 0.18.0

**What changed**
- `deploy/platform/platform-bom.yaml`: `proxmox-kamaji-cluster` 0.3.2 for customer clusters, `database-cluster` 0.7.2, `proxcloud-platform` 0.1.9 and
  `proxcloud-services-gateway` 0.4.0. The platform cluster stays on `proxmox-kamaji-cluster` 0.2.1.
- `images.capmox` moves to `v0.9.2-pc.4`, also in `deploy/clusterctl` (image `v1.14.4-4`) and in the installer's `versions.yml`.
- New optional component `registry` on the platform cluster (chart `proxcloud-registry` 0.1.0, feature `registry`, wave 4, group `system`, stateful), rendered only for an
  installation with `spec.registry` enabled. The container registry is no longer planned: it can be switched on.
- The customers' etcd requests CPU from this BOM on, so the upgrade from 0.17.x replaces its members (`etcd.cpu` in the plan).
- The plan, stage 1 and stage 9 look for a machine with room for that request before a member joins or is replaced (`etcdRoom` in `internal/platformlife`).
- `internal/cloud/kamajik8s` reads a list page by page. `NewPlatform`, the client of a platform run and its plan, takes up to 128 MiB of one, because that look reads the pods of
  all namespaces. Every other client, those of customers' clusters among them, stops at 8 MiB: who administers a cluster decides how long its lists are.
- **Bump all** moves no cluster with several API servers after one with a single API server that could not be moved.
- The plan's effects and the page of the Kubernetes provider ask for a bump of all clusters afterwards.

**Why**
- New clusters request CPU and running ones do not until their platform update. Every API server that starts then takes the CPU from those without.

**Diagrams updated:** `c2-containers.md`: section C2e (its boxes and edges are implemented), section C2d (the object storage gateway, which a platform run has installed since 0.16.0), the rows of the charts `proxcloud-platform`, `proxmox-kamaji-cluster` and `proxcloud-registry`.
`c3-components.md`: the rows of the container registry and of the Kubernetes API client.
