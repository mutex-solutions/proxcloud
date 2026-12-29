## 2026-12-29: the NVIDIA driver goes into a node image without the Kubernetes archive

**What changed:** `images/packer/scripts/nvidia.sh` takes the Kubernetes package source out of apt's sight while it runs and puts it back at its end.

**Why:** The key in every published node image expired on 2026-12-29, and apt then refuses any update. The driver needs nothing from that archive.

**Diagrams updated:** None.
