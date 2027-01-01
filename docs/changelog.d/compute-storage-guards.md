### Fixed

- Server snapshots now count against the project's disk quota at provisioned size. Creation checks free space on each store and allows up to 32 customer snapshots per server. Existing snapshots remain available for listing and deletion.
- Managed Kubernetes checks storage headroom for new and larger worker disks, including on older charts. A removed group's missing disk size no longer makes a shared store appear full.
- Worker firewall protection watches only confirmed workers. The admin console lists unmatched Nodes and warns when first protection could not verify any worker Lease.
- CSI gateway migration checks claims across Kubernetes providers sharing compute storage. Operators must now verify each unregistered disk and pass `adoptDetached=pv=volid` for attached as well as detached disks.
- NVIDIA template cleanup stops and reports leftover disks if another VM takes the template's ID during cleanup.
