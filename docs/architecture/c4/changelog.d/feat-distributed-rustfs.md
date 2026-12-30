## 2026-12-30: opt-in distributed RustFS

**What changed:** The managed-platform run derives a fixed `storage` worker group from four Proxmox hosts. The same pinned RustFS chart renders two StatefulSets in separate namespaces, one per store. Each has a private headless peer Service and one node-local CSI drive per member, with required physical-host anti-affinity. The existing Services, gateway and provider registration remain in place.

**Why:** Kubernetes worker separation alone does not prevent a single hypervisor or shared disk from taking out several members. The run checks node-local storage and records its operation before the StatefulSets make claims. It does not reuse standalone claims or authorize automated deletion of distributed data.

**Diagrams updated:** none (same gateway, store and provider boundaries). Offline render and topology tests are not four-host failure or recovery evidence.
