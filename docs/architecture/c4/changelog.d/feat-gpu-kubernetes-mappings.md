## 2026-12-26: GPU cards can be set apart for Kubernetes nodes

**What changed**
- New `internal/cloud/pve/gpu_kubernetes.go` (`GPUPools`): the cards of the mappings that `config.gpus` marks `"kubernetes": true`, per
  Proxmox node, with who has them and why a node offers none. The inventory, the capacity and the placement of servers leave
  these mappings out (`PVEServerGPUAliasOf`); billing and quota count their cards like all others (`PVEGPUAliasOf`).
- `GPUCards` and `GPUPools` read who has which devices through one function (`gpuUses`).
- `gpu-info` lists these cards as `kubernetes`, and `gpu-capacity` answers a second set of numbers per model.
- `gpu-scan.py` writes the description of each entry of a mapping whose id begins with `k8s-`, with the other GPUs of the card's IOMMU
  group (`peers=`). An entry without it counts as not scanned.
- `placeLockFresh` answers the provider as it is under the place lock, and the pick of a server's cards goes by that one. A queued
  build (`runServerJob`) and a restore or a rollback (`holdGPUsBack`) refuse a mapping that was set apart since.

**Why**
- The nodes of a node group share one machine template, so a card cannot be chosen for each: they need one mapping with many
  cards, of which Proxmox picks one at start. Servers keep one mapping per card.
- Proxmox may pick any entry and refuses each start while one entry does not fit the hardware. So one bad entry takes the
  mapping out on its node, in place of a count that is one lower.

**Diagrams updated:** `c3-components.md` (GPU row).

**Not verified:** on a Proxmox node with GPUs.
