## 2026-12-27: template checks for pinned Kubernetes workers

**What changed:** Managed Kubernetes checks the live Proxmox template before a node group change or a worker replacement that needs a clone on its pinned node, even without a placement change. Replace checks the worker's live MachineSet, not the desired group image.

**Why:** A missing template could leave an accepted upgrade waiting for workers that could never be created. See #1215.

**Diagrams updated:** none.
