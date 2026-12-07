### Fixed

- **Kubernetes: a node group edit counts the workers a removed node group left behind as the project's** (#773, refs
  #721, refs #667, `internal/platform/project/cloud_kamaji_create.go`, `internal/cloud/kamaji/service.go`). Where the
  portal could not delete a removed group's MachineDeployment (a management cluster whose ClusterRole has no `delete` on
  them, or a delete that failed), the group's workers stay, and a node group edit took them for workers of the cluster
  that the new groups replace while the cluster's row was out of date (it is up to 15 minutes old): with a limit of 5
  servers, 1 worker of `w`, 4 of such a group and a row that still said `w` has 5, an edit of `w` to 5 asked for
  nothing and the project ended at 9 servers. With an up-to-date row (`w` 1) the same edit already answered `409 Quota
  exceeded for servers: 5 in use, 4 requested, limit 5`. A node group edit under a limit now reads the cluster's
  MachineDeployments: the workers of a group that neither the cluster's row nor the edit names count as the project's
  while the group's object stands, and the edit answers that 409 with the out-of-date row too. Once the object is being
  deleted or gone, the workers are leaving and stand in for the cluster's own as before: an edit that changes nothing or
  scales down in the minutes after one node group took the place of another still passes, and so does an edit that
  removes a group and gives its workers to another. Where that edit's own delete of the object fails (a 403 from an
  older ClusterRole), the workers stay and the edit can leave the project over its limit: row `w` 1 and the group 4,
  limit 5, an edit that removes the group and sets `w` to 5 passes and the project ends at 9. **Refusals that are
  new:** while such workers stand, an edit to no more workers than the row's count and replicas can be refused: with the
  out-of-date row above an edit of `w` to 4 answers 409, and while a scale-up is still cloning (row `w` 3 with 3
  replicas, 1 worker of `w` a server, 4 of such a group, limit 5) an edit of `w` to 3 answers `409 Quota exceeded for
  servers: 5 in use, 2 requested, limit 5`. Such an edit is refused also where its own delete of the object would have
  removed the workers, since that delete runs only after an edit that passes. An edit to no more workers than the row's
  count and replicas and than the cluster's other workers that are servers asks for nothing, passes and deletes the
  object, and once that delete has gone through the workers are leaving. While the management cluster cannot be read,
  an edit under a limit answers `503 Quota usage is temporarily unavailable`. The Quota row of `docs/managed-k8s.md`
  and `docs/api.md` say so. Proven by tests (`test/integration/kamaji_node_groups_test.go`), not run on a lab.
