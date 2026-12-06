### Fixed

- **Kubernetes: a node group edit counts the workers a removed node group left behind as the project's** (#772, refs
  #721, refs #667, `internal/platform/project/cloud_kamaji_create.go`, `internal/cloud/kamaji/service.go`). Where the
  portal could not delete a removed group's MachineDeployment (a management cluster whose ClusterRole has no `delete` on
  them, or a delete that failed), the group's workers stay, and a node group edit took them for workers of the cluster
  that the new groups replace: with a limit of 5 servers, 1 worker of `w` and 4 of such a group, an edit of `w` to 5
  asked for nothing and the project ended at 9 servers. A node group edit under a limit now reads the cluster's
  MachineDeployments: the workers of a group that neither the cluster's row nor the edit names count as the project's
  while the group's object stands, and that edit answers `409 Quota exceeded for servers: 5 in use, 4 requested, limit
  5`. Once the object is being deleted or gone, the workers are leaving and stand in for the cluster's own as before: an
  edit that changes nothing or scales down in the minutes after one node group took the place of another still passes,
  and so does an edit that removes a group and gives its workers to another. **Refusals that are new:** such an edit is
  refused also where its own delete of the object would have removed the workers, since that delete runs only after an
  edit that passes; an edit that adds no workers passes and deletes the object, and the workers are leaving from then
  on. While the management cluster cannot be read, an edit under a limit answers `503 Quota usage is temporarily
  unavailable`. The Quota row of `docs/managed-k8s.md` and `docs/api.md` say so. Proven by tests
  (`test/integration/kamaji_node_groups_test.go`), not run on a lab.
