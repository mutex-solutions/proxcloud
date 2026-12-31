## 2026-12-31: Function build image cleanup

- Registry reconciliation records a digest before removing a closed build attempt's tag or a forgotten deployment's pin. It reclaims manifests only in the exact managed function repository, under the registry lock and the admission lock shared with older replicas. The registry job checks writers, references and tags, and keeps function candidates separate from the ordinary queue during rolling upgrades. Both queues rotate through bounded batches so a slow repository does not stall later candidates.
