### Fixed

- When a `simple` zone pins Kubernetes workers to one Proxmox node, upgrades, node group edits and replacements now check the template before requesting a clone. If it is missing, ProxCloud refuses the change, names the Kubernetes version and tells the operator what to publish or restore. If the node does not answer, retry when it is back online. See #1215.
