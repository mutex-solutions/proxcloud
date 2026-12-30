## 2026-12-30: Metal private address holds

The Admin API delegates a binding request to the project handler. The handler takes the portal SDN lock for read-only Proxmox checks, then the Metal store locks the provider configuration, project and lease before writing an immutable binding and `pvePublicIp` allocation in one PostgreSQL transaction. Retirement verifies the allocation's identity before release. The project network handlers, provider administration and VM orphan reconciler preserve open holds independently of the feature flag.

**Boundary:** no PVE writes, port VM, BMC or Ironic client, tenant access, billing or hardware qualification. See the Metal A component in `c3-components.md`.
