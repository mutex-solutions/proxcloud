## 2026-12-29: the NVIDIA driver goes into a node image without the Kubernetes archive

**What changed:** `images/packer/scripts/nvidia.sh` gives apt a copy of the package sources without the Kubernetes one. The files of the machine stay as they are.

**Why:** The key in every published node image expired on 2026-12-29, and apt then refuses any update. The driver needs nothing from that archive.

**Diagrams updated:** None.
