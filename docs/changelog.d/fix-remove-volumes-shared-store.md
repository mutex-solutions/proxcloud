### Fixed

- **Remove, and switching the object store off with its data, now work on a shared storage such as NFS**
  (`internal/platformlife/remove.go`). The CSI driver writes no node into the name of a volume there, and the portal asked Proxmox
  for the content of the storage on a node without a name (`501 Method 'GET /nodes//storage/...' not implemented`). The run waited
  45 minutes and failed with `volume_delete_failed`, the machines were gone and the volumes stayed. The portal asks the nodes that are
  online until one lists the volume, and calls it gone only when each online node that has the storage has answered. A run that failed
  this way goes on when it is started again.
