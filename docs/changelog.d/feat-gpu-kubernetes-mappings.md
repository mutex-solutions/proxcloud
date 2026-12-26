### Upgrade notes

- **A site that updates and does nothing sees no change.** Servers get the same cards, and the capacity and the prices stay. Nothing is
  set apart until you mark a mapping in the provider's `gpus`.
- **Do not go back to an older version with a marked mapping.** That version does not know the mark and gives a card of the
  mapping to a server. Take the marked mappings out of `gpus` first.
- **Copy `gpu-scan.py` to the GPU nodes again before you set cards apart.** A Kubernetes mapping offers no card on a node until the script of
  this version has scanned it there. For the cards of servers no new scan is needed. A mapping for servers whose id happens to begin with `k8s-` is
  treated by the script as one for Kubernetes: with several cards of a node its entries are now written, where the script left them alone before. What
  servers get from it stays the same.

### Added

- **GPU cards can be set apart for Kubernetes nodes** (`internal/cloud/pve/gpu_kubernetes.go`,
  [Connect a cloud](web/admin/src/docs/content/platform-admin/cloud/connect-a-cloud.md#cards-for-kubernetes-nodes)).
  A mapping with `"kubernetes": true` in the provider's `gpus` holds many cards of one model, and none of them goes to a server.
  This is the first part of node groups with GPUs: a node group with a GPU flavor is still refused.
  - `GET /admin/service/{id}/gpu-info` lists these cards as `kubernetes`, per Proxmox node: how many are in use and by whom, how
    many are free, and what is wrong. `GET /project/{id}/gpu-capacity` answers a second set of numbers for such a model.
  - One bad entry takes the mapping out on its node, because Proxmox may pick it: a card or an IOMMU group that is named twice or
    by another mapping, another GPU in the group of a card, a card that was not scanned, that the scan refused, that has moved, or that a VM has by
    its address, and a card that is not from NVIDIA or older than Turing. The other nodes go on, and a server's card counts as held as soon as a node
    has it through such a mapping.
  - A server cannot be restored or rolled back to a time when it had a card that is set apart now: 409. A create that was waiting when the mapping was marked
    gets another card, or fails with the reason.
  - Servers with these cards are billed and counted in the GPU quota by their model. The default GPU price rules are also
    added on a site that has cards for Kubernetes only.
- **`gpu-scan.py` writes each entry of a mapping whose id begins with `k8s-`**, with a refusal and with the other GPUs in the IOMMU group of the card.
