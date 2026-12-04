### Fixed

- **Managed Kubernetes: a read of one cluster follows the management cluster** (#671, refs #667,
  `internal/platform/project/cloud_writes.go`). `GET /project/{id}/cloud/{resourceId}` (the MCP tool
  `get_cloud_resource`) answered a cluster from the cache, which only the list of clusters and the 15-minute services
  sync wrote: after `SET_NODE_GROUPS` a caller polling one cluster read the node groups of before the change for up to
  15 minutes. The read now runs the list's read-through first; when the management cluster does not answer, the cached
  row is the answer, as before. `cluster.status` is unchanged: it stays what ArgoCD reports, so a scale-up can read
  `READY` while its nodes join, and `docs/managed-k8s.md` ("While a change of a node group runs") says what a caller
  reads meanwhile (`count`, `ready_replicas`, `progress`). Not verified on a lab.
- **MCP: `create_kubernetes_cluster` says where its catalog is** (#671, refs #667,
  `internal/platform/mcp/tools_client.go`). The description promised flavors and image variants on the Kubernetes
  service of `list_project_services`. That service carries `kubernetesVersions`, and `kubernetesImageVariants` and
  `kubernetesFlavorIds` only when the provider sets them; the flavors themselves are those of `list_flavors`. The
  description now says so.
