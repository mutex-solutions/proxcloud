### Upgrade notes

- **A database or Kubernetes cluster create whose name is over 64 characters or holds a control character is refused
  after the upgrade** (#766, refs #661, #667, `internal/platform/project/cloud_dbaas.go`, `cloud_kamaji.go`). It
  answers `400 The database name must be at most 64 characters, without control characters` (`cluster` for a
  cluster), and a name of spaces only answers `400 name is required`. Databases and clusters that exist keep their
  names, and nothing is to be done at the upgrade. Not verified on a lab.

### Changed

- **Managed databases and Kubernetes clusters: the name is bounded as a volume's** (#766, refs #661, #667,
  `internal/platform/project/cloud_dbaas.go`, `cloud_kamaji.go`, `cloud_writes_pve.go`). The name is a label for
  people, and any text passed: any length, a line break, spaces only. A create now trims it and refuses one over 64
  characters or with a control character, with the rule and the words of a volume's name (one helper for the three).
  Upper case, spaces and other characters stay allowed: no object is named after it. The `create_database` and
  `create_kubernetes_cluster` tools, the MCP server page, `docs/managed-dbaas.md` and `docs/managed-k8s.md` say so.
