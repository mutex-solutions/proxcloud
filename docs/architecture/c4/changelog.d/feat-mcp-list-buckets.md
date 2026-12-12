## 2026-12-12: Customer MCP bucket inventory

**What changed**
- The customer toolset adds `list_buckets`. It dispatches through the existing project resource list with a
  fixed `BUCKET` filter and page size. No new service, data store or provider connection is introduced.

**Why**
- Customers can page through bucket metadata without giving the agent a storage key or access to object contents.

**Diagrams updated:** none (the existing in-process MCP to REST path is unchanged).
