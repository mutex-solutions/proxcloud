### Added

- Managed services: the settings page can put the platform's control plane on three Proxmox nodes, one machine on
  each (refs #1225). It is offered for a new installation when the platform release has cluster chart 0.3.5 and
  Proxmox provider build pc.6 or newer; with an older release the page says so. The page counts the memory each node
  needs for an update, and fixes the nodes once an apply has begun to build the cluster. The recovery time after the
  loss of a node is not measured.

### Fixed

- Managed services: saving the settings page no longer drops `controlPlane.nodes` that was set through the API. The
  review, the tenant path test and the upgrade notes name all the control plane's nodes.
