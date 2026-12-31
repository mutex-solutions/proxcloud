### Fixed

- A Proxmox server create can select security groups with optional `data.securityGroupIds`: a non-empty, unique
  array of exact tenant group IDs owned by the project on that provider and not reserved for Kubernetes workers.
  These IDs resolve by exact ID only, never by display name or the default group, cannot be sent with
  `securityGroupNames`, and are carried in the create job (`internal/cloud/pve/firewallsvc.go`,
  `internal/platform/project/cloud_writes_pve.go`). The existing `securityGroupNames` behavior is unchanged.
