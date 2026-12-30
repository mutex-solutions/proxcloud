### Fixed

- **Kubernetes: a moved node group on a cluster chart before 0.1.13 is checked for room** (refs #721, #686,
  `internal/platform/project/cloud_kamaji_placement.go`). The older chart still receives no `machinePlacement` and
  splits the count evenly over the image's nodes, but an upgrade or repair that moves workers to newly used nodes now
  checks that the extra workers the new even split places there fit before the edit is written; it answers `409` when
  they do not. A rolling change on the same nodes stays unchecked as before.
- **Kubernetes: a kept old MachineDeployment whose node returns into a fixed group's image before a move ends keeps
  its workers** (refs #721, #714). The node was not in the previous image, so the stored placement could not name it
  and the chart would render the returned object at 0 before the replacements were ready. Placement now counts the
  replicas the kept object still runs on a returning node in the group's baseline, so those workers stay until the
  move settles.
