### Changed

- **The MCP tool texts of managed Kubernetes say how a cluster is named and what `get_kubeconfig` returns** (#826,
  refs #667, `internal/platform/mcp/tools_client.go`; text only). `create_kubernetes_cluster` says the name is a
  display label (trimmed, at most 64 characters, no control characters, need not be unique) and that the cluster's
  `externalId` (`pc-c-…`) never changes and names its workers: they are the servers whose name starts with it.
  `get_kubeconfig` says it returns `{data: {result: {kubeconfig}}}`: like every action's answer, it sits under
  `result` in the `data` envelope.
